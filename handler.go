package main

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/url"
)

// Streamer is the subset of YtDlp used by the HTTP handler, so the handler can
// be tested with fake implementations as well as the real process pipeline.
type Streamer interface {
	Stream(ctx context.Context, url string) (*StreamResult, error)
}

// NewStreamHandler creates an HTTP handler for streaming audio.
func NewStreamHandler(ytdlp Streamer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Log incoming request details for debugging
		log.Printf("Request: %s %s", r.Method, r.URL.String())
		if rangeHeader := r.Header.Get("Range"); rangeHeader != "" {
			log.Printf("Range header: %s", rangeHeader)
		}

		// Allow HEAD requests for probing
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		rawURL := r.URL.Query().Get("url")
		if rawURL == "" {
			http.Error(w, "Missing 'url' query parameter", http.StatusBadRequest)
			return
		}

		// Basic URL validation
		parsedURL, err := url.Parse(rawURL)
		if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") {
			http.Error(w, "Invalid URL", http.StatusBadRequest)
			return
		}

		log.Printf("Streaming: %s", rawURL)

		// The result's lifecycle is bound to this request: this single Close
		// covers normal completion, client disconnect, upstream early exit and
		// server shutdown. It is idempotent.
		result, err := ytdlp.Stream(r.Context(), rawURL)
		if err != nil {
			log.Printf("Failed to start stream: %v", err)
			http.Error(w, "Failed to start stream", http.StatusInternalServerError)
			return
		}
		defer result.Close()

		// Set headers for audio streaming
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Header().Set("Accept-Ranges", "none")
		w.Header().Set("Cache-Control", "no-cache, no-store")

		// For HEAD requests, just return headers
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}

		// Stream the audio to the response. No status code or body byte has
		// been written yet, so if an upstream process fails before the first
		// byte we can still answer with an explicit failure status instead of
		// a successful-looking empty stream.
		written, copyErr := io.Copy(w, result.Stdout)

		// Wait until both upstream processes have been reaped so their exit
		// status is finalized before we decide success versus failure. This is
		// bounded internally (processes are killed on teardown) and Close is
		// still deferred as the idempotent safety net.
		result.Wait()

		if copyErr != nil {
			// The receiver went away (pause / network drop), or the read side
			// closed early: treat as an interruption and record how much made
			// it through.
			log.Printf("Stream interrupted after %d bytes: %v", written, copyErr)
			return
		}

		if written == 0 {
			if upErr := result.UpstreamErr(); upErr != nil {
				log.Printf("Upstream failed before any byte was written: %v", upErr)
				http.Error(w, "Upstream process failed", http.StatusBadGateway)
				return
			}
			// Zero-byte but both processes exited cleanly: a legitimate (if
			// empty) response.
			log.Printf("Stream completed with empty body")
			return
		}

		if upErr := result.UpstreamErr(); upErr != nil {
			// Headers/body were already committed, so the status cannot change:
			// record the interruption and the number of delivered bytes.
			log.Printf("Stream interrupted after %d bytes: %v", written, upErr)
			return
		}

		log.Printf("Stream completed: %d bytes", written)
	}
}
