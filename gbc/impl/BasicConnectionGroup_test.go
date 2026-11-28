package impl

import (
    "errors"
    "sync"
    "testing"
    "time"

    "github.com/dualface/go-gbc/gbc"
)

// fakeConn is a deterministic in-memory Connection used to exercise group
// membership and broadcast semantics without real sockets. Every Write is
// recorded whole so tests can assert that a connection either receives a
// complete broadcast payload or none of it.
type fakeConn struct {
    id string

    mu       sync.Mutex
    writes   [][]byte
    closed   bool
    mc       chan gbc.RawMessage
    group    groupRemover
    closeSig chan struct{}
}

func newFakeConn(id string) *fakeConn {
    return &fakeConn{id: id, closeSig: make(chan struct{})}
}

func (f *fakeConn) Start() error { return nil }

func (f *fakeConn) Close() error {
    f.mu.Lock()
    defer f.mu.Unlock()
    if !f.closed {
        f.closed = true
        close(f.closeSig)
    }
    return nil
}

func (f *fakeConn) Write(b []byte) (int, error) {
    f.mu.Lock()
    defer f.mu.Unlock()
    if f.closed {
        return 0, errors.New("write on closed fake conn")
    }
    // copy because callers may reuse the backing array
    cp := append([]byte(nil), b...)
    f.writes = append(f.writes, cp)
    return len(cp), nil
}

func (f *fakeConn) SetRawMessageChannel(mc chan gbc.RawMessage) {
    f.mu.Lock()
    f.mc = mc
    f.mu.Unlock()
}

// groupBinder integration, mirroring BasicConnection's hook.
func (f *fakeConn) bindGroup(g groupRemover) {
    f.mu.Lock()
    f.group = g
    f.mu.Unlock()
}

func (f *fakeConn) clearGroup() {
    f.mu.Lock()
    f.group = nil
    f.mu.Unlock()
}

func (f *fakeConn) snapshot() (writes [][]byte, closed bool) {
    f.mu.Lock()
    defer f.mu.Unlock()
    out := make([][]byte, len(f.writes))
    copy(out, f.writes)
    return out, f.closed
}

func (f *fakeConn) writeCount() int {
    f.mu.Lock()
    defer f.mu.Unlock()
    return len(f.writes)
}

// rawMsg is a trivial RawMessage implementation.
type rawMsg struct{ data []byte }

func (m rawMsg) DataBytes() []byte { return m.data }

// waitFor polls cond until it returns true or the deadline elapses.
func waitFor(t *testing.T, what string, cond func() bool) {
    t.Helper()
    deadline := time.Now().Add(3 * time.Second)
    for time.Now().Before(deadline) {
        if cond() {
            return
        }
        time.Sleep(time.Millisecond * 5)
    }
    if !cond() {
        t.Fatalf("timed out waiting for: %s", what)
    }
}

func startGroup(t *testing.T, h gbc.OnRawMessageFunc) *BasicConnectionGroup {
    t.Helper()
    g := NewBasicConnectionGroup("test", h)
    if err := g.Start(); err != nil {
        t.Fatalf("Start failed: %v", err)
    }
    return g
}

// TestNormalSendReceive covers the basic happy path: messages pushed through
// the group channel reach the handler, and broadcasts reach every member.
func TestNormalSendReceive(t *testing.T) {
    var mu sync.Mutex
    got := make([][]byte, 0)
    g := startGroup(t, func(m gbc.RawMessage) error {
        mu.Lock()
        got = append(got, m.DataBytes())
        mu.Unlock()
        return nil
    })
    defer g.Close()

    a, b := newFakeConn("a"), newFakeConn("b")
    if err := g.Add(a); err != nil {
        t.Fatalf("Add a: %v", err)
    }
    if err := g.Add(b); err != nil {
        t.Fatalf("Add b: %v", err)
    }
    if g.Count() != 2 {
        t.Fatalf("Count = %d, want 2", g.Count())
    }

    ch := g.RawMessageChan()
    ch <- rawMsg{data: []byte("hello-1")}
    ch <- rawMsg{data: []byte("hello-2")}

    waitFor(t, "handler to receive 2 messages", func() bool {
        mu.Lock()
        defer mu.Unlock()
        return len(got) == 2
    })

    payload := []byte("broadcast")
    g.BroadcastWrite(payload)

    for _, c := range []*fakeConn{a, b} {
        writes, closed := c.snapshot()
        if closed {
            t.Fatalf("conn %s unexpectedly closed", c.id)
        }
        if len(writes) != 1 || string(writes[0]) != "broadcast" {
            t.Fatalf("conn %s writes = %v, want single full broadcast", c.id, writes)
        }
    }
}

