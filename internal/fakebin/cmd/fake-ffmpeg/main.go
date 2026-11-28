// Command fake-ffmpeg is a deterministic stand-in for the ffmpeg binary used by
// the process lifecycle tests. See package fake for the supported modes.
package main

import (
	"os"

	"github.com/AlyxPink/yt-dlp-restream/internal/fakebin"
)

func main() {
	os.Exit(fakebin.Run(fakebin.DetectRole()))
}
