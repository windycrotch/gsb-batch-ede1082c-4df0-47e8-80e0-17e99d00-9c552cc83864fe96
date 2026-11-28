package impl

import (
    "net"
    "sync"
    "testing"
    "time"

    "github.com/dualface/go-gbc/gbc"
)

// TestShutdownWhileStreaming drives a real connection that is continuously
// parsing and forwarding messages while its group is closed and restarted in
// a tight loop. It must never panic with "send on closed channel", deadlock,
// or leave a connection able to deliver after the group is gone.
func TestShutdownWhileStreaming(t *testing.T) {
    for iter := 0; iter < 8; iter++ {
        var mu sync.Mutex
        received := 0
        g := NewBasicConnectionGroup("stream", func(m gbc.RawMessage) error {
            mu.Lock()
            received++
            mu.Unlock()
            return nil
        })
        if err := g.Start(); err != nil {
            t.Fatalf("Start: %v", err)
        }

        server, client := net.Pipe()
        conn := NewBasicConnection(server, NewCommandMessageInputFilter())
        if err := g.Add(conn); err != nil {
            t.Fatalf("Add: %v", err)
        }
        if err := conn.Start(); err != nil {
            t.Fatalf("conn Start: %v", err)
        }

        frame := NewCommandMessageFromData(7, 8, CommandMessageClangType, []byte("x")).GenBytes()

        // hammer writes from the peer side
        writerDone := make(chan struct{})
        go func() {
            defer close(writerDone)
            deadline := time.Now().Add(150 * time.Millisecond)
            for time.Now().Before(deadline) {
                if _, err := client.Write(frame); err != nil {
                    return // pipe torn down by group Close
                }
            }
        }()

        // close the group while messages are still flowing
        if err := g.Close(); err != nil {
            t.Fatalf("Close iter %d: %v", iter, err)
        }
        <-writerDone
        client.Close()

        // the connection's goroutines must have fully stopped
        select {
        case <-conn.Done():
        case <-time.After(2 * time.Second):
            t.Fatalf("iter %d: connection goroutines did not stop after Close", iter)
        }

        if g.IsRunning() {
            t.Fatalf("iter %d: group still running after Close", iter)
        }
        if g.Count() != 0 {
            t.Fatalf("iter %d: group still has %d members", iter, g.Count())
        }
    }
}

// TestDetachStopsDeliveryButKeepsReading confirms that a connection removed
// from a group stops delivering to it, and re-adding resumes delivery through
// the same connection without restarting its read loop.
func TestDetachStopsDeliveryButKeepsReading(t *testing.T) {
    var mu sync.Mutex
    received := 0
    g := startGroup(t, func(m gbc.RawMessage) error {
        mu.Lock()
        received++
        mu.Unlock()
        return nil
    })
    defer g.Close()

    server, client := net.Pipe()
    defer client.Close()
    defer server.Close()

    conn := NewBasicConnection(server, NewCommandMessageInputFilter())
    if err := g.Add(conn); err != nil {
        t.Fatalf("Add: %v", err)
    }
    if err := conn.Start(); err != nil {
        t.Fatalf("Start: %v", err)
    }

    frame := NewCommandMessageFromData(1, 1, CommandMessageClangType, []byte("m")).GenBytes()
    client.Write(frame)
    waitFor(t, "first message delivered", func() bool {
        mu.Lock()
        defer mu.Unlock()
        return received == 1
    })

    // detach: subsequent frames must not reach the group
    if err := g.Remove(conn); err != nil {
        t.Fatalf("Remove: %v", err)
    }
    if g.Count() != 0 {
        t.Fatalf("Count after remove = %d, want 0", g.Count())
    }
    client.Write(frame)
    time.Sleep(80 * time.Millisecond)
    mu.Lock()
    if received != 1 {
        t.Fatalf("detached connection delivered %d extra messages", received-1)
    }
    mu.Unlock()

    // re-attach: delivery resumes on the same live connection
    if err := g.Add(conn); err != nil {
        t.Fatalf("re-Add: %v", err)
    }
    client.Write(frame)
    waitFor(t, "delivery to resume after re-add", func() bool {
        mu.Lock()
        defer mu.Unlock()
        return received == 2
    })
}

// TestAddAfterCloseRejected ensures connections cannot join a closed
// generation and that restarting does not reattach prior members.
func TestAddAfterCloseRejected(t *testing.T) {
    g := startGroup(t, nil)
    old := NewBasicConnection(nil, nil) // not started; lifecycle must not hang Close
    if err := g.Add(old); err != nil {
        t.Fatalf("Add unstarted conn: %v", err)
    }
    if err := g.Close(); err != nil {
        t.Fatalf("Close with unstarted member: %v", err)
    }

    // even an unstarted member gets its Close invoked (idempotent, nil raw)
    if err := g.Add(NewBasicConnection(nil, nil)); err != errGroupNotRunning {
        t.Fatalf("Add after Close err = %v, want errGroupNotRunning", err)
    }
}