// TestMemberMigration moves a connection between two groups. After the move
// the old group must stop delivering to it while the new group takes over.
func TestMemberMigration(t *testing.T) {
    g1 := startGroup(t, nil)
    g2 := startGroup(t, nil)
    defer g1.Close()
    defer g2.Close()

    c := newFakeConn("mover")
    if err := g1.Add(c); err != nil {
        t.Fatalf("Add to g1: %v", err)
    }
    if err := g1.Remove(c); err != nil {
        t.Fatalf("Remove from g1: %v", err)
    }
    if g1.Count() != 0 {
        t.Fatalf("g1 Count = %d, want 0 after remove", g1.Count())
    }

    // removed connection must not receive the old group's broadcast
    g1.BroadcastWrite([]byte("old-group"))
    if n := c.writeCount(); n != 0 {
        t.Fatalf("removed conn got %d writes from old group, want 0", n)
    }

    if err := g2.Add(c); err != nil {
        t.Fatalf("Add to g2: %v", err)
    }
    g2.BroadcastWrite([]byte("new-group"))

    writes, _ := c.snapshot()
    if len(writes) != 1 || string(writes[0]) != "new-group" {
        t.Fatalf("migrated conn writes = %v, want only new-group broadcast", writes)
    }
    if g2.Count() != 1 || g1.Count() != 0 {
        t.Fatalf("membership wrong: g1=%d g2=%d", g1.Count(), g2.Count())
    }

    // removing an already-removed connection is a safe no-op
    if err := g1.Remove(c); err != nil {
        t.Fatalf("repeated Remove should not error, got %v", err)
    }
}

// TestCloseStopsEverythingAndIsIdempotent verifies that Close closes all
// members, stops the handler, and is safe to call repeatedly without
// blocking or panicking.
func TestCloseStopsEverythingAndIsIdempotent(t *testing.T) {
    g := startGroup(t, nil)
    a, b := newFakeConn("a"), newFakeConn("b")
    if err := g.Add(a); err != nil {
        t.Fatalf("Add a: %v", err)
    }
    if err := g.Add(b); err != nil {
        t.Fatalf("Add b: %v", err)
    }

    if err := g.Close(); err != nil {
        t.Fatalf("first Close: %v", err)
    }
    if g.IsRunning() {
        t.Fatal("group still running after Close")
    }
    if g.Count() != 0 {
        t.Fatalf("Count after Close = %d, want 0", g.Count())
    }
    for _, c := range []*fakeConn{a, b} {
        if _, closed := c.snapshot(); !closed {
            t.Fatalf("conn %s not closed by group Close", c.id)
        }
    }

    // repeated Close must not block or panic
    done := make(chan error, 3)
    for i := 0; i < 3; i++ {
        go func() { done <- g.Close() }()
    }
    for i := 0; i < 3; i++ {
        if err := <-done; err != errGroupNotRunning {
            t.Fatalf("repeat Close err = %v, want errGroupNotRunning", err)
        }
    }

    // Close on a never-started group is also safe
    fresh := NewBasicConnectionGroup("never-started", nil)
    if err := fresh.Close(); err != errGroupNotRunning {
        t.Fatalf("Close on idle group err = %v, want errGroupNotRunning", err)
    }

    // broadcasts and adds after Close are rejected / inert
    g.BroadcastWrite([]byte("after-close"))
    if err := g.Add(newFakeConn("late")); err != errGroupNotRunning {
        t.Fatalf("Add after Close err = %v, want errGroupNotRunning", err)
    }
    if n := a.writeCount(); n != 0 {
        t.Fatalf("closed conn received %d post-close broadcasts", n)
    }
}

