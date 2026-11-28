// MIT License
//
// Copyright (c) 2018 dualface
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in all
// copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
// SOFTWARE.

package impl

import (
    "errors"
    "io"
    "net"
    "sync"

    clog "github.com/dualface/go-cli-colorlog"
    "github.com/dualface/go-gbc/gbc"
)

const (
    readBufferSize   = 1024 * 4 // 4KB
    readFailureLimit = 3
)

var (
    errConnectionClosed = errors.New("connection is closed")
)

type (
    // groupRemover is the subset of ConnectionGroup behavior a connection
    // needs when it takes itself out of the group after read failures.
    groupRemover interface {
        Remove(gbc.Connection) error
    }

    BasicConnection struct {
        RawConn      net.Conn
        InputFilter  gbc.InputFilter
        OutputFilter gbc.OutputFilter

        // mu guards messageChan, the filter pointer, the closed flag and the
        // owning-group back reference so read, write, close and re-binding can
        // interleave safely.
        mu          sync.RWMutex
        messageChan chan gbc.RawMessage // current group channel, nil when detached
        group       groupRemover
        closed      bool
        closeOnce   sync.Once

        // inbound is the stable, never-nil channel the input filter delivers
        // parsed messages to. It is owned solely by the read loop, which
        // closes it on exit; the forwarder ranges over it. Keeping it stable
        // means detaching from a group never hands the filter a nil channel
        // (which would block it forever) and nobody ever sends on a closed
        // group channel.
        inbound chan gbc.RawMessage

        // fwdStop is closed by Close to cancel a forwarder that is blocked
        // delivering into a group channel whose consumer has gone away.
        fwdStop chan struct{}

        // done closes once every connection goroutine (read loop and
        // forwarder) has exited, allowing the group to wait before discarding
        // its message channel.
        done     chan struct{}
        doneOnce sync.Once

        started bool
    }
)

func NewBasicConnection(rawConn net.Conn, i gbc.InputFilter) *BasicConnection {
    conn := &BasicConnection{
        RawConn:     rawConn,
        InputFilter: i,
        inbound:     make(chan gbc.RawMessage),
        fwdStop:     make(chan struct{}),
        done:        make(chan struct{}),
    }
    return conn
}

// bindGroup records which group should be notified when the read loop gives
// up. Called by the group when the connection is added.
func (c *BasicConnection) bindGroup(g groupRemover) {
    c.mu.Lock()
    c.group = g
    c.mu.Unlock()
}

func (c *BasicConnection) clearGroup() {
    c.mu.Lock()
    c.group = nil
    c.mu.Unlock()
}

// Done returns a channel closed when all of the connection's goroutines have
// stopped.
func (c *BasicConnection) Done() <-chan struct{} {
    return c.done
}

// Started reports whether Start has launched the connection's goroutines.
func (c *BasicConnection) Started() bool {
    c.mu.RLock()
    s := c.started
    c.mu.RUnlock()
    return s
}

// interface Connection

func (c *BasicConnection) Start() error {
    // Snapshot state under the lock, then perform every external call
    // (logging, filter rebinding) without holding it so an unexpected panic
    // inside such a call can never wedge the mutex and deadlock Close.
    c.mu.RLock()
    input := c.InputFilter
    raw := c.RawConn
    closed := c.closed
    already := c.started
    c.mu.RUnlock()

    if raw == nil || closed {
        return errConnectionClosed
    }
    if already {
        return nil
    }

    c.mu.Lock()
    if c.started {
        c.mu.Unlock()
        return nil
    }
    c.started = true
    c.mu.Unlock()

    if input == nil {
        clog.PrintWarn("connection '%s' not set input filter", raw.RemoteAddr().String())
    } else {
        // The filter is permanently bound to the connection-owned inbound
        // channel; group attach/detach only changes where the forwarder sends.
        input.SetRawMessageChannel(c.inbound)
    }

    go c.forward()
    go c.loop()
    return nil
}

// Close shuts the connection down exactly once. It is safe to call from
// multiple goroutines (group shutdown, an explicit detach and the read loop
// may all race here); subsequent calls are no-ops that return nil.
func (c *BasicConnection) Close() error {
    var err error
    c.closeOnce.Do(func() {
        c.mu.Lock()
        c.closed = true
        c.messageChan = nil
        c.group = nil
        c.InputFilter = nil
        c.OutputFilter = nil
        raw := c.RawConn
        c.mu.Unlock()

        // Unblock a forwarder stuck delivering to a dead group consumer, and
        // unblock the read loop parked in a blocking Read.
        close(c.fwdStop)
        if raw != nil {
            err = raw.Close()
        }
    })
    return err
}

