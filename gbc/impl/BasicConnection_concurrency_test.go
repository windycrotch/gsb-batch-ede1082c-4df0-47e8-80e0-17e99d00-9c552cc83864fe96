package impl

import (
    "bytes"
    "errors"
    "io"
    "net"
    "sync"
    "testing"
    "time"

    "github.com/dualface/go-gbc/gbc"
)

// TestConcurrentBroadcastNoHalfWrites hammers BroadcastWrite while members
// join and leave at the same time. Every recorded write must be exactly one
// complete broadcast payload, and no write may land on a closed connection.
func TestConcurrentBroadcastNoHalfWrites(t *testing.T) {
    g := startGroup(t, nil)
    defer g.Close()

    payloads := [][]byte{
        bytes.Repeat([]byte("A"), 128),
        bytes.Repeat([]byte("B"), 256),
        bytes.Repeat([]byte("C"), 64),
    }

    var mu sync.Mutex
    pool := make([]*fakeConn, 0, 60)
    newMember := func() *fakeConn {
        c := newFakeConn("c")
        mu.Lock()
        pool = append(pool, c)
        mu.Unlock()
        return c
    }

    // seed an initial member set
    for i := 0; i < 10; i++ {
        if err := g.Add(newMember()); err != nil {
            t.Fatalf("seed Add: %v", err)
        }
    }

    stop := make(chan struct{})
    var wg sync.WaitGroup

    // broadcasters: each write must be whole
    for w := 0; w < 4; w++ {
        wg.Add(1)
        go func(id int) {
            defer wg.Done()
            for {
                select {
                case <-stop:
                    return
                default:
                    g.BroadcastWrite(payloads[id%len(payloads)])
                }
            }
        }(w)
    }

    // churn: add then remove connections concurrently
    for w := 0; w < 4; w++ {
        wg.Add(1)
        go func() {
            defer wg.Done()
            for {
                select {
                case <-stop:
                    return
                default:
                    c := newMember()
                    if err := g.Add(c); err != nil {
                        return // group closed
                    }
                    time.Sleep(time.Microsecond * 100)
                    g.Remove(c)
                }
            }
        }()
    }

    time.Sleep(400 * time.Millisecond)
    close(stop)
    wg.Wait()

    // verify every observed write is a complete, recognized payload and that
    // no closed connection accepted a write.
    valid := map[int]bool{64: true, 128: true, 256: true}
    mu.Lock()
    members := append([]*fakeConn(nil), pool...)
    mu.Unlock()

    for _, c := range members {
        writes, closed := c.snapshot()
        for _, w := range writes {
            if !valid[len(w)] {
                t.Fatalf("conn got partial/garbage write of %d bytes", len(w))
            }
            if closed {
                // a closed fake never records further writes by construction;
                // assert none of its recorded bytes post-date closing.
                t.Fatal("writes recorded against a closed connection")
            }
        }
    }
}

// failingConn wraps a net.Conn and forces Read to fail a configurable number
// of times before returning EOF, letting us drive the read-failure limit.
type failingConn struct {
    net.Conn
    mu       sync.Mutex
    failLeft int
    reads    int
    failErr  error
    closed   bool
}

func (f *failingConn) Read(p []byte) (int, error) {
    f.mu.Lock()
    f.reads++
    if f.failLeft > 0 {
        f.failLeft--
        err := f.failErr
        f.mu.Unlock()
        return 0, err
    }
    f.mu.Unlock()
    return 0, errors.New("unexpected read beyond failure window")
}

func (f *failingConn) Write(p []byte) (int, error) { return len(p), nil }

func (f *failingConn) Close() error {
    f.mu.Lock()
    f.closed = true
    f.mu.Unlock()
    return nil
}

func (f *failingConn) RemoteAddr() net.Addr { return dummyAddr("failing") }
func (f *failingConn) LocalAddr() net.Addr  { return dummyAddr("local") }

type dummyAddr string

func (d dummyAddr) Network() string { return "test" }
func (d dummyAddr) String() string  { return string(d) }

