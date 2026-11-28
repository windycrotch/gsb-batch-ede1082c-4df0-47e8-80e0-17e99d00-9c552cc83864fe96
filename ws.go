// BerryMSE: Low-latency live video via Media Source Extensions (MSE)
// Copyright (C) 2020 Chris Hiszpanski
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as
// published by the Free Software Foundation, either version 3 of the
// License, or (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package main

import (
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	// Time allowed to write a message to the peer.
	writeWait = 10 * time.Second

	// Time allowed to read the next pong from the peer.
	pongWait = 60 * time.Second

	// Send pings to the peer with this period. Must be less than pongWait.
	pingPeriod = (pongWait * 9) / 10
)

// upgrader turns HTTP connections into websocket connections.
var upgrader = websocket.Upgrader{
	// Tune read buffers for short acknowledgement messages.
	ReadBufferSize: 256,

	// Tune write buffers to comfortably fit most all B and P frames.
	WriteBufferSize: 8192,

	// Allow any origin for demo purposes.
	CheckOrigin: func(r *http.Request) bool {
		return true
	},
}

// wsClient binds one websocket connection to one hub viewer session.
type wsClient struct {
	hub  *hub
	conn *websocket.Conn

	// v is owned exclusively by this connection; a reconnect always
	// creates a new wsClient and therefore a fresh session. The hub
	// goroutine alone closes v's channels.
	v *viewer

	// requestRemove ensures the hub is asked to unregister this session
	// at most once, no matter how many times either pump exits.
	requestRemove sync.Once

	// closeConn ensures the underlying socket is closed at most once.
	closeConn sync.Once
}

// serveWs handles a websocket client connection.
func serveWs(h *hub, w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Println(err)
		return
	}

	c := &wsClient{
		hub:  h,
		conn: conn,
		v:    h.newViewer(),
	}

	// Register before starting the pumps so any disconnect observed by
	// the read pump can only be unregistered after registration.
	if !h.add(c.v) {
		// Hub already shut down; there is nothing to register with.
		c.closeSocket()
		return
	}

	go c.writePump()
	c.readPump()
}

// teardown is safe to invoke from either pump, repeatedly. It never
// closes viewer channels itself (that is exclusively the hub's job):
// it asks the hub to release the session and closes only this
// connection's socket. Repeated invocations are no-ops, so duplicate
// disconnects can neither double-close nor panic.
func (c *wsClient) teardown() {
	c.requestRemove.Do(func() { c.hub.remove(c.v) })
	c.closeSocket()
}

func (c *wsClient) closeSocket() {
	c.closeConn.Do(func() { c.conn.Close() })
}

// readPump consumes inbound control/acknowledgement frames. Its only
// purpose is to notice disconnects (closed tab, network loss) promptly
// and to answer the websocket liveness checks. All writes happen in
// writePump.
func (c *wsClient) readPump() {
	defer c.teardown()

	c.conn.SetReadDeadline(time.Now().Add(pongWait))
	c.conn.SetPongHandler(func(string) error {
		return c.conn.SetReadDeadline(time.Now().Add(pongWait))
	})

	for {
		if _, _, err := c.conn.ReadMessage(); err != nil {
			return
		}
	}
}

// writePump serializes every websocket write (fragments, pings and the
// close frame) so the connection is never written concurrently.
func (c *wsClient) writePump() {
	ticker := time.NewTicker(pingPeriod)
	defer func() {
		ticker.Stop()
		c.teardown()
	}()

	for {
		select {
		case frag, ok := <-c.v.out:
			c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if !ok {
				// The hub released this session. Say goodbye and stop.
				c.conn.WriteMessage(websocket.CloseMessage,
					websocket.FormatCloseMessage(
						websocket.CloseNormalClosure, ""))
				return
			}

			nw, err := c.conn.NextWriter(websocket.BinaryMessage)
			if err != nil {
				return
			}
			if _, err := nw.Write(frag); err != nil {
				return
			}
			if err := nw.Close(); err != nil {
				return
			}

		case <-ticker.C:
			c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(
				websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}
