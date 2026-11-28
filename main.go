package main

import (
	"context"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// shutdownTimeout bounds how long graceful shutdown waits for in-flight
// requests (and their child processes) to wind down. It must be finite so the
// service can never hang forever on a stuck stream.
const shutdownTimeout = 10 * time.Second

func main() {
	port := flag.String("port", getEnv("PORT", "8080"), "Server port")
	ytdlpPath := flag.String("ytdlp", getEnv("YTDLP_PATH", "yt-dlp"), "Path to yt-dlp binary")
	ffmpegPath := flag.String("ffmpeg", getEnv("FFMPEG_PATH", ""), "Path to ffmpeg binary (default: ffmpeg from PATH)")
	flag.Parse()

	ytdlp := &YtDlp{Path: *ytdlpPath, FFmpeg: *ffmpegPath}

	mux := http.NewServeMux()
	mux.HandleFunc("/stream", NewStreamHandler(ytdlp))
	mux.HandleFunc("/health", HealthHandler)

	server := &http.Server{
		Addr:         ":" + *port,
		Handler:      mux,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 0, // No timeout for streaming responses
	}

	if err := run(server, shutdownTimeout); err != nil {
		log.Fatalf("Server error: %v", err)
	}
}

// run starts the server and blocks until SIGINT/SIGTERM. On signal it cancels
// the root context (which cancels every in-flight request and, through it, the
// yt-dlp/ffmpeg processes they own) and then performs a bounded graceful
// shutdown. The function always returns within roughly shutdownTimeout plus
// the time needed to reap already-killed processes.
func run(server *http.Server, shutdownTimeout time.Duration) error {
	// Root context: cancelled on signal. Every request derives from it via
	// BaseContext, so cancelling here unblocks all active streams.
	rootCtx, stopRoot := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopRoot()

	server.BaseContext = func(net.Listener) context.Context { return rootCtx }

	serveErr := make(chan error, 1)
	go func() {
		log.Printf("Starting server on %s", server.Addr)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			serveErr <- err
			return
		}
		serveErr <- nil
	}()

	select {
	case err := <-serveErr:
		// Server stopped on its own (e.g. port bind failure).
		stopRoot()
		return err
	case <-rootCtx.Done():
		// Shutdown signal received.
	}

	log.Println("Shutting down...")

	// Cancel in-flight request contexts first so their handlers stop reading
	// and the bound child processes get killed and reaped.
	stopRoot()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()

	// Wait at most shutdownTimeout for active handlers to finish cleaning up.
	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Printf("Graceful shutdown timed out or failed: %v; forcing close", err)
		if closeErr := server.Close(); closeErr != nil {
			log.Printf("Force close error: %v", closeErr)
		}
	}

	log.Println("Server stopped")
	return nil
}

func getEnv(key, fallback string) string {
	if value, ok := os.LookupEnv(key); ok {
		return value
	}
	return fallback
}

func HealthHandler(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}
