package wrtc

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/pion/rtp"
)

// videoPath is the directory the default recorder writes session files into.
var videoPath = "videos/"

// defaultRecorderFactory builds the production storage adapter. It is a
// package variable rather than a hard-coded constructor so tests can inject
// adapters that fail Start or observe post-close writes.
var defaultRecorderFactory RecorderFactory = func(b *Broadcaster) Recorder {
	return newFileRecorder(b)
}

// NewRecorder builds the recorder (adapter + idempotent lifecycle wrapper)
// for one broadcaster session.
func NewRecorder(broadcaster *Broadcaster) Recorder {
	return newRecorderLifecycle(defaultRecorderFactory(broadcaster))
}

// fileRecorder is the default Recorder implementation: it appends every
// received RTP packet to per-session .rtp files under videoPath. Unlike the
// previous ffmpeg/webm pipeline it has no external process or third-party
// dependency, and every write goes through the idempotent lifecycle wrapper
// which guarantees a closed or failed-start writer is never touched.
type fileRecorder struct {
	mu sync.Mutex

	broadcaster *Broadcaster

	dir          string
	audioFile    *os.File
	videoFile    *os.File
	started      bool
	closed       bool
	startFailure error

	// diagnostics counters, useful from tests and logs.
	opusPackets int
	vp8Packets  int
}

func newFileRecorder(broadcaster *Broadcaster) *fileRecorder {
	return &fileRecorder{
		broadcaster: broadcaster,
		dir:         filepath.Join(videoPath, broadcaster.Uid.String()),
	}
}

func (r *fileRecorder) Start() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.started {
		return r.startFailure
	}
	r.started = true

	if err := os.MkdirAll(r.dir, 0o755); err != nil {
		r.startFailure = err
		return err
	}

	audioPath := filepath.Join(r.dir, "audio.rtp")
	videoPath := filepath.Join(r.dir, "video.rtp")

	audio, err := os.OpenFile(audioPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		r.startFailure = err
		return err
	}
	video, err := os.OpenFile(videoPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		_ = audio.Close()
		r.startFailure = err
		return err
	}

	r.audioFile = audio
	r.videoFile = video
	log(r.broadcaster.Uid, fmt.Sprintf("Record starting - %s", r.dir))
	return nil
}

// writePacket serializes one RTP packet and appends it to f. The caller
// holds r.mu and guarantees f is non-nil and not closed.
func writePacket(f *os.File, packet *rtp.Packet) error {
	raw, err := packet.Marshal()
	if err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		return err
	}
	return nil
}

func (r *fileRecorder) PushOpus(packet *rtp.Packet) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed || r.audioFile == nil {
		return ErrRecorderClosed
	}
	if err := writePacket(r.audioFile, packet); err != nil {
		return err
	}
	r.opusPackets++
	return nil
}

func (r *fileRecorder) PushVP8(packet *rtp.Packet) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed || r.videoFile == nil {
		return ErrRecorderClosed
	}
	if err := writePacket(r.videoFile, packet); err != nil {
		return err
	}
	r.vp8Packets++
	return nil
}

func (r *fileRecorder) Closed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed
}

func (r *fileRecorder) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed {
		return nil
	}
	r.closed = true

	var errAgg error
	if r.audioFile != nil {
		if err := r.audioFile.Close(); err != nil {
			errAgg = err
		}
		r.audioFile = nil
	}
	if r.videoFile != nil {
		if err := r.videoFile.Close(); err != nil {
			errAgg = err
		}
		r.videoFile = nil
	}
	log(r.broadcaster.Uid, fmt.Sprintf("Recording finished - %s (opus=%d, vp8=%d)",
		r.dir, r.opusPackets, r.vp8Packets))
	return errAgg
}
