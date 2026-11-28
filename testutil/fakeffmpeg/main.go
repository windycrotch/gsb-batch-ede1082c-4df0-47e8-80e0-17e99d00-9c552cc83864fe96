// Command fakeffmpeg is a controllable stand-in for the ffmpeg executable used
// by the end-to-end tests. Behaviour is selected by markers embedded in the
// argument list so that a single binary can simulate every scenario:
//
//	fake-require-input:NAME      fail unless NAME exists in the working directory
//	fake-require-content:N:H     fail unless NAME decodes to exactly H (hex)
//	fake-out:NAME:HEX            write HEX-decoded bytes to NAME
//	fake-delay-ms:N              sleep N milliseconds
//	fake-stream:N:HEX            write N copies of the byte to stdout
//	fake-slow-stream:N:MS:HEX    write N bytes one at a time, MS apart
//	fake-stream-fail:N:HEX:C     write N bytes to stdout, then exit with code C
//	fake-exit:C                  exit immediately with code C after a stderr note
//	fake-hang                    heartbeat forever (until killed)
//	fake-marker:LABEL            append a marker event
//
// Every invocation appends a start line (including its working directory and
// pid) to $FAKE_MARKER_DIR/events.log and, while running long-lived, keeps
// $FAKE_MARKER_DIR/hb-<pid> ticking so tests can observe that the process was
// actually stopped.
package main

