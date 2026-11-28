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
    "fmt"
    "sync"

    clog "github.com/dualface/go-cli-colorlog"
    "github.com/dualface/go-gbc/gbc"
)

const (
    connectionPoolSize = 10000
)

var (
    errGroupNotRunning = errors.New("connection group is not running")
)

type (
    connectionsMap = map[gbc.Connection]bool

    // groupBinder is implemented by connections that keep a back reference to
    // their owning group so they can self-remove after repeated read failures.
    groupBinder interface {
        bindGroup(groupRemover)
        clearGroup()
    }

    // connectionLifecycle lets the group wait for a started connection's
    // internal goroutines to finish before discarding the shared message
    // channel, so no forwarder can ever send on a closed channel.
    connectionLifecycle interface {
        Started() bool
        Done() <-chan struct{}
    }

    // BasicConnectionGroup groups the connections that belong to the same
    // room or instance. Incoming raw messages are handed to a handler
    // function, and bytes can be broadcast to every member.
    //
    // All methods are safe for concurrent use. The same RWMutex guards both
    // the member set and the lifecycle state (running/closed) so that member
    // changes, broadcasts and shutdown interleave without delivering to a
    // connection that has already left or been closed.
    BasicConnectionGroup struct {
        Name string

        onRawMessageFunc gbc.OnRawMessageFunc

        mutex       sync.RWMutex
        connections connectionsMap
        running     bool
        closed      bool

        // messageChan is replaced with a fresh channel on every Start so a
        // restarted group never receives messages from a previous generation.
        messageChan chan gbc.RawMessage

        // stop signals the message loop to drain and exit. It is closed once
        // per generation, which makes Close idempotent and non-blocking.
        stop     chan struct{}
        loopDone chan struct{}

        // stopOnce guarantees the stop channel is closed a single time even
        // when Close is invoked concurrently/repeatedly.
        stopOnce sync.Once
    }

    ConnectionGroupsMap = map[*BasicConnectionGroup]bool
)

func NewBasicConnectionGroup(name string, messageFunc gbc.OnRawMessageFunc) *BasicConnectionGroup {
    g := &BasicConnectionGroup{
        Name:             name,
        onRawMessageFunc: messageFunc,
        connections:      make(connectionsMap, connectionPoolSize),
    }
    return g
}

// interface ConnectionGroup

func (g *BasicConnectionGroup) OnRawMessage(f gbc.OnRawMessageFunc) {
    g.mutex.Lock()
    g.onRawMessageFunc = f
    g.mutex.Unlock()
}

// Start launches the message loop. After a Close the group may be Started
// again; the new generation gets a fresh message channel and an empty member
// set, and connections from the previous generation can never rejoin.
func (g *BasicConnectionGroup) Start() error {
    g.mutex.Lock()
    if g.running {
        g.mutex.Unlock()
        return fmt.Errorf("connection '%s' group is already running", g.Name)
    }

    g.connections = make(connectionsMap, connectionPoolSize)
    g.messageChan = make(chan gbc.RawMessage)
    g.stop = make(chan struct{})
    g.loopDone = make(chan struct{})
    g.stopOnce = sync.Once{}
    g.closed = false
    g.running = true
    ch := g.messageChan
    stop := g.stop
    done := g.loopDone
    g.mutex.Unlock()

    go g.loop(ch, stop, done)
    return nil
}

// Close shuts the group down. Every member connection is closed, the message
// loop stops fetching new messages, and any in-flight handler call is allowed
// to finish. Close is idempotent: repeated or concurrent calls return without
// blocking or panicking, even when the group was never Started or has already
// been closed.
func (g *BasicConnectionGroup) Close() error {
    g.mutex.Lock()
    if !g.running {
        g.mutex.Unlock()
        return errGroupNotRunning
    }
    g.running = false
    g.closed = true

    // Snapshot the members and detach them under the lock. Each connection
    // is closed exactly once. Detaching stops the read loop from forwarding
    // any further messages into this (about to be discarded) channel.
    members := make([]gbc.Connection, 0, len(g.connections))
    for c := range g.connections {
        members = append(members, c)
        c.SetRawMessageChannel(nil)
        if b, ok := c.(groupBinder); ok {
            b.clearGroup()
        }
    }
    g.connections = make(connectionsMap, connectionPoolSize)

    stop := g.stop
    done := g.loopDone
    ch := g.messageChan
    g.mutex.Unlock()

    // Signal the loop exactly once; safe under repeated Close calls.
    g.stopOnce.Do(func() {
        close(stop)
    })

    // Closing the member connections unblocks any read loop that is parked in
    // a blocking Read, and guarantees no live socket remains in the group.
    for _, c := range members {
        c.Close()
    }

    // Wait for the message loop to finish so that, once Close returns, no
    // handler is consuming from the old channel.
    if done != nil {
        <-done
    }

    // Then wait for every started connection's goroutines to stop. Only after
    // this point can no forwarder hold a reference to the channel, so closing
    // it below cannot ever cause a "send on closed channel" panic.
    for _, c := range members {
        if lc, ok := c.(connectionLifecycle); ok && lc.Started() {
            <-lc.Done()
        }
    }

    // A stopped group never delivers buffered messages. Close the channel so
    // any stray (non-connection) producer fails fast instead of blocking
    // forever on a channel nobody reads.
    g.mutex.Lock()
    if g.messageChan == ch {
        close(ch)
        g.messageChan = nil
    }
    g.mutex.Unlock()

    return nil
}

