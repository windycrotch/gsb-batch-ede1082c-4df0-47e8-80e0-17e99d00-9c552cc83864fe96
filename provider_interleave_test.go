// Copyright 2020 SEQSENSE, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package kinesisvideomanager_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	kvm "github.com/seqsense/kinesisvideomanager/v2"
	kvsm "github.com/seqsense/kinesisvideomanager/v2/kvsmockserver"
)

// blockTimecodes returns the relative block timecodes of a fragment.
func blockTimecodes(f kvsm.FragmentTest) []int16 {
	tcs := make([]int16, 0, len(f.Cluster.SimpleBlock))
	for _, b := range f.Cluster.SimpleBlock {
		tcs = append(tcs, b.Timecode)
	}
	return tcs
}

type responseCollector struct {
	mu       sync.Mutex
	events   []kvm.FragmentEvent
	done     chan struct{}
	closeOne sync.Once
}

func collectResponses(w kvm.BlockWriter) *responseCollector {
	c := &responseCollector{done: make(chan struct{})}
	go func() {
		defer c.closeOne.Do(func() { close(c.done) })
		for {
			fe, err := w.ReadResponse()
			if err != nil {
				return
			}
			c.mu.Lock()
			c.events = append(c.events, *fe)
			c.mu.Unlock()
		}
	}()
	return c
}

func (c *responseCollector) wait() []kvm.FragmentEvent {
	select {
	case <-c.done:
	case <-time.After(5 * time.Second):
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]kvm.FragmentEvent(nil), c.events...)
}

func (c *responseCollector) persistedTimecodes() []uint64 {
	var tcs []uint64
	for _, fe := range c.wait() {
		if fe.EventType == kvm.FRAGMENT_EVENT_PERSISTED {
			tcs = append(tcs, fe.FragmentTimecode)
		}
	}
	return tcs
}

func persistedTimecodes(fragments []kvsm.FragmentTest) []uint64 {
	tcs := make([]uint64, 0, len(fragments))
	for _, f := range fragments {
		tcs = append(tcs, f.Cluster.Timecode)
	}
	return tcs
}

func assertUint64s(t *testing.T, what string, expected, actual []uint64) {
	t.Helper()
	if len(expected) != len(actual) {
		t.Fatalf("%s: expected %v, got %v", what, expected, actual)
	}
	for i := range expected {
		if expected[i] != actual[i] {
			t.Fatalf("%s: expected %v, got %v", what, expected, actual)
		}
	}
}

func assertInt16s(t *testing.T, what string, expected, actual []int16) {
	t.Helper()
	if len(expected) != len(actual) {
		t.Fatalf("%s: expected %v, got %v", what, expected, actual)
	}
	for i := range expected {
		if expected[i] != actual[i] {
			t.Fatalf("%s: expected %v, got %v", what, expected, actual)
		}
	}
}