// Write sends bytes through the output filter (if any) and onto the raw
// connection. It fails fast once the connection is closed instead of touching
// a socket that may already be gone.
func (c *BasicConnection) Write(b []byte) (writeLen int, err error) {
    c.mu.RLock()
    if c.closed {
        c.mu.RUnlock()
        return 0, errConnectionClosed
    }
    out := c.OutputFilter
    raw := c.RawConn
    c.mu.RUnlock()

    if raw == nil {
        return 0, errConnectionClosed
    }

    output := b
    if out != nil {
        output, err = out.WriteBytes(b)
        if err != nil {
            return 0, err
        }
    }
    return raw.Write(output)
}

// SetRawMessageChannel points the connection at the group channel its parsed
// messages should be forwarded to. Passing nil detaches the connection: it
// keeps reading but no longer delivers to any group. The input filter itself
// is never re-pointed, so a concurrent parse can never touch a nil channel.
func (c *BasicConnection) SetRawMessageChannel(mc chan gbc.RawMessage) {
    c.mu.Lock()
    c.messageChan = mc
    c.mu.Unlock()
}

// private

// forward moves parsed messages from the stable inbound channel to the
// current group channel. It delivers nothing while detached (nil target) or
// closed, and every group send is cancellable via fwdStop so a vanished group
// consumer can never wedge it. It keeps draining inbound until the read loop
// (the sole sender) closes it, which guarantees the read loop never blocks on
// a send with no receiver; only then does it close done and exit.
func (c *BasicConnection) forward() {
    defer c.doneOnce.Do(func() { close(c.done) })

    for m := range c.inbound {
        c.mu.RLock()
        target := c.messageChan
        closed := c.closed
        c.mu.RUnlock()

        if closed || target == nil {
            continue // detached or shutting down: drain, do not deliver
        }

        select {
        case target <- m:
        case <-c.fwdStop:
            // The group consumer went away; do not deliver, but keep draining
            // inbound until the read loop closes it.
            continue
        }
    }
}

// loop is the read loop. After readFailureLimit consecutive non-EOF read
// failures it exits on its own and asks its owning group to drop it, so no
// dead connection lingers in the member set. A clean EOF or a Close likewise
// terminates the loop and triggers removal. Every exit path runs the single
// deferred epilogue so the inbound channel is always closed exactly once.
func (c *BasicConnection) loop() {
    // Common shutdown for every exit path: detach from the group, ensure the
    // socket is closed, and close inbound so the forwarder can drain and
    // exit (which in turn closes done).
    defer func() {
        c.mu.RLock()
        g := c.group
        c.mu.RUnlock()
        if g != nil {
            g.Remove(c)
        }
        c.Close()
        close(c.inbound)
    }()

    failure := 0
    // use double buffer
    halfBufSize := readBufferSize
    buf := make([]byte, halfBufSize*2)
    offset := 0

    for {
        if failure >= readFailureLimit {
            // stop reading and detach from the group on our own
            return
        }

        c.mu.RLock()
        if c.closed {
            c.mu.RUnlock()
            return
        }
        raw := c.RawConn
        c.mu.RUnlock()

        avail, err := raw.Read(buf[offset : offset+halfBufSize])
        if err != nil {
            if err == io.EOF {
                return // peer closed cleanly
            }
            if isClosedConnError(err) {
                return // local Close, do not count toward read failures
            }
            clog.PrintWarn("reading failed on %s, %s", raw.RemoteAddr(), err)
            failure++
            continue // try again until the limit is reached
        }
        // a successful read resets the consecutive-failure counter
        failure = 0

        if avail > 0 {
            c.mu.RLock()
            f := c.InputFilter
            c.mu.RUnlock()
            if f != nil {
                if _, perr := f.WriteBytes(buf[offset : offset+avail]); perr != nil {
                    clog.PrintWarn("parsing bytes failed, %s", perr)
                }
            }
            offset += avail
        }

        if offset >= halfBufSize {
            offset = 0
        }
    }
}

// isClosedConnError reports whether err is the "use of closed network
// connection" error produced when our own Close interrupts a blocked Read.
func isClosedConnError(err error) bool {
    if err == nil {
        return false
    }
    return errors.Is(err, net.ErrClosed)
}
