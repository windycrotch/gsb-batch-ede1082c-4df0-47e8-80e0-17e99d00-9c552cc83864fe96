package restreamer

import (
	"fmt"
	"log"
	"net/http"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

var serverCmd = &cobra.Command{
	Use:   "server",
	Short: "Start HTTP server",
	Run: func(cmd *cobra.Command, args []string) {
		addr := fmt.Sprintf("%s:%d", viper.GetString("server.address"), viper.GetInt("server.port"))

		http.HandleFunc("/", httpStream)

		log.Printf("Starting HTTP server on %s", addr)
		if err := http.ListenAndServe(addr, nil); err != nil {
			log.Fatalln(err)
		}
	},
}

func init() {
	serverCmd.Flags().IntP("http-port", "p", 1230, "http server listening port")
	serverCmd.Flags().StringP("http-address", "a", "127.0.0.1", "http server bind address")

	bindFlagToConfig(serverCmd, "http-port", "server.port")
	bindFlagToConfig(serverCmd, "http-address", "server.address")

	rootCmd.AddCommand(serverCmd)
}

func httpStream(writer http.ResponseWriter, request *http.Request) {
	streamID := request.URL.Path[1:]

	tracked := &trackingWriter{writer: writer}

	log.Printf("Starting to restream stream with id %s", streamID)
	if err := start(request.Context(), tracked, streamID); err != nil {
		log.Printf("Restream of stream with id %s failed: %v", streamID, err)

		if tracked.wroteBytes {
			// Media already started flowing. Abort the response so the client
			// observes a broken connection instead of a clean end of stream;
			// returning normally would finish the chunked body and look like a
			// successful (but truncated) download.
			panic(http.ErrAbortHandler)
		}

		// Nothing has been written yet, so a well-defined error response can
		// still be sent.
		http.Error(writer, err.Error(), http.StatusBadGateway)

		return
	}

	log.Printf("Restream of stream with id %s stopped", streamID)
}

// trackingWriter records whether any media bytes have been written to the
// response and flushes after each write so the stream is delivered promptly.
type trackingWriter struct {
	writer     http.ResponseWriter
	wroteBytes bool
}

func (t *trackingWriter) Write(p []byte) (int, error) {
	n, err := t.writer.Write(p)
	if n > 0 {
		t.wroteBytes = true
	}

	if flusher, ok := t.writer.(http.Flusher); ok {
		flusher.Flush()
	}

	return n, err
}