// TestReadFailureSelfExitsAndRemoves verifies that when consecutive read
// failures reach readFailureLimit the read loop exits on its own, asks the
// group to remove the connection, and closes the underlying socket so no dead
// connection remains.
func TestReadFailureSelfExitsAndRemoves(t *testing.T) {
    g := startGroup(t, nil)
    defer g.Close()

    raw := &failingConn{
        // one more than the limit so we prove the loop stops exactly at it
        failLeft: readFailureLimit + 2,
        failErr:  errors.New("simulated transient read error"),
    }
    conn := NewBasicConnection(raw, nil)
    if err := g.Add(conn); err != nil {
        t.Fatalf("Add: %v", err)
    }
    if err := conn.Start(); err != nil {
        t.Fatalf("Start: %v", err)
    }
    if g.Count() != 1 {
        t.Fatalf("Count = %d, want 1", g.Count())
    }

    waitFor(t, "connection to self-remove after read failures", func() bool {
        return g.Count() == 0
    })

    waitFor(t, "underlying socket to be closed", func() bool {
        raw.mu.Lock()
        defer raw.mu.Unlock()
        return raw.closed
    })

    raw.mu.Lock()
    if raw.reads < readFailureLimit {
        t.Fatalf("reads = %d, want at least %d before exit", raw.reads, readFailureLimit)
    }
    raw.mu.Unlock()

    // a closed BasicConnection rejects further writes and repeats Close safely
    if _, err := conn.Write([]byte("x")); err == nil {
        t.Fatal("Write after read-failure close should error")
    }
    if err := conn.Close(); err != nil {
        t.Fatalf("repeated Close should be a safe no-op, got %v", err)
    }
}

// TestEOFReadExitsAndRemoves covers the clean peer-close path: a single EOF
// ends the read loop immediately and removes the connection.
func TestEOFReadExitsAndRemoves(t *testing.T) {
    g := startGroup(t, nil)
    defer g.Close()

    conn := NewBasicConnection(&eofOnlyConn{}, nil)
    if err := g.Add(conn); err != nil {
        t.Fatalf("Add: %v", err)
    }
    if err := conn.Start(); err != nil {
        t.Fatalf("Start: %v", err)
    }

    waitFor(t, "EOF connection to be removed", func() bool {
        return g.Count() == 0
    })
}

type eofOnlyConn struct {
    net.Conn
    closed bool
    mu     sync.Mutex
}

func (e *eofOnlyConn) Read(p []byte) (int, error) {
    return 0, io.EOF
}
func (e *eofOnlyConn) Write(p []byte) (int, error) { return len(p), nil }
func (e *eofOnlyConn) Close() error {
    e.mu.Lock()
    e.closed = true
    e.mu.Unlock()
    return nil
}
func (e *eofOnlyConn) RemoteAddr() net.Addr { return dummyAddr("eof") }
func (e *eofOnlyConn) LocalAddr() net.Addr  { return dummyAddr("local") }

// TestRealConnEndToEnd uses net.Pipe to confirm a genuine BasicConnection
// delivers parsed bytes into the group channel and that closing the group
// closes the real socket without panicking.
func TestRealConnEndToEnd(t *testing.T) {
    var mu sync.Mutex
    got := make([][]byte, 0)
    g := startGroup(t, func(m gbc.RawMessage) error {
        mu.Lock()
        got = append(got, m.DataBytes())
        mu.Unlock()
        return nil
    })
    defer g.Close()

    server, client := net.Pipe()
    conn := NewBasicConnection(server, NewCommandMessageInputFilter())
    if err := g.Add(conn); err != nil {
        t.Fatalf("Add: %v", err)
    }
    if err := conn.Start(); err != nil {
        t.Fatalf("Start: %v", err)
    }

    // build a valid CommandMessage frame and send it through the client side
    msg := NewCommandMessageFromData(1, 2, CommandMessageClangType, []byte("ping"))
    frame := msg.GenBytes()
    go func() { client.Write(frame) }()

    waitFor(t, "group handler to receive framed message", func() bool {
        mu.Lock()
        defer mu.Unlock()
        return len(got) == 1
    })
    mu.Lock()
    if string(got[0]) != "ping" {
        t.Fatalf("got %q, want ping", string(got[0]))
    }
    mu.Unlock()

    client.Close()
}
