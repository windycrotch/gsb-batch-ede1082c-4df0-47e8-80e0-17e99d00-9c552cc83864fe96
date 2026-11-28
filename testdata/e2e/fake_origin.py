#!/usr/bin/env python3
"""Fault-injecting local HLS origin used for acceptance testing.

Usage: python -I fake_origin.py <port> <scenario>

Scenarios:
  healthy        every request succeeds; slides a live playlist of 6 segments
  seg5xx         segment 3 always returns 500 (persistent upstream failure)
  key5xx         AES key request always returns 500
  badkey         playlist declares METHOD=SAMPLE-AES (unsupported)
  switch         master playlist; media variant sequence baseline starts high,
                 then a second request cycle switches to a low baseline variant
  slow           healthy but each segment is delivered slowly, for disconnect tests

Every request is appended to a JSON-lines log in the directory given by the
FAKE_ORIGIN_LOG environment variable (default ./origin.log) so the test driver
can assert on exactly which upstream requests were made.
"""
import json
import os
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

LOG_PATH = os.environ.get("FAKE_ORIGIN_LOG", "origin.log")

SEGMENT_BODY = b"SEG[%03d]-" + b"x" * 4096

_lock = threading.Lock()
_request_counter = {"playlist": 0}


def log_event(kind, path):
    with _lock:
        with open(LOG_PATH, "a", encoding="utf-8") as fh:
            fh.write(json.dumps({"kind": kind, "path": path, "t": time.time()}) + "\n")


def media_playlist(base, seqs, extra=""):
    lines = [
        "#EXTM3U",
        "#EXT-X-VERSION:3",
        "#EXT-X-TARGETDURATION:1",
        "#EXT-X-MEDIA-SEQUENCE:%d" % base,
    ]
    if extra:
        lines.append(extra)
    for s in seqs:
        lines.append("#EXTINF:1.0,")
        lines.append("/seg/%d.ts" % s)
    return ("\n".join(lines) + "\n").encode()


class Handler(BaseHTTPRequestHandler):
    scenario = "healthy"

    def log_message(self, *args):  # silence default logging
        pass

    def _send(self, code, body, ctype="application/octet-stream"):
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        try:
            self.wfile.write(body)
        except (BrokenPipeError, ConnectionResetError):
            pass

    def do_GET(self):
        path = self.path

        if path == "/master.m3u8":
            log_event("playlist", path)
            body = (
                "#EXTM3U\n"
                "#EXT-X-STREAM-INF:BANDWIDTH=2000000,RESOLUTION=1280x720\n"
                "/media-high.m3u8\n"
                "#EXT-X-STREAM-INF:BANDWIDTH=30000,RESOLUTION=640x360\n"
                "/media-low.m3u8\n"
            ).encode()
            return self._send(200, body, "application/vnd.apple.mpegurl")

        if path == "/media-high.m3u8":
            log_event("playlist", path)
            with _lock:
                _request_counter["high"] = _request_counter.get("high", 0) + 1
                n = _request_counter["high"]
            seqs = [500 + i for i in range(0, min(n + 2, 6))]
            body = media_playlist(500, seqs)
            if n >= 6:
                body += b"#EXT-X-ENDLIST\n"
            return self._send(200, body, "application/vnd.apple.mpegurl")

        if path == "/media-low.m3u8":
            log_event("playlist", path)
            with _lock:
                _request_counter["low"] = _request_counter.get("low", 0) + 1
                n = _request_counter["low"]
            # Low variant baseline (10) is well below the high variant's (500).
            seqs = [10 + i for i in range(0, min(n + 2, 6))]
            body = media_playlist(10, seqs)
            if n >= 6:
                body += b"#EXT-X-ENDLIST\n"
            return self._send(200, body, "application/vnd.apple.mpegurl")

        if path == "/seg5xx.m3u8":
            log_event("playlist", path)
            body = media_playlist(0, [0, 1, 2, 3])
            return self._send(200, body, "application/vnd.apple.mpegurl")

        if path == "/key5xx.m3u8":
            log_event("playlist", path)
            body = media_playlist(
                0, [0, 1],
                extra='#EXT-X-KEY:METHOD=AES-128,URI="/keys/k.key",'
                      'IV=0x000102030405060708090a0b0c0d0e0f')
            return self._send(200, body, "application/vnd.apple.mpegurl")

        if path == "/badkey.m3u8":
            log_event("playlist", path)
            body = media_playlist(
                0, [0],
                extra='#EXT-X-KEY:METHOD=SAMPLE-AES,URI="/keys/k.key"')
            return self._send(200, body, "application/vnd.apple.mpegurl")

        if path == "/live.m3u8":
            log_event("playlist", path)
            with _lock:
                _request_counter["playlist"] += 1
                n = _request_counter["playlist"]
            # Slide the window forward one segment per poll, then end.
            if n >= 8:
                base = 5
                body = media_playlist(0, [5], extra="")
                body = body.replace(b"", b"") + b"#EXT-X-ENDLIST\n"
                return self._send(200, body, "application/vnd.apple.mpegurl")
            seqs = list(range(max(0, n - 1), n + 2))
            return self._send(200, media_playlist(0, seqs),
                              "application/vnd.apple.mpegurl")

        if path.startswith("/seg/"):
            name = path[len("/seg/"):]
            try:
                seq = int(name.split(".")[0])
            except ValueError:
                return self._send(404, b"not found")

            log_event("segment", path)

            if self.scenario == "seg5xx" and seq == 3:
                return self._send(500, b"upstream error")

            body = SEGMENT_BODY % seq
            if self.scenario == "slow" or (self.scenario == "switch" and seq >= 500):
                # Dribble the body out slowly. For "switch" this makes the
                # measured bandwidth of the high variant collapse, forcing the
                # adaptor to pick the low variant on a later poll.
                self.send_response(200)
                self.send_header("Content-Type", "application/octet-stream")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                try:
                    for i in range(0, len(body), 256):
                        self.wfile.write(body[i:i + 256])
                        self.wfile.flush()
                        time.sleep(0.05)
                except (BrokenPipeError, ConnectionResetError):
                    pass
                return

            return self._send(200, body)

        if path.startswith("/keys/"):
            log_event("key", path)
            if self.scenario == "key5xx":
                return self._send(500, b"key upstream error")
            return self._send(200, b"0123456789abcdef")

        return self._send(404, b"not found")


def main():
    port = int(sys.argv[1])
    scenario = sys.argv[2] if len(sys.argv) > 2 else "healthy"
    Handler.scenario = scenario
    httpd = ThreadingHTTPServer(("127.0.0.1", port), Handler)
    httpd.serve_forever()


if __name__ == "__main__":
    main()