// TestRestartReusesGroupButNotOldConnections ensures the group can Start
// again after Close, accepts new members, and never resurrects the previous
// generation's connections or delivers through the old channel.
func TestRestartReusesGroupButNotOldConnections(t *testing.T) {
    g := startGroup(t, nil)

    old := newFakeConn("old")
    if err := g.Add(old); err != nil {
        t.Fatalf("Add old: %v", err)
    }
    oldChan := g.RawMessageChan()

    if err := g.Close(); err != nil {
        t.Fatalf("Close: %v", err)
    }
    if _, closed := old.snapshot(); !closed {
        t.Fatal("old conn not closed on shutdown")
    }

    // restart the same group instance
    if err := g.Start(); err != nil {
        t.Fatalf("restart Start: %v", err)
    }
    defer g.Close()
    if !g.IsRunning() {
        t.Fatal("group not running after restart")
    }
    if g.Count() != 0 {
        t.Fatalf("restarted group should have no members, got %d", g.Count())
    }

    newChan := g.RawMessageChan()
    if newChan == oldChan {
        t.Fatal("restarted group reused the old message channel")
    }

    fresh := newFakeConn("fresh")
    if err := g.Add(fresh); err != nil {
        t.Fatalf("Add fresh after restart: %v", err)
    }
    g.BroadcastWrite([]byte("reborn"))

    writes, _ := fresh.snapshot()
    if len(writes) != 1 || string(writes[0]) != "reborn" {
        t.Fatalf("fresh conn writes = %v, want reborn broadcast", writes)
    }
    if n := old.writeCount(); n != 0 {
        t.Fatalf("old conn resurrected with %d writes", n)
    }

    // The previous generation's channel must be closed, so a stale producer
    // fails fast instead of feeding the restarted group's message loop.
    select {
    case _, ok := <-oldChan:
        if ok {
            t.Fatal("old channel unexpectedly still open with a value")
        }
        // ok == false: channel closed, as required
    default:
        t.Fatal("old channel should be closed after shutdown/restart")
    }
}

// TestHandlerErrorDoesNotStopConsuming verifies a failing handler is logged
// and swallowed while the group keeps processing subsequent messages.
func TestHandlerErrorDoesNotStopConsuming(t *testing.T) {
    var mu sync.Mutex
    seen := 0
    boom := errors.New("boom")
    g := startGroup(t, func(m gbc.RawMessage) error {
        mu.Lock()
        seen++
        n := seen
        mu.Unlock()
        if n == 1 {
            return boom // first message fails
        }
        return nil
    })
    defer g.Close()

    ch := g.RawMessageChan()
    ch <- rawMsg{data: []byte("m1")}
    ch <- rawMsg{data: []byte("m2")}
    ch <- rawMsg{data: []byte("m3")}

    waitFor(t, "all 3 messages processed despite handler error", func() bool {
        mu.Lock()
        defer mu.Unlock()
        return seen == 3
    })
}

// TestCloseDuringInFlightHandler allows the in-progress handler call to
// finish while ensuring no further messages are dispatched after shutdown.
func TestCloseDuringInFlightHandler(t *testing.T) {
    entered := make(chan struct{})
    release := make(chan struct{})
    var mu sync.Mutex
    completed := 0

    g := startGroup(t, func(m gbc.RawMessage) error {
        close(entered) // signal first handler entered
        <-release      // block until test releases it
        mu.Lock()
        completed++
        mu.Unlock()
        return nil
    })

    g.RawMessageChan() <- rawMsg{data: []byte("in-flight")}
    <-entered

    // shutdown while the handler is still running; must not deadlock because
    // the in-flight call is allowed to finish.
    closed := make(chan struct{})
    go func() {
        g.Close()
        close(closed)
    }()

    select {
    case <-closed:
        t.Fatal("Close returned while in-flight handler still blocked")
    case <-time.After(50 * time.Millisecond):
        // expected: Close waits for the loop/handler
    }

    release <- struct{}{}
    waitFor(t, "Close to return after handler completes", func() bool {
        select {
        case <-closed:
            return true
        default:
            return false
        }
    })

    mu.Lock()
    if completed != 1 {
        t.Fatalf("completed = %d, want exactly the in-flight message", completed)
    }
    mu.Unlock()
}