import (
	"encoding/hex"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func main() {
	// Give in-flight stdout writes a chance to complete when the parent closes
	// the pipe; the default behaviour is immediate termination.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	args := os.Args[1:]
	markerDir := os.Getenv("FAKE_MARKER_DIR")
	pid := os.Getpid()
	wd, _ := os.Getwd()
	appendEvent(markerDir, fmt.Sprintf("start pid=%d cwd=%s args=%s", pid, wd, strings.Join(args, " ")))

	for _, arg := range args {
		switch {
		case strings.HasPrefix(arg, "fake-marker:"):
			appendEvent(markerDir, "marker "+strings.TrimPrefix(arg, "fake-marker:"))
		case strings.HasPrefix(arg, "fake-require-input:"):
			name := strings.TrimPrefix(arg, "fake-require-input:")
			if _, err := os.Stat(name); err != nil {
				fatalf("missing input %s", name)
			}
		case strings.HasPrefix(arg, "fake-require-content:"):
			name, hexData, ok := strings.Cut(strings.TrimPrefix(arg, "fake-require-content:"), ":")
			if !ok {
				fatalf("bad fake-require-content spec %q", arg)
			}
			want, err := hex.DecodeString(hexData)
			if err != nil {
				fatalf("bad fake-require-content data: %v", err)
			}
			got, err := os.ReadFile(name)
			if err != nil {
				fatalf("missing input %s", name)
			}
			if string(got) != string(want) {
				fatalf("input %s has unexpected content %q", name, got)
			}
		case strings.HasPrefix(arg, "fake-out:"):
			name, hexData, ok := strings.Cut(strings.TrimPrefix(arg, "fake-out:"), ":")
			if !ok {
				fatalf("bad fake-out spec %q", arg)
			}
			data, err := hex.DecodeString(hexData)
			if err != nil {
				fatalf("bad fake-out data: %v", err)
			}
			if err := os.WriteFile(name, data, 0o644); err != nil {
				fatalf("%v", err)
			}
		case strings.HasPrefix(arg, "fake-delay-ms:"):
			ms, err := strconv.Atoi(strings.TrimPrefix(arg, "fake-delay-ms:"))
			if err != nil {
				fatalf("bad delay: %v", err)
			}
			time.Sleep(time.Duration(ms) * time.Millisecond)
		case strings.HasPrefix(arg, "fake-stream:"):
			count, byteHex, ok := strings.Cut(strings.TrimPrefix(arg, "fake-stream:"), ":")
			if !ok {
				fatalf("bad fake-stream spec %q", arg)
			}
			n, err := strconv.Atoi(count)
			if err != nil {
				fatalf("bad stream count: %v", err)
			}
			writeBytes(n, decodeByte(byteHex))
			syncStdout()
		case strings.HasPrefix(arg, "fake-slow-stream:"):
			count, rest, ok := strings.Cut(strings.TrimPrefix(arg, "fake-slow-stream:"), ":")
			if !ok {
				fatalf("bad fake-slow-stream spec %q", arg)
			}
			delayStr, byteHex, ok := strings.Cut(rest, ":")
			if !ok {
				fatalf("bad fake-slow-stream spec %q", arg)
			}
			n, err := strconv.Atoi(count)
			if err != nil {
				fatalf("bad slow stream count: %v", err)
			}
			delay, err := strconv.Atoi(delayStr)
			if err != nil {
				fatalf("bad slow stream delay: %v", err)
			}
			startHeartbeat(markerDir, pid)
			for i := 0; i < n; i++ {
				writeBytes(1, decodeByte(byteHex))
				syncStdout()
				time.Sleep(time.Duration(delay) * time.Millisecond)
			}
		case strings.HasPrefix(arg, "fake-stream-fail:"):
			count, rest, ok := strings.Cut(strings.TrimPrefix(arg, "fake-stream-fail:"), ":")
			if !ok {
				fatalf("bad fake-stream-fail spec %q", arg)
			}
			byteHex, codeStr, ok := strings.Cut(rest, ":")
			if !ok {
				fatalf("bad fake-stream-fail spec %q", arg)
			}
			n, err := strconv.Atoi(count)
			if err != nil {
				fatalf("bad stream-fail count: %v", err)
			}
			code, err := strconv.Atoi(codeStr)
			if err != nil {
				fatalf("bad stream-fail code: %v", err)
			}
			writeBytes(n, decodeByte(byteHex))
			syncStdout()
			fmt.Fprintln(os.Stderr, "fake ffmpeg: simulated failure after writing output")
			os.Exit(code)
		case strings.HasPrefix(arg, "fake-exit:"):
			code, err := strconv.Atoi(strings.TrimPrefix(arg, "fake-exit:"))
			if err != nil {
				fatalf("bad exit code: %v", err)
			}
			fmt.Fprintln(os.Stderr, "fake ffmpeg: simulated failure")
			os.Exit(code)
		case arg == "fake-hang":
			startHeartbeat(markerDir, pid)
			for {
				time.Sleep(time.Second)
			}
		}
	}
}

func appendEvent(dir, line string) {
	if dir == "" {
		return
	}
	f, err := os.OpenFile(dir+string(os.PathSeparator)+"events.log", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintln(f, line)
	f.Sync()
}

func startHeartbeat(dir string, pid int) {
	if dir == "" {
		return
	}
	f, err := os.Create(fmt.Sprintf("%s%chb-%d", dir, os.PathSeparator, pid))
	if err != nil {
		return
	}
	go func() {
		for n := 1; ; n++ {
			fmt.Fprintf(f, "%d\n", n)
			f.Sync()
			time.Sleep(50 * time.Millisecond)
		}
	}()
}

func writeBytes(n int, b byte) {
	buf := make([]byte, 1024)
	for i := range buf {
		buf[i] = b
	}
	for n > 0 {
		chunk := n
		if chunk > len(buf) {
			chunk = len(buf)
		}
		if _, err := os.Stdout.Write(buf[:chunk]); err != nil {
			return
		}
		n -= chunk
	}
}

func decodeByte(value string) byte {
	b, err := hex.DecodeString(value)
	if err != nil || len(b) != 1 {
		fatalf("bad byte %q", value)
	}
	return b[0]
}

func syncStdout() {
	os.Stdout.Sync()
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "fake ffmpeg: "+format+"\n", args...)
	os.Exit(1)
}
