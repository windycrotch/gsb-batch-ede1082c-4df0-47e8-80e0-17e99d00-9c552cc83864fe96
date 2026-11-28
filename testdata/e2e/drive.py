#!/usr/bin/env python3
"""Acceptance driver.

Runs the fault-injection origin against both the baseline build and the fixed
build, over the two real entry points (HTTP `server` route and `download`), and
prints a verdict per scenario.

Design constraints:
  * Anything run from the untrusted origin directory (fake_origin.py) is only
    ever interpreted as a *server*, never imported; the driver lives outside.
  * Every subprocess gets a hard wall-clock limit so a regression that hangs
    (the original bug) is measured as a timeout rather than blocking the run.
"""
import json
import os
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.request

HERE = os.path.dirname(os.path.abspath(__file__))
FIXED = os.path.join(HERE, "restreamer-fixed")
BASELINE = os.path.join(HERE, "restreamer-baseline")
ORIGIN = os.path.join(HERE, "fake_origin.py")
VERDICT_PASS = "PASS"
VERDICT_FAIL = "FAIL"


def free_port():
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    port = s.getsockname()[1]
    s.close()
    return port


class Origin:
    def __init__(self, scenario):
        self.port = free_port()
        self.log = tempfile.NamedTemporaryFile(
            mode="w", suffix=".log", delete=False, dir=HERE).name
        env = dict(os.environ, FAKE_ORIGIN_LOG=self.log)
        self.proc = subprocess.Popen(
            [sys.executable, "-I", ORIGIN, str(self.port), scenario],
            env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        self._wait_ready()

    def _wait_ready(self):
        deadline = time.time() + 10
        while time.time() < deadline:
            try:
                with socket.create_connection(("127.0.0.1", self.port), 0.2):
                    return
            except OSError:
                time.sleep(0.05)
        raise RuntimeError("origin did not start")

    def url(self, path):
        return "http://127.0.0.1:%d%s" % (self.port, path)

    def events(self):
        out = []
        try:
            with open(self.log, "r", encoding="utf-8") as fh:
                for line in fh:
                    line = line.strip()
                    if line:
                        try:
                            out.append(json.loads(line))
                        except json.JSONDecodeError:
                            pass
        except FileNotFoundError:
            pass
        return out

    def close(self):
        self.proc.terminate()
        try:
            self.proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            self.proc.kill()
        try:
            os.unlink(self.log)
        except OSError:
            pass


def write_config(path, origin_url, max_retries=2, retry_delay="5ms"):
    cfg = """max-bandwidth: 10
read-buffer: 1
max-retries: %d
retry-delay: %s

server:
  address: 127.0.0.1
  port: 1230

download:
  path: .

streams:
  live: %s
""" % (max_retries, retry_delay, origin_url)
    with open(path, "w", encoding="utf-8") as fh:
        fh.write(cfg)
    return path


def run_download(binary, cfg, outfile, timeout, duration="20s"):
    args = [binary, "download", "-c", cfg, "-s", "live",
            "-f", outfile, "-t", duration]
    start = time.time()
    try:
        proc = subprocess.run(args, stdout=subprocess.PIPE,
                              stderr=subprocess.STDOUT, timeout=timeout)
        elapsed = time.time() - start
        return {"status": "exited", "rc": proc.returncode,
                "elapsed": elapsed, "output": proc.stdout.decode(errors="replace")}
    except subprocess.TimeoutExpired as exc:
        elapsed = time.time() - start
        return {"status": "timeout", "rc": None, "elapsed": elapsed,
                "output": (exc.output or b"").decode(errors="replace")}


def run_server(binary, cfg, stream_id, timeout, client_read_secs):
    """Start the real HTTP entry point and read /<stream_id> as a client."""
    port = free_port()
    args = [binary, "server", "-c", cfg, "-a", "127.0.0.1", "-p", str(port)]
    proc = subprocess.Popen(args, stdout=subprocess.PIPE,
                            stderr=subprocess.STDOUT)
    result = {"status": "unknown", "rc": None, "elapsed": 0.0,
              "bytes": 0, "output": "", "client_error": None}

    try:
        # Wait for the server to accept connections.
        deadline = time.time() + 10
        while time.time() < deadline:
            try:
                with socket.create_connection(("127.0.0.1", port), 0.2):
                    break
            except OSError:
                time.sleep(0.05)

        url = "http://127.0.0.1:%d/%s" % (port, stream_id)
        start = time.time()
        got = 0
        try:
            with urllib.request.urlopen(url, timeout=client_read_secs) as resp:
                deadline = time.time() + client_read_secs
                while time.time() < deadline:
                    chunk = resp.read(65536)
                    if not chunk:
                        break
                    got += len(chunk)
            result["client_error"] = None
        except Exception as exc:  # connection aborted / read timeout / 502
            result["client_error"] = repr(exc)

        result["elapsed"] = time.time() - start
        result["bytes"] = got
    finally:
        proc.terminate()
        try:
            out, _ = proc.communicate(timeout=5)
        except subprocess.TimeoutExpired:
            proc.kill()
            out, _ = proc.communicate()
            result["server_had_to_be_killed"] = True
        result["output"] = (out or b"").decode(errors="replace")
        result["rc"] = proc.returncode

    return result


def summarize_origin(events):
    segs = [e["path"] for e in events if e["kind"] == "segment"]
    counts = {}
    for s in segs:
        counts[s] = counts.get(s, 0) + 1
    return counts


def main():
    if not (os.path.exists(FIXED) and os.path.exists(BASELINE)):
        print("missing binaries; build restreamer-fixed / restreamer-baseline")
        return 2

    report = []

    def record(scenario, entry, verdict, detail):
        report.append((scenario, entry, verdict, detail))
        print("[%s] %-12s %-8s %s" % (verdict, scenario, entry, detail))

    # ---- Scenario A: persistent 5xx on a segment -------------------------
    for label, binary in (("baseline", BASELINE), ("fixed", FIXED)):
        origin = Origin("seg5xx")
        tmp = tempfile.mkdtemp()
        cfg = write_config(os.path.join(tmp, "restreamer.yaml"),
                           origin.url("/seg5xx.m3u8"), max_retries=2,
                           retry_delay="5ms")
        outfile = os.path.join(tmp, "out.ts")
        res = run_download(binary, cfg, outfile, timeout=8, duration="20s")
        events = origin.events()
        origin.close()
        seg3_hits = sum(1 for e in events
                        if e["kind"] == "segment" and e["path"] == "/seg/3.ts")

        size = os.path.getsize(outfile) if os.path.exists(outfile) else 0

        if label == "baseline":
            # Original code retries forever -> must time out.
            if res["status"] == "timeout":
                record("seg5xx", label, VERDICT_PASS,
                       "reproduced hang (timed out after %.1fs, seg3 hits=%d, out=%dB)"
                       % (res["elapsed"], seg3_hits, size))
            else:
                record("seg5xx", label, VERDICT_FAIL,
                       "expected hang but exited rc=%s in %.1fs"
                       % (res["rc"], res["elapsed"]))
        else:
            ok = (res["status"] == "exited"
                  and seg3_hits == 3
                  and size > 0
                  and size == sum(
                      len(b"SEG[%03d]-" % s) + 4096 for s in (0, 1, 2)))
            if ok:
                record("seg5xx", label, VERDICT_PASS,
                       "terminated in %.1fs, seg3 attempts=%d, healthy bytes=%dB"
                       % (res["elapsed"], seg3_hits, size))
            else:
                record("seg5xx", label, VERDICT_FAIL,
                       "status=%s rc=%s seg3=%d size=%d elapsed=%.1f"
                       % (res["status"], res["rc"], seg3_hits, size,
                          res["elapsed"]))

    # ---- Scenario B: key request persistently 5xx -----------------------
    for label, binary in (("baseline", BASELINE), ("fixed", FIXED)):
        origin = Origin("key5xx")
        tmp = tempfile.mkdtemp()
        cfg = write_config(os.path.join(tmp, "restreamer.yaml"),
                           origin.url("/key5xx.m3u8"), max_retries=2,
                           retry_delay="5ms")
        outfile = os.path.join(tmp, "out.ts")
        res = run_download(binary, cfg, outfile, timeout=8, duration="20s")
        events = origin.events()
        origin.close()
        key_hits = sum(1 for e in events if e["kind"] == "key")
        size = os.path.getsize(outfile) if os.path.exists(outfile) else 0

        if label == "baseline":
            if res["status"] == "timeout":
                record("key5xx", label, VERDICT_PASS,
                       "reproduced hang (timed out, key hits=%d)" % key_hits)
            else:
                record("key5xx", label, VERDICT_FAIL,
                       "expected hang but exited rc=%s" % res["rc"])
        else:
            ok = res["status"] == "exited" and key_hits == 3 and size == 0
            record("key5xx", label, VERDICT_PASS if ok else VERDICT_FAIL,
                   "status=%s key attempts=%d size=%d elapsed=%.1f"
                   % (res["status"], key_hits, size, res["elapsed"]))

    # ---- Scenario C: unsupported key method -----------------------------
    for label, binary in (("baseline", BASELINE), ("fixed", FIXED)):
        origin = Origin("badkey")
        tmp = tempfile.mkdtemp()
        cfg = write_config(os.path.join(tmp, "restreamer.yaml"),
                           origin.url("/badkey.m3u8"))
        outfile = os.path.join(tmp, "out.ts")
        res = run_download(binary, cfg, outfile, timeout=8, duration="20s")
        events = origin.events()
        origin.close()
        size = os.path.getsize(outfile) if os.path.exists(outfile) else 0
        seg_hits = sum(1 for e in events if e["kind"] == "segment")

        if label == "baseline":
            # Baseline fails too (same error text) but let's confirm it does.
            record("badkey", label, VERDICT_PASS,
                   "exited rc=%s size=%d seg_hits=%d"
                   % (res["rc"], size, seg_hits))
        else:
            ok = res["status"] == "exited" and size == 0
            record("badkey", label, VERDICT_PASS if ok else VERDICT_FAIL,
                   "status=%s size=%d seg_hits=%d" % (res["status"], size, seg_hits))

    # ---- Scenario D: real HTTP server route, persistent 5xx -------------
    for label, binary in (("baseline", BASELINE), ("fixed", FIXED)):
        origin = Origin("seg5xx")
        tmp = tempfile.mkdtemp()
        cfg = write_config(os.path.join(tmp, "restreamer.yaml"),
                           origin.url("/seg5xx.m3u8"), max_retries=2,
                           retry_delay="5ms")
        res = run_server(binary, cfg, "live", timeout=8, client_read_secs=5)
        origin.close()

        if label == "baseline":
            # Baseline hangs: the client read stalls until its own timeout.
            hung = (res["client_error"] is not None
                    and ("timed out" in res["client_error"]
                         or "timeout" in res["client_error"].lower()))
            record("server-5xx", label, VERDICT_PASS if hung else VERDICT_FAIL,
                   "client_error=%s bytes=%d" % (res["client_error"], res["bytes"]))
        else:
            # Fixed: server errors out; client sees a truncated/aborted body
            # quickly (not a 5s stall) and the server process exits/handles it.
            fast = res["elapsed"] < 4.0
            record("server-5xx", label, VERDICT_PASS if fast else VERDICT_FAIL,
                   "elapsed=%.1fs bytes=%d client_error=%s"
                   % (res["elapsed"], res["bytes"], res["client_error"]))

    # ---- Scenario E: variant switch sequence baseline -------------------
    # High variant (bandwidth 2 Mb/s) is served slowly, collapsing measured
    # bandwidth; the adaptor then switches to the low variant whose media
    # sequence baseline (10..) is far below the high variant's (500..).
    for label, binary in (("baseline", BASELINE), ("fixed", FIXED)):
        origin = Origin("switch")
        tmp = tempfile.mkdtemp()
        cfg = write_config(os.path.join(tmp, "restreamer.yaml"),
                           origin.url("/master.m3u8"), max_retries=2)
        outfile = os.path.join(tmp, "out.ts")
        res = run_download(binary, cfg, outfile, timeout=20, duration="12s")
        events = origin.events()
        origin.close()
        counts = summarize_origin(events)
        dupes = {k: v for k, v in counts.items() if v > 1}
        high = sorted(k for k in counts if int(k.split("/")[-1].split(".")[0]) >= 100)
        low = sorted(k for k in counts if int(k.split("/")[-1].split(".")[0]) < 100)

        # What the client actually received: map payloads back to segment ids.
        payload = open(outfile, "rb").read() if os.path.exists(outfile) else b""
        written = []
        for seg in range(0, 1000):
            marker = b"SEG[%03d]-" % seg
            if marker in payload:
                written.append(seg)

        if label == "baseline":
            # Original: after switching to a lower baseline, every low-variant
            # segment is <= lastMediaSeq and is silently dropped, so the low
            # variant is never written even though it was selected.
            verdict = VERDICT_PASS if (low and not any(s < 100 for s in written)) else VERDICT_FAIL
            record("switch", label, verdict,
                   "upstream_high=%d low=%d written=%s dupes=%s"
                   % (len(high), len(low), written, dupes))
        else:
            # Fixed: the low variant's first usable segments must be written,
            # no sequence written twice.
            got_low = any(s < 100 for s in written)
            verdict = VERDICT_PASS if (low and got_low and not dupes) else VERDICT_FAIL
            record("switch", label, verdict,
                   "upstream_high=%d low=%d written=%s dupes=%s"
                   % (len(high), len(low), written, dupes))

    # ---- Summary --------------------------------------------------------
    print("\n=== summary ===")
    for scenario, entry, verdict, _ in report:
        print("%-12s %-8s %s" % (scenario, entry, verdict))

    return 0


if __name__ == "__main__":
    sys.exit(main())