// TestProvider_TimeoutCleanUpNewBase verifies that a write after the connection
// timeout cleanup establishes a new base timecode instead of reusing the old
// one, and that every fragment is persisted exactly once.
func TestProvider_TimeoutCleanUpNewBase(t *testing.T) {
	var attempts int32
	server := kvsm.NewKinesisVideoServer(
		kvsm.WithPutMediaHook(func(timecode uint64, f *kvsm.FragmentTest, w http.ResponseWriter) bool {
			atomic.AddInt32(&attempts, 1)
			return true
		}),
	)
	defer server.Close()

	pro := newProvider(t, server)

	start := time.Now()
	startMillis := uint64(start.UnixNano() / int64(time.Millisecond))

	w, err := pro.PutMedia(
		kvm.WithProducerStartTimestamp(start),
		kvm.WithConnectionTimeout(50*time.Millisecond),
		kvm.OnError(func(e error) { t.Logf("OnError: %v", e) }),
	)
	if err != nil {
		t.Fatal(err)
	}
	collector := collectResponses(w)

	if err := w.Write(&kvm.BlockWithBaseTimecode{Timecode: 1000, Block: newBlock(0)}); err != nil {
		t.Fatal(err)
	}
	// Let the connection be cleaned up by the timeout.
	time.Sleep(150 * time.Millisecond)
	if err := w.Write(&kvm.BlockWithBaseTimecode{Timecode: 5000, Block: newBlock(0)}); err != nil {
		t.Fatalf("write after timeout: %v", err)
	}
	time.Sleep(20 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := w.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	collector.wait()

	persisted := server.PersistedFragments()
	assertUint64s(t, "persisted timecodes", []uint64{startMillis + 1000, startMillis + 5000}, persistedTimecodes(persisted))
	for _, f := range persisted {
		assertInt16s(t, fmt.Sprintf("block timecodes of %d", f.Cluster.Timecode), []int16{0}, blockTimecodes(f))
	}
	if n := int(atomic.LoadInt32(&attempts)); n != 2 {
		t.Errorf("expected 2 PutMedia requests, got %d", n)
	}
	assertUint64s(t, "PERSISTED event timecodes", persistedTimecodes(persisted), collector.persistedTimecodes())
}

// TestProvider_TimeoutDiscardsPreparedConn verifies that a connection prepared
// but never activated before the timeout is discarded without producing an
// empty PutMedia request.
func TestProvider_TimeoutDiscardsPreparedConn(t *testing.T) {
	var attempts int32
	server := kvsm.NewKinesisVideoServer(
		kvsm.WithPutMediaHook(func(timecode uint64, f *kvsm.FragmentTest, w http.ResponseWriter) bool {
			atomic.AddInt32(&attempts, 1)
			return true
		}),
	)
	defer server.Close()

	pro := newProvider(t, server)

	w, err := pro.PutMedia(
		kvm.WithConnectionTimeout(50*time.Millisecond),
		kvm.OnError(func(e error) { t.Logf("OnError: %v", e) }),
	)
	if err != nil {
		t.Fatal(err)
	}
	collector := collectResponses(w)

	// The second write prepares the next connection (relative timecode > 8000).
	if err := w.Write(&kvm.BlockWithBaseTimecode{Timecode: 9001, Block: newBlock(0)}); err != nil {
		t.Fatal(err)
	}
	if err := w.Write(&kvm.BlockWithBaseTimecode{Timecode: 17100, Block: newBlock(0)}); err != nil {
		t.Fatal(err)
	}
	// The timeout cleans both the active and the prepared connection.
	time.Sleep(150 * time.Millisecond)

	// A new write must establish a new base from 30000.
	if err := w.Write(&kvm.BlockWithBaseTimecode{Timecode: 30000, Block: newBlock(0)}); err != nil {
		t.Fatalf("write after timeout: %v", err)
	}
	time.Sleep(20 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := w.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	collector.wait()

	persisted := server.PersistedFragments()
	assertUint64s(t, "persisted timecodes", []uint64{9001, 30000}, persistedTimecodes(persisted))
	assertInt16s(t, "first fragment blocks", []int16{0, 8099}, blockTimecodes(persisted[0]))
	assertInt16s(t, "second fragment blocks", []int16{0}, blockTimecodes(persisted[1]))
	if n := int(atomic.LoadInt32(&attempts)); n != 2 {
		t.Errorf("discarded prepared connection must not be sent: expected 2 PutMedia requests, got %d", n)
	}
	assertUint64s(t, "PERSISTED event timecodes", persistedTimecodes(persisted), collector.persistedTimecodes())
}

// TestProvider_SwitchRetryInterleaved verifies the timecode attribution and the
// event order when a connection switch and a fragment retry interleave.
func TestProvider_SwitchRetryInterleaved(t *testing.T) {
	var mu sync.Mutex
	dropped := map[uint64]bool{}
	var target uint64

	server := kvsm.NewKinesisVideoServer(
		kvsm.WithPutMediaHook(func(timecode uint64, f *kvsm.FragmentTest, w http.ResponseWriter) bool {
			mu.Lock()
			defer mu.Unlock()
			if target != 0 && timecode == target && !dropped[timecode] {
				dropped[timecode] = true
				// Inject a Kinesis error event before the fragment is stored.
				if _, err := w.Write([]byte(fmt.Sprintf(fragmentEventFmt, timecode))); err != nil {
					t.Error(err)
				}
				return false
			}
			return true
		}),
	)
	defer server.Close()

	pro := newProvider(t, server)

	start := time.Now()
	startMillis := uint64(start.UnixNano() / int64(time.Millisecond))

	var onError int32
	w, err := pro.PutMedia(
		kvm.WithProducerStartTimestamp(start),
		kvm.WithPutMediaRetry(2, 20*time.Millisecond),
		kvm.OnError(func(e error) {
			atomic.AddInt32(&onError, 1)
			t.Logf("unexpected OnError: %v", e)
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	collector := collectResponses(w)

	mu.Lock()
	target = startMillis + 10001
	mu.Unlock()

	// 1000 and 9000 form the first connection; 10001 is the first fragment of
	// the second connection and is retried; 43000 forces a third connection.
	for _, tc := range []uint64{1000, 9000, 10001, 10002, 43000, 43001} {
		if err := w.Write(&kvm.BlockWithBaseTimecode{Timecode: tc, Block: newBlock(0)}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := w.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	collector.wait()

	persisted := server.PersistedFragments()
	expected := []uint64{
		startMillis + 1000,  // connection 1: blocks 1000, 9000
		startMillis + 10001, // connection 2, retried: blocks 10001, 10002
		startMillis + 43000, // connection 3: blocks 43000, 43001
	}
	assertUint64s(t, "persisted connection timecodes", expected, persistedTimecodes(persisted))
	assertInt16s(t, "connection 1 blocks", []int16{0, 8000}, blockTimecodes(persisted[0]))
	assertInt16s(t, "retried connection 2 blocks", []int16{0, 1}, blockTimecodes(persisted[1]))
	assertInt16s(t, "connection 3 blocks", []int16{0, 1}, blockTimecodes(persisted[2]))

	counts := server.PersistedCountPerTimecode()
	for tc, n := range counts {
		if n != 1 {
			t.Errorf("fragment %d persisted %d times", tc, n)
		}
	}
	if n := int(atomic.LoadInt32(&onError)); n != 0 {
		t.Errorf("expected no OnError after a successful retry, got %d", n)
	}
	assertUint64s(t, "PERSISTED event timecodes", persistedTimecodes(persisted), collector.persistedTimecodes())
}

// TestProvider_RetryAfterSwitchKeepsBase verifies that a fragment retried
// after the writer already switched to the next connection keeps the base
// timecode of the connection it was written to. The retried fragment must not
// be attributed to the new connection nor duplicated.
func TestProvider_RetryAfterSwitchKeepsBase(t *testing.T) {
	var mu sync.Mutex
	dropped := map[uint64]bool{}
	var target uint64

	server := kvsm.NewKinesisVideoServer(
		kvsm.WithPutMediaHook(func(timecode uint64, f *kvsm.FragmentTest, w http.ResponseWriter) bool {
			mu.Lock()
			defer mu.Unlock()
			if target != 0 && timecode == target && !dropped[timecode] {
				dropped[timecode] = true
				// Fail the HTTP request after the fragment has been unmarshalled,
				// so the retry starts after the next connection is prepared.
				time.Sleep(60 * time.Millisecond)
				w.WriteHeader(500)
				if _, err := w.Write([]byte("Dummy error")); err != nil {
					t.Error(err)
				}
				return false
			}
			return true
		}),
	)
	defer server.Close()

	pro := newProvider(t, server)

	start := time.Now()
	startMillis := uint64(start.UnixNano() / int64(time.Millisecond))

	w, err := pro.PutMedia(
		kvm.WithProducerStartTimestamp(start),
		kvm.WithPutMediaRetry(3, 10*time.Millisecond),
	)
	if err != nil {
		t.Fatal(err)
	}
	collector := collectResponses(w)

	mu.Lock()
	target = startMillis + 9000
	mu.Unlock()

	// connection 1 is based at 1000 and holds 1000 and 9000.
	// The 9000 fragment fails once; the retry must use base 1000, so the
	// block timecode stays 8000.
	for _, tc := range []uint64{1000, 9000, 10001, 10002} {
		if err := w.Write(&kvm.BlockWithBaseTimecode{Timecode: tc, Block: newBlock(0)}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := w.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	collector.wait()

	persisted := server.PersistedFragments()
	assertUint64s(t, "persisted connection timecodes", []uint64{
		startMillis + 1000,  // connection 1, retried: blocks 1000, 9000
		startMillis + 10001, // connection 2: blocks 10001, 10002
	}, persistedTimecodes(persisted))
	assertInt16s(t, "retried connection 1 blocks", []int16{0, 8000}, blockTimecodes(persisted[0]))
	assertInt16s(t, "connection 2 blocks", []int16{0, 1}, blockTimecodes(persisted[1]))

	counts := server.PersistedCountPerTimecode()
	for tc, n := range counts {
		if n != 1 {
			t.Errorf("fragment %d persisted %d times", tc, n)
		}
	}
	assertUint64s(t, "PERSISTED event timecodes", persistedTimecodes(persisted), collector.persistedTimecodes())
}

// TestProvider_DisconnectRetryOnSwitch verifies that a connection dropped by
// the server is retried on the same base timecode while the writer is already
// preparing the next connection.
func TestProvider_DisconnectRetryOnSwitch(t *testing.T) {
	var mu sync.Mutex
	disconnected := false
	var target uint64

	var server *kvsm.KinesisVideoServer
	server = kvsm.NewKinesisVideoServer(
		kvsm.WithPutMediaHook(func(timecode uint64, f *kvsm.FragmentTest, w http.ResponseWriter) bool {
			mu.Lock()
			defer mu.Unlock()
			if target != 0 && timecode == target && !disconnected {
				disconnected = true
				t.Logf("disconnect injected: timecode=%d", timecode)
				server.CloseClientConnections()
				return false
			}
			return true
		}),
	)
	defer server.Close()

	pro := newProvider(t, server)

	start := time.Now()
	startMillis := uint64(start.UnixNano() / int64(time.Millisecond))

	w, err := pro.PutMedia(
		kvm.WithProducerStartTimestamp(start),
		kvm.WithPutMediaRetry(3, 10*time.Millisecond),
	)
	if err != nil {
		t.Fatal(err)
	}
	collector := collectResponses(w)

	mu.Lock()
	target = startMillis + 9000
	mu.Unlock()

	for _, tc := range []uint64{1000, 9000, 10001, 10002} {
		if err := w.Write(&kvm.BlockWithBaseTimecode{Timecode: tc, Block: newBlock(0)}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := w.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	collector.wait()

	persisted := server.PersistedFragments()
	assertUint64s(t, "persisted connection timecodes", []uint64{
		startMillis + 1000,
		startMillis + 10001,
	}, persistedTimecodes(persisted))
	assertInt16s(t, "retried connection blocks", []int16{0, 8000}, blockTimecodes(persisted[0]))
	assertInt16s(t, "next connection blocks", []int16{0, 1}, blockTimecodes(persisted[1]))

	counts := server.PersistedCountPerTimecode()
	for tc, n := range counts {
		if n != 1 {
			t.Errorf("fragment %d persisted %d times", tc, n)
		}
	}
	assertUint64s(t, "PERSISTED event timecodes", persistedTimecodes(persisted), collector.persistedTimecodes())
}

// TestProvider_RetryExhaustedOnError verifies that an exhausted retry reports
// an identifiable error through OnError and that the error text does not leak
// the presigned URL credentials.
func TestProvider_RetryExhaustedOnError(t *testing.T) {
	server := kvsm.NewKinesisVideoServer(
		kvsm.WithPutMediaHook(func(timecode uint64, f *kvsm.FragmentTest, w http.ResponseWriter) bool {
			w.WriteHeader(500)
			if _, err := w.Write([]byte(
				`signature error: X-Amz-Credential=AKIDEXAMPLE&X-Amz-Signature=deadbeef&X-Amz-Security-Token=sessiontoken`,
			)); err != nil {
				t.Error(err)
			}
			return false
		}),
	)
	defer server.Close()

	pro := newProvider(t, server)

	var mu sync.Mutex
	var errs []error
	w, err := pro.PutMedia(
		kvm.WithPutMediaRetry(2, 10*time.Millisecond),
		kvm.OnError(func(e error) {
			mu.Lock()
			errs = append(errs, e)
			mu.Unlock()
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	collector := collectResponses(w)

	if err := w.Write(&kvm.BlockWithBaseTimecode{Timecode: 1000, Block: newBlock(0)}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := w.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	collector.wait()

	mu.Lock()
	defer mu.Unlock()
	if len(errs) != 1 {
		t.Fatalf("expected exactly 1 OnError, got %d: %v", len(errs), errs)
	}
	errReported := errs[0]
	if !errors.Is(errReported, kvm.ErrPutMediaRetryExhausted) {
		t.Errorf("expected ErrPutMediaRetryExhausted, got %v", errReported)
	}
	msg := errReported.Error()
	for _, secret := range []string{"deadbeef", "AKIDEXAMPLE", "sessiontoken"} {
		if strings.Contains(msg, secret) {
			t.Errorf("error leaks credential %q: %s", secret, msg)
		}
	}
	if !strings.Contains(msg, "500") {
		t.Errorf("error should keep the server status: %s", msg)
	}
	if n := len(server.PersistedFragments()); n != 0 {
		t.Errorf("no fragment must be persisted on exhausted retry, got %d", n)
	}
	if n := len(collector.events); n != 0 {
		t.Errorf("no fragment event must be delivered on exhausted retry, got %d", n)
	}
}

// TestProvider_ShutdownStopsPersistentEvents verifies that no new persistence
// happens after Shutdown returned, and that the PERSISTED events seen by the
// caller match the server order.
func TestProvider_ShutdownStopsPersistentEvents(t *testing.T) {
	server := kvsm.NewKinesisVideoServer(
		kvsm.WithPutMediaHook(func(timecode uint64, f *kvsm.FragmentTest, w http.ResponseWriter) bool {
			time.Sleep(2 * time.Millisecond)
			return true
		}),
	)
	defer server.Close()

	pro := newProvider(t, server)

	w, err := pro.PutMedia(kvm.WithPutMediaRetry(2, 5*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	collector := collectResponses(w)

	// Step by 1000ms so the timecode jumps trigger connection switches.
	for i := uint64(0); i < 20; i++ {
		if err := w.Write(&kvm.BlockWithBaseTimecode{Timecode: 1000 + i*1000, Block: newBlock(0)}); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := w.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}

	persistedAtShutdown := server.PersistedFragments()
	collector.wait()

	// Nothing may be persisted after Shutdown returned.
	time.Sleep(100 * time.Millisecond)
	persistedAfter := server.PersistedFragments()
	if len(persistedAtShutdown) != len(persistedAfter) {
		t.Errorf("fragment persisted after Shutdown returned: %d -> %d",
			len(persistedAtShutdown), len(persistedAfter))
	}
	if n := len(persistedAtShutdown); n == 0 {
		t.Fatal("no fragment persisted")
	}

	counts := server.PersistedCountPerTimecode()
	for tc, n := range counts {
		if n != 1 {
			t.Errorf("fragment %d persisted %d times", tc, n)
		}
	}
	assertUint64s(t, "PERSISTED event timecodes", persistedTimecodes(persistedAtShutdown), collector.persistedTimecodes())

	// ReadResponse must keep returning io.EOF after Shutdown.
	if _, err := w.ReadResponse(); err != io.EOF {
		t.Errorf("expected io.EOF after Shutdown, got %v", err)
	}
}

// TestProvider_WriteAfterShutdown verifies that Write after Shutdown or Close
// neither submits a fragment nor panics.
func TestProvider_WriteAfterShutdown(t *testing.T) {
	for name, shutdown := range map[string]func(*testing.T, kvm.BlockWriter){
		"Shutdown": func(t *testing.T, w kvm.BlockWriter) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := w.Shutdown(ctx); err != nil {
				t.Fatalf("Shutdown: %v", err)
			}
		},
		"Close": func(t *testing.T, w kvm.BlockWriter) {
			if err := w.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			server := kvsm.NewKinesisVideoServer()
			defer server.Close()
			pro := newProvider(t, server)

			w, err := pro.PutMedia(kvm.OnError(func(e error) {}))
			if err != nil {
				t.Fatal(err)
			}
			go func() {
				for {
					if _, err := w.ReadResponse(); err != nil {
						return
					}
				}
			}()
			time.Sleep(10 * time.Millisecond)

			shutdown(t, w)

			if err := w.Write(&kvm.BlockWithBaseTimecode{Timecode: 1234567, Block: newBlock(0)}); err != nil {
				t.Fatalf("Write after shutdown must not fail: %v", err)
			}
			time.Sleep(50 * time.Millisecond)

			if _, ok := server.GetFragment(1234567); ok {
				t.Error("fragment submitted after shutdown")
			}
		})
	}
}

// TestProvider_ConcurrentCloseWriteStress verifies that a concurrent Close and
// Write never panics, and that Write after Close does not submit a fragment.
func TestProvider_ConcurrentCloseWriteStress(t *testing.T) {
	server := kvsm.NewKinesisVideoServer()
	defer server.Close()

	for i := 0; i < 200; i++ {
		pro := newProvider(t, server)
		w, err := pro.PutMedia(kvm.OnError(func(e error) {}))
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			for {
				if _, err := w.ReadResponse(); err != nil {
					return
				}
			}
		}()

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = w.Close()
		}()
		go func() {
			defer wg.Done()
			_ = w.Write(&kvm.BlockWithBaseTimecode{
				Timecode: uint64(i + 1),
				Block:    newBlock(0),
			})
		}()
		wg.Wait()

		// A Write issued after Close returned must never be submitted.
		afterCloseTC := uint64(1_000_000 + i)
		if err := w.Write(&kvm.BlockWithBaseTimecode{Timecode: afterCloseTC, Block: newBlock(0)}); err != nil {
			t.Fatalf("Write after Close: %v", err)
		}
		if _, ok := server.GetFragment(afterCloseTC); ok {
			t.Fatalf("fragment %d submitted after Close", afterCloseTC)
		}
	}
}
