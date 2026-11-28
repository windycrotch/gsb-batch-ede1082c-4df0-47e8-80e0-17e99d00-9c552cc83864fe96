package restream

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shaunschembri/restreamer/pkg/restream/provider"
)

// --- test harness -----------------------------------------------------------

// fixture is a configurable upstream HLS origin used by the session tests.
type fixture struct {
	mu sync.Mutex

	playlist string
	// playlistStatus, when non-zero, is used for every media playlist response
	// so the "persistent 5xx" scenario can be reproduced.
	playlistStatus int
	// segmentStatus maps a segment path to a status code to serve instead of
	// the segment body.
	segmentStatus map[string]int
	// segments maps a segment path to its payload.
	segments map[string][]byte
	// key is served at keys/<name>.
	keys map[string][]byte

	// truncated marks segment paths whose advertised Content-Length exceeds the
	// bytes actually sent, simulating an origin that closes mid-body.
	truncated map[string]bool

	playlistHits int64
	segmentHits  map[string]int64
	keyHits      int64
}

func newFixture() *fixture {
	return &fixture{
		segmentStatus: make(map[string]int),
		segments:      make(map[string][]byte),
		keys:          make(map[string][]byte),
		truncated:     make(map[string]bool),
		segmentHits:   make(map[string]int64),
	}
}

func (f *fixture) setPlaylist(body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.playlist = body
}

func (f *fixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path

	if strings.HasSuffix(path, ".m3u8") {
		f.mu.Lock()
		f.playlistHits++
		body := f.playlist
		status := f.playlistStatus
		f.mu.Unlock()

		if status != 0 {
			http.Error(w, "upstream failure", status)
			return
		}

		_, _ = w.Write([]byte(body))
		return
	}

	if strings.HasPrefix(path, "/keys/") {
		f.mu.Lock()
		f.keyHits++
		key, ok := f.keys[strings.TrimPrefix(path, "/keys/")]
		f.mu.Unlock()

		if !ok {
			http.NotFound(w, r)
			return
		}

		_, _ = w.Write(key)
		return
	}

	f.mu.Lock()
	f.segmentHits[path]++
	status := f.segmentStatus[path]
	body, ok := f.segments[path]
	truncated := f.truncated[path]
	f.mu.Unlock()

	if status != 0 {
		http.Error(w, "segment failure", status)
		return
	}
	if !ok {
		http.NotFound(w, r)
		return
	}

	if truncated {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)+512))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
		// Return without writing the advertised remainder; net/http closes the
		// connection with a short body.
		return
	}

	_, _ = w.Write(body)
}

func (f *fixture) setPlaylistStatus(status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.playlistStatus = status
}

func (f *fixture) setSegment(path string, status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.segmentStatus[path] = status
}

func (f *fixture) hits(path string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.segmentHits[path]
}

func (f *fixture) playlistCalls() int64 {
	return atomic.LoadInt64(&f.playlistHits)
}

// startFixture launches the fixture and returns the base URL.
func startFixture(t *testing.T, f *fixture) string {
	t.Helper()

	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)

	return srv.URL
}

// syncBuffer is a goroutine-safe writer that also signals each write so tests
// can wait for output instead of polling the whole buffer.
type syncBuffer struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	writes int64
	notify chan struct{}
}

func newSyncBuffer() *syncBuffer {
	return &syncBuffer{notify: make(chan struct{}, 1024)}
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	n, err := b.buf.Write(p)
	b.mu.Unlock()

	b.notify <- struct{}{}

	return n, err
}

func (b *syncBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()

	out := make([]byte, b.buf.Len())
	copy(out, b.buf.Bytes())

	return out
}

func (b *syncBuffer) String() string { return string(b.Bytes()) }

func (b *syncBuffer) len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}

// seqMarker produces a deterministic per-sequence payload so tests can check
// exactly which segments were written and in which order.
func seqMarker(seq uint64) []byte {
	return []byte(fmt.Sprintf("SEG[%03d]", seq))
}

