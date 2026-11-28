package ws

import (
	"log"
	"net/http"

	"github.com/gorilla/websocket"
)

var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,
	CheckOrigin: func(r *http.Request) bool {
		return true
	},
}

func ServeWS(hub *Hub, w http.ResponseWriter, r *http.Request) {
	roomID := r.URL.Query().Get("roomId")
	playerID := r.URL.Query().Get("playerId")
	nickname := r.URL.Query().Get("nickname")

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("WebSocket upgrade error: %v", err)
		return
	}

	client := &Client{
		Hub:      hub,
		Conn:     conn,
		Send:     make(chan []byte, sendBuffer),
		RoomID:   roomID,
		PlayerID: playerID,
		Nickname: nickname,
	}

	// Start the pumps before registering so a client evicted immediately (e.g.
	// a reconnect superseding it) always has a write pump draining its channel,
	// and the register hand-off can never deadlock against a full buffer.
	go client.WritePump()
	go client.ReadPump()

	select {
	case hub.register <- client:
	case <-hub.done:
		conn.Close()
		return
	}
}
