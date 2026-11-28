package server

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
)

func TestHandleSpeak_AfterShutdownIsRejected(t *testing.T) {
	srv, err := New()
	if err != nil {
		t.Fatalf("failed to create server: %v", err)
	}
	srv.Shutdown()

	request := mcp.CallToolRequest{}
	request.Params.Arguments = map[string]interface{}{
		"text": "This should not be queued",
	}

	done := make(chan *mcp.CallToolResult, 1)
	go func() {
		result, callErr := srv.handleSpeak(context.Background(), request)
		if callErr != nil {
			t.Errorf("unexpected error: %v", callErr)
		}
		done <- result
	}()

	select {
	case result := <-done:
		if result == nil || !result.IsError {
			t.Fatal("expected an error result when speaking after shutdown")
		}
		content := result.Content[0].(mcp.TextContent)
		if !strings.Contains(content.Text, "stopped") {
			t.Errorf("expected rejection to mention the stopped pool, got: %s", content.Text)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("handleSpeak hung after shutdown instead of returning a rejection")
	}
}

func TestShutdown_IsIdempotent(t *testing.T) {
	srv, err := New()
	if err != nil {
		t.Fatalf("failed to create server: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			srv.Shutdown()
		}()
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("concurrent Shutdown calls hung")
	}

	// Shutting down again must remain safe and side-effect free.
	srv.Shutdown()
	srv.Shutdown()
}

func TestHandleClear_ReportsCancelledJobs(t *testing.T) {
	srv, err := New()
	if err != nil {
		t.Fatalf("failed to create server: %v", err)
	}
	defer srv.Shutdown()

	srv.workerPool.Pause()
	defer srv.workerPool.Resume()

	for i := 0; i < 3; i++ {
		request := mcp.CallToolRequest{}
		request.Params.Arguments = map[string]interface{}{"text": "queued while paused"}
		if result, callErr := srv.handleSpeak(context.Background(), request); callErr != nil || result.IsError {
			t.Fatalf("speak failed: %v %+v", callErr, result)
		}
	}

	result, err := srv.handleClear(context.Background(), mcp.CallToolRequest{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	content := result.Content[0].(mcp.TextContent)
	if !strings.Contains(content.Text, "Cleared 3") {
		t.Errorf("expected clear to report 3 cancelled jobs, got: %s", content.Text)
	}

	status := srv.workerPool.GetStatus()
	if status.QueuePending != 0 {
		t.Errorf("expected 0 pending after clear, got %d", status.QueuePending)
	}
	if status.TotalCancelled != 3 {
		t.Errorf("expected 3 cancelled, got %d", status.TotalCancelled)
	}
}
