package impl

import (
	"net"
	"runtime"
	"testing"
)

func TestNoGoroutineLeak(t *testing.T) {
	base := runtime.NumGoroutine()
	for i := 0; i < 20; i++ {
		g := NewBasicConnectionGroup("leak", nil)
		g.Start()
		server, client := net.Pipe()
		conn := NewBasicConnection(server, NewCommandMessageInputFilter())
		g.Add(conn)
		conn.Start()
		client.Write(NewCommandMessageFromData(1, 1, CommandMessageClangType, []byte("z")).GenBytes())
		client.Close()
		g.Close()
	}
	runtime.GC()
	deadline := make(chan struct{})
	go func() { runtime.Gosched(); close(deadline) }()
	<-deadline
	// allow goroutines scheduled for teardown to finish
	for n := 0; n < 50; n++ {
		runtime.Gosched()
	}
	got := runtime.NumGoroutine()
	if got > base+3 {
		t.Fatalf("goroutine leak: base=%d now=%d", base, got)
	}
}