// mediaPlaylistWith builds a live media playlist for the given sequence range.
func mediaPlaylistWith(prefix string, base uint64, seqs ...uint64) string {
	var b strings.Builder

	b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:1\n")
	fmt.Fprintf(&b, "#EXT-X-MEDIA-SEQUENCE:%d\n", base)
	for _, seq := range seqs {
		fmt.Fprintf(&b, "#EXTINF:1.0,\n%s/seg%d.ts\n", prefix, seq)
	}

	return b.String()
}

func newRestreamTest(w *syncBuffer, userAgent string) *Restream {
	return &Restream{
		Writer:         w,
		UserAgent:      userAgent,
		MaxBandwidth:   10 * mbDivider,
		ReadBufferSize: 4096,
		Retry:          &RetryPolicy{MaxRetries: 2, Delay: 5 * time.Millisecond},
	}
}

// --- tests ------------------------------------------------------------------

// TestSegmentTruncatedMidBodyFailsSession verifies that a segment whose body is
// cut short by the origin is treated as a failure, not as a normal end of
// segment. The session must report an error and stop.
func TestSegmentTruncatedMidBodyFailsSession(t *testing.T) {
	f := newFixture()
	f.setPlaylist(mediaPlaylistWith("/s", 0, 0))
	f.segments["/s/seg0.ts"] = bytes.Repeat([]byte("Z"), 64)
	// Advertise a Content-Length larger than the bytes actually sent, then
	// close the connection: the client sees io.ErrUnexpectedEOF mid-body.
	f.truncated = map[string]bool{"/s/seg0.ts": true}

	base := startFixture(t, f)
	w := newSyncBuffer()

	r := newRestreamTest(w, "test")
	r.ReadBufferSize = 16

	err := r.Start(context.Background(), base+"/live.m3u8")
	if err == nil {
		t.Fatalf("expected an error for a truncated segment, got nil (wrote %d bytes)", w.len())
	}

	if !strings.Contains(err.Error(), "reading stream") {
		t.Fatalf("error %q should mention the failed read", err)
	}
}

// TestPersistent5xxTerminatesSession reproduces the "infinite retry" bug: when
// a segment request keeps returning 5xx the session must fail after a bounded
// number of attempts, leaving the already-written segments intact.
func TestPersistent5xxTerminatesSession(t *testing.T) {
	f := newFixture()
	f.setPlaylist(mediaPlaylistWith("/s", 0, 0, 1))
	f.segments["/s/seg0.ts"] = seqMarker(0)
	f.setSegment("/s/seg1.ts", http.StatusInternalServerError)

	base := startFixture(t, f)
	w := newSyncBuffer()

	r := newRestreamTest(w, "test")

	done := make(chan error, 1)
	go func() {
		done <- r.Start(context.Background(), base+"/live.m3u8")
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected Start to fail on persistent 5xx, got nil")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not terminate on persistent 5xx (session hung)")
	}

	if got, want := f.hits("/s/seg1.ts"), int64(3); got != want {
		t.Fatalf("segment 1 attempted %d times, want %d (initial + 2 retries)", got, want)
	}

	// The healthy first segment must have been written completely.
	if !strings.Contains(w.String(), "SEG[000]") {
		t.Fatalf("expected healthy segment 0 to be written, got %q", w.String())
	}
	if strings.Contains(w.String(), "SEG[001]") {
		t.Fatalf("failed segment 1 must not be written, got %q", w.String())
	}
}

// TestUnsupportedKeyMethodFailsWithoutWritingPlaintext verifies that a segment
// declaring an unsupported key method ends the session with an error and never
// writes the undecrypted payload.
func TestUnsupportedKeyMethodFailsWithoutWritingPlaintext(t *testing.T) {
	f := newFixture()
	f.setPlaylist("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n" +
		"#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"keys/k.key\"\n" +
		"#EXTINF:1.0,\n/s/seg0.ts\n")
	f.segments["/s/seg0.ts"] = []byte("ENCRYPTED-PLAINTEXT-MUST-NOT-APPEAR")

	base := startFixture(t, f)
	w := newSyncBuffer()

	r := newRestreamTest(w, "test")

	err := r.Start(context.Background(), base+"/live.m3u8")
	if err == nil {
		t.Fatal("expected Start to fail on unsupported key method, got nil")
	}

	if !strings.Contains(err.Error(), "SAMPLE-AES") {
		t.Fatalf("error %q should name the unsupported key method", err)
	}

	if w.len() != 0 {
		t.Fatalf("no bytes may be written for an unsupported key method, got %q", w.String())
	}
}