// Add joins a connection to the group. It fails once the group has been
// closed so a connection can never attach to a shutting-down generation.
func (g *BasicConnectionGroup) Add(c gbc.Connection) error {
    g.mutex.Lock()
    defer g.mutex.Unlock()

    if g.closed || !g.running {
        return errGroupNotRunning
    }
    if _, ok := g.connections[c]; ok {
        return fmt.Errorf("connection '%p' already exists in group '%p'", &c, g)
    }
    g.connections[c] = true
    c.SetRawMessageChannel(g.messageChan)
    if b, ok := c.(groupBinder); ok {
        b.bindGroup(g)
    }
    return nil
}

// Remove detaches a connection from the group. After Remove returns the
// connection receives neither directed messages nor broadcasts, and its read
// loop no longer forwards into the group. Removing an unknown connection is a
// no-op that returns nil, which lets read-loop self-removal race safely with
// an explicit Remove or a group Close.
func (g *BasicConnectionGroup) Remove(c gbc.Connection) error {
    g.mutex.Lock()
    defer g.mutex.Unlock()

    if _, ok := g.connections[c]; !ok {
        return nil
    }
    c.SetRawMessageChannel(nil)
    if b, ok := c.(groupBinder); ok {
        b.clearGroup()
    }
    delete(g.connections, c)
    return nil
}

func (g *BasicConnectionGroup) RawMessageChan() chan gbc.RawMessage {
    g.mutex.RLock()
    ch := g.messageChan
    g.mutex.RUnlock()
    return ch
}

// Count returns the current number of member connections. It is primarily
// intended for tests and lifecycle assertions.
func (g *BasicConnectionGroup) Count() int {
    g.mutex.RLock()
    n := len(g.connections)
    g.mutex.RUnlock()
    return n
}

// IsRunning reports whether the group message loop is active.
func (g *BasicConnectionGroup) IsRunning() bool {
    g.mutex.RLock()
    running := g.running
    g.mutex.RUnlock()
    return running
}

// BroadcastWrite writes b to every connection that is a member for the whole
// duration of the call. The member set is snapshotted and the read lock is
// held while writing, so a connection joining or leaving concurrently is
// either fully included (complete write) or fully excluded: there is no half
// write and no write to a connection that has already closed/left.
func (g *BasicConnectionGroup) BroadcastWrite(b []byte) {
    g.mutex.RLock()
    defer g.mutex.RUnlock()

    if !g.running {
        return
    }
    for c := range g.connections {
        // Holding RLock means Close/Remove/Add cannot run mid-write, hence
        // c cannot be closed underneath us and every targeted connection
        // stays a member for the entire write.
        if _, err := c.Write(b); err != nil {
            // A failing peer must not break delivery to the other members.
            continue
        }
    }
}

// private

// loop is the single consumer of one group generation. It selects on stop
// and the message channel; once stop fires it stops pulling new messages but
// lets the handler invocation already in progress complete. Handler errors
// are recorded and do not stop consumption.
func (g *BasicConnectionGroup) loop(ch chan gbc.RawMessage, stop, done chan struct{}) {
    defer close(done)

    for {
        select {
        case <-stop:
            return
        case m, ok := <-ch:
            if !ok {
                return
            }
            g.dispatch(m)
        }
    }
}

func (g *BasicConnectionGroup) dispatch(m gbc.RawMessage) {
    g.mutex.RLock()
    handler := g.onRawMessageFunc
    g.mutex.RUnlock()

    if handler == nil {
        return
    }
    if err := handler(m); err != nil {
        // Record the failure and keep serving the remaining messages rather
        // than killing the consumer.
        clog.PrintWarn("connection group '%s' message handler failed: %s", g.Name, err.Error())
    }
}
