package main

import (
	"io"
	"os"
	"strings"
	"sync"
	"testing"
)

// captureStdout runs fn while capturing everything written to os.Stdout.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()

	old := os.Stdout

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stdout = w

	readDone := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(r)
		readDone <- string(b)
	}()

	func() {
		defer func() {
			w.Close()
			os.Stdout = old
		}()
		fn()
	}()

	return <-readDone
}

func rawBuffers(channels, bins int) [][]float64 {
	bufs := make([][]float64, channels)
	for ch := range bufs {
		bufs[ch] = make([]float64, bins)
		for b := range bufs[ch] {
			bufs[ch][b] = float64(ch*100 + b + 1)
		}
	}
	return bufs
}

func countFields(line string) int {
	return len(strings.Fields(line))
}

// Every Write must emit exactly one line of channels*bins numbers.
func TestRawOutputLineLengthCombinations(t *testing.T) {
	for _, mirror := range []bool{false, true} {
		for _, invert := range []bool{false, true} {
			for _, channels := range []int{1, 2} {
				for _, bins := range []int{1, 5, 50} {
					out := NewRawOutput()
					if err := out.Init(44100, 1024); err != nil {
						t.Fatalf("Init: %v", err)
					}
					out.SetBinCount(bins)
					out.SetMirrorOutput(mirror)
					out.SetInvertDraw(invert)

					bufs := rawBuffers(channels, bins)

					stdout := captureStdout(t, func() {
						if err := out.Write(bufs, channels); err != nil {
							t.Errorf("Write: %v", err)
						}
					})

					lines := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
					if len(lines) != 1 {
						t.Fatalf("mirror=%v invert=%v ch=%d bins=%d: %d lines, want 1",
							mirror, invert, channels, bins, len(lines))
					}

					if got := countFields(lines[0]); got != channels*bins {
						t.Fatalf("mirror=%v invert=%v ch=%d bins=%d: %d values in line, want %d",
							mirror, invert, channels, bins, got, channels*bins)
					}
				}
			}
		}
	}
}

// A buffer shorter than the requested bin count must not panic and must still
// produce a single well-formed line.
func TestRawOutputShortBuffer(t *testing.T) {
	out := NewRawOutput()
	if err := out.Init(44100, 1024); err != nil {
		t.Fatalf("Init: %v", err)
	}
	out.SetBinCount(50)

	stdout := captureStdout(t, func() {
		if err := out.Write(rawBuffers(2, 4), 2); err != nil {
			t.Errorf("Write: %v", err)
		}
	})

	if got := countFields(stdout); got != 8 {
		t.Fatalf("short buffers produced %d values, want 8", got)
	}
}

// Concurrent writes must not interleave within a line.
func TestRawOutputConcurrentWritesStayWhole(t *testing.T) {
	out := NewRawOutput()
	if err := out.Init(44100, 1024); err != nil {
		t.Fatalf("Init: %v", err)
	}
	out.SetBinCount(7)
	out.SetMirrorOutput(true)

	bufs := rawBuffers(2, 7)

	var wg sync.WaitGroup

	stdout := captureStdout(t, func() {
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				out.Write(bufs, 2)
			}()
		}
		wg.Wait()
	})

	lines := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
	if len(lines) != 16 {
		t.Fatalf("got %d lines, want 16", len(lines))
	}
	for idx, line := range lines {
		if got := countFields(line); got != 14 {
			t.Fatalf("line %d has %d values, want 14", idx, got)
		}
	}
}