// TestCancellationStopsPromptly verifies that cancelling the context stops the
// session quickly, stops the background writer, and produces no further bytes.
func TestCancellationStopsPromptly(t *testing.T) {
	f := newFixture()
	f.setPlaylist(mediaPlaylistWith("/s", 0, 0, 1, 2, 3))
	for i := uint64(0); i < 4; i++ {
		f.segments[fmt.Sprintf("/s/seg%d.ts", i)] = seqMarker(i)
	}

	base := startFixture(t, f)
	w := newSyncBuffer()

	r := newRestreamTest(w, "test")

	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() {
		done <- r.Start(ctx, base+"/live.m3u8")
	}()

	// Wait for at least one segment to be written, then cancel.
	select {
	case <-w.notify:
	case <-time.After(3 * time.Second):
		t.Fatal("no output produced before cancellation")
	}
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("cancelled session should return nil, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Start did not return after context cancellation")
	}

	// No further output may be appended after Start returns.
	before := w.len()
	time.Sleep(150 * time.Millisecond)
	if after := w.len(); after != before {
		t.Fatalf("writer received %d extra bytes after cancellation", after-before)
	}
}

// TestCancellationWhileRetryingStopsPromptly verifies that a session blocked on
// a retrying upstream request still stops promptly when cancelled.
func TestCancellationWhileRetryingStopsPromptly(t *testing.T) {
	f := newFixture()
	f.setPlaylist(mediaPlaylistWith("/s", 0, 1))
	f.segments["/s/seg0.ts"] = seqMarker(0)
	f.setSegment("/s/seg1.ts", http.StatusInternalServerError)

	base := startFixture(t, f)
	w := newSyncBuffer()

	r := newRestreamTest(w, "test")
	r.Retry = &RetryPolicy{MaxRetries: 1000, Delay: time.Hour}

	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() {
		done <- r.Start(ctx, base+"/live.m3u8")
	}()

	// Wait until segment 1 has been attempted at least once (writer is now in
	// a long retry wait), then cancel.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if f.hits("/s/seg1.ts") >= 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("cancelled session should return nil, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Start did not return promptly when cancelled during retry")
	}
}

