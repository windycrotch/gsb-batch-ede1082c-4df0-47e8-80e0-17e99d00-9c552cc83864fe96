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
    "net"
    "strings"
    "sync"

    clog "github.com/dualface/go-cli-colorlog"
    "github.com/dualface/go-gbc/gbc"
)

type (
    BasicConnectionManager struct {
        DefaultGroup *BasicConnectionGroup

        onConnectFunc gbc.OnConnectFunc

        mu     sync.Mutex
        groups map[gbc.ConnectionGroup]bool

        stopOnce sync.Once
        stop     chan struct{}
    }
)

func NewBasicConnectionManager() *BasicConnectionManager {
    cm := &BasicConnectionManager{
        DefaultGroup: NewBasicConnectionGroup("incoming", nil),
        groups:       make(map[gbc.ConnectionGroup]bool),
        stop:         make(chan struct{}),
    }
    return cm
}

// interface ConnectionManager

func (cm *BasicConnectionManager) OnConnect(f gbc.OnConnectFunc) {
    cm.onConnectFunc = f
}

func (cm *BasicConnectionManager) Start(l net.Listener) (err error) {
    clog.PrintInfo("listening at: %s", l.Addr().String())

    cm.mu.Lock()
    cm.groups = make(map[gbc.ConnectionGroup]bool)
    cm.stop = make(chan struct{})
    cm.stopOnce = sync.Once{}
    stop := cm.stop
    cm.mu.Unlock()

    // handle connect
    if err = cm.DefaultGroup.Start(); err != nil {
        return err
    }
    go cm.startAcceptConnect(l)

    // block until Stop is called
    <-stop

    // stop accepting new connections
    l.Close()

    // close all groups and clear; group Close is idempotent
    cm.mu.Lock()
    groups := cm.groups
    cm.groups = make(map[gbc.ConnectionGroup]bool)
    cm.mu.Unlock()

    for group := range groups {
        group.Close()
    }
    // the default group owns every accepted connection
    cm.DefaultGroup.Close()

    clog.PrintInfo("closed")
    return nil
}

// Stop is idempotent: repeated or concurrent calls never panic or block.
func (cm *BasicConnectionManager) Stop() {
    cm.stopOnce.Do(func() {
        close(cm.stop)
    })
}

// AddGroup registers an additional group whose lifecycle is tied to the
// manager. Safe to call concurrently with shutdown.
func (cm *BasicConnectionManager) AddGroup(group gbc.ConnectionGroup) {
    cm.mu.Lock()
    cm.groups[group] = true
    cm.mu.Unlock()
}

// RemoveGroup detaches a previously registered group without closing it.
func (cm *BasicConnectionManager) RemoveGroup(group gbc.ConnectionGroup) {
    cm.mu.Lock()
    delete(cm.groups, group)
    cm.mu.Unlock()
}

// private

func (cm *BasicConnectionManager) startAcceptConnect(l net.Listener) {
    for {
        rawConn, err := l.Accept()
        if err != nil {
            if strings.Contains(err.Error(), "use of closed network connection") ||
                strings.Contains(err.Error(), "operation was aborted") {
                return
            }
            clog.PrintWarn(err.Error())
            continue
        }

        var conn gbc.Connection
        if cm.onConnectFunc == nil {
            conn = NewBasicConnection(rawConn, NewCommandMessageInputFilter())
        } else {
            conn = cm.onConnectFunc(rawConn)
        }
        if err := cm.DefaultGroup.Add(conn); err != nil {
            // group already closed during shutdown: reject the connection
            rawConn.Close()
            return
        }
        conn.Start()
    }
}