// TestVariantSwitchWritesEachSequenceAtMostOnce drives the Restream with a fake
// provider that switches the sequence baseline mid-session, asserting that no
// sequence number is written twice and the new variant's first segment is not
// skipped.
func TestVariantSwitchWritesEachSequenceAtMostOnce(t *testing.T) {
	var calls int32

	paths := []string{"/a/100.ts", "/a/101.ts", "/b/99.ts", "/b/100.ts", "/b/101.ts", "/b/102.ts"}
	body := map[string][]byte{}
	for _, url := range paths {
		body[url] = []byte(url)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := body[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)

	var p fakeProvider
	p.onGet = func() ([]provider.Segment, time.Duration, error) {
		switch atomic.AddInt32(&calls, 1) {
		case 1:
			return []provider.Segment{{SeqNo: 100, URL: srv.URL + "/a/100.ts"}, {SeqNo: 101, URL: srv.URL + "/a/101.ts"}}, 0, nil
		case 2:
			// Variant switch: new baseline overlaps and then continues.
			return []provider.Segment{
				{SeqNo: 99, URL: srv.URL + "/b/99.ts"},
				{SeqNo: 100, URL: srv.URL + "/b/100.ts"},
				{SeqNo: 101, URL: srv.URL + "/b/101.ts"},
			}, 0, nil
		case 3:
			return []provider.Segment{{SeqNo: 102, URL: srv.URL + "/b/102.ts"}}, 0, nil
		default:
			return nil, 0, provider.ErrEndOfStream
		}
	}

	w := newSyncBuffer()
	r := &Restream{
		Writer:          w,
		SegmentProvider: &p,
		MaxBandwidth:    10 * mbDivider,
		ReadBufferSize:  4096,
	}

	if err := r.Start(context.Background(), "http://unused"); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Invariants:
	//   * every sequence number is written at most once (no duplicates);
	//   * the new variant's first *unwritten* sequence (99) is not skipped,
	//     while its overlapping 100/101 are not replayed;
	//   * writing continues with 102 after the switch.
	want := "/a/100.ts/a/101.ts/b/99.ts/b/102.ts"
	if got := w.String(); got != want {
		t.Fatalf("written output = %q, want %q (each sequence once, no skips, no duplicates)", got, want)
	}
}

// --- fake provider ----------------------------------------------------------

type fakeProvider struct {
	onGet func() ([]provider.Segment, time.Duration, error)
}

func (f *fakeProvider) Get(ctx context.Context, bandwidth uint32) ([]provider.Segment, time.Duration, error) {
	return f.onGet()
}

func (f *fakeProvider) Info() string { return "fake" }

// --- AES fixture ------------------------------------------------------------

// TestEncryptedSegmentRoundTrip verifies that a correctly AES-128 encrypted
// multi-chunk segment decrypts to the original payload (padding stripped once).
func TestEncryptedSegmentRoundTrip(t *testing.T) {
	// Plaintext sizes chosen to exercise the chunk boundary edge cases:
	//   * an exact multiple of the read buffer, which makes the reader return a
	//     trailing zero-byte EOF read after the last full chunk;
	//   * a partial final chunk;
	//   * a plaintext whose ciphertext (after PKCS#7) is exactly two read
	//     buffers, so padding is entirely in the surfaced trailing EOF chunk.
	sizes := []int{
		decrypterBuffer*3 + 17*aes.BlockSize,
		decrypterBuffer * 2,               // exact multiple -> extra zero-length EOF read
		decrypterBuffer*2 - aes.BlockSize, // ciphertext = 2*decrypterBuffer
		aes.BlockSize,
	}
	for _, plaintextSize := range sizes {
		t.Run(fmt.Sprintf("size=%d", plaintextSize), func(t *testing.T) {
			testEncryptedRoundTrip(t, plaintextSize)
		})
	}
}

func testEncryptedRoundTrip(t *testing.T, plaintextSize int) {
	t.Helper()

	key := []byte("0123456789abcdef")
	iv := []byte("abcdef0123456789")

	plaintext := bytes.Repeat([]byte("0123456789ABCDEF"), plaintextSize/aes.BlockSize)

	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}

	padded := padPKCS7(plaintext, aes.BlockSize)
	ciphertext := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ciphertext, padded)

	f := newFixture()
	f.setPlaylist("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n" +
		fmt.Sprintf("#EXT-X-KEY:METHOD=AES-128,URI=\"keys/k.key\",IV=0x%s\n", hex.EncodeToString(iv)) +
		"#EXTINF:1.0,\n/s/seg0.ts\n#EXT-X-ENDLIST\n")
	f.keys["k.key"] = key
	f.segments["/s/seg0.ts"] = ciphertext

	base := startFixture(t, f)
	w := newSyncBuffer()

	r := newRestreamTest(w, "test")

	if err := r.Start(context.Background(), base+"/live.m3u8"); err != nil {
		t.Fatalf("Start: %v", err)
	}

	if !bytes.Equal(w.Bytes(), plaintext) {
		t.Fatalf("decrypted output mismatch: got %d bytes, want %d", w.len(), len(plaintext))
	}
}

func padPKCS7(data []byte, blockSize int) []byte {
	pad := blockSize - len(data)%blockSize
	return append(data, bytes.Repeat([]byte{byte(pad)}, pad)...)
}
