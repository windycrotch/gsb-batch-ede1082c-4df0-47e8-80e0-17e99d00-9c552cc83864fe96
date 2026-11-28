package goff

import (
	"bytes"
	"errors"
	"io"
	"sync"
	"testing"

	"github.com/itchio/goff/memfile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests exercise the memory bridge that connects Go's io.ReadSeeker /
// io.WriteSeeker to FFmpeg's AVIO layer, including the goff.c trampolines.
// They are white-box (package goff) so they can drive the exact C entrypoints
// via bridge_internal.go rather than only the exported Go functions.

// ---------------------------------------------------------------------------
// End-to-end transcode helper
// ---------------------------------------------------------------------------

// transcodePrefetch mirrors transcode_test.go's TestTranscode but reads from r
// and writes to w, both supplied by the caller, and returns instead of
// asserting. It is the shared engine for the success, read-failure,
// write-failure and abandon tests.
//
// maxFrames > 0 stops after that many decoded frames without flushing the
// encoder or writing the trailer, simulating a caller that abandons the
// transcode midway.
//
// The caller owns the returned Writer and output FormatContext and is
// responsible for freeing them (Writer first).
func transcodePrefetch(t *testing.T, r io.ReadSeeker, rSize int64, w io.WriteSeeker, maxFrames int) (*Writer, *FormatContext, error) {
	t.Helper()

	inputFormatContext := FormatAllocContext()

	reader := NewReader(r, rSize)

	if err := inputFormatContext.OpenReader(reader, nil, nil); err != nil {
		// avformat_open_input frees the context on failure; do not free it
		// again, and the reader was never attached so it is safe to release.
		reader.Free()
		return nil, nil, err
	}
	// Tear down in FFmpeg's expected order: the demuxer first (which may still
	// read during its close), then the reader that backs it.
	defer reader.Free()
	defer inputFormatContext.Free()

	if inputFormatContext.NbStreams() < 1 {
		return nil, nil, errors.New("no streams")
	}
	inputVideoStream := inputFormatContext.Streams()[0]

	inputVideoDecoder := inputVideoStream.CodecParameters().CodecID().FindDecoder()
	if inputVideoDecoder == nil {
		return nil, nil, errors.New("no input decoder")
	}
	inputVideoDecoderContext := inputVideoDecoder.AllocContext3()
	defer inputVideoDecoderContext.Free()
	inputVideoStream.CodecParameters().ToContext(inputVideoDecoderContext)
	if err := inputVideoDecoderContext.Open2(inputVideoDecoder, nil); err != nil {
		return nil, nil, err
	}

	outputFormat := GuessFormat("mp4", "", "")
	outputFormatContext, err := FormatAllocOutputContext2(outputFormat, "", "")
	if err != nil {
		return nil, nil, err
	}

	newWriter := NewWriter(w)
	outputFormatContext.SetWriter(newWriter)

	outputVideoStream := outputFormatContext.NewStream(inputVideoDecoder)
	outputVideoStream.SetID(0)

	outputVideoEncoder := CodecID_H264.FindEncoder()
	if outputVideoEncoder == nil {
		return newWriter, outputFormatContext, errors.New("no h264 encoder")
	}
	outputVideoEncoderContext := outputVideoEncoder.AllocContext3()
	defer outputVideoEncoderContext.Free()
	outputVideoEncoderContext.SetCodecType(MediaType_Video)
	outputVideoEncoderContext.SetCodecID(CodecID_H264)
	outputVideoEncoderContext.SetPixelFormat(PixelFormat_YUV420P)
	outputVideoStream.SetTimeBase(TIME_BASE_Q)
	outputVideoEncoderContext.SetTimeBase(NewRational(1, 120))
	outputVideoEncoderContext.SetWidth(inputVideoDecoderContext.Width())
	outputVideoEncoderContext.SetHeight(inputVideoDecoderContext.Height())
	_ = OptSet(outputVideoEncoderContext.PrivData(), "preset", "ultrafast", SearchFlags_CHILDREN)
	if err := outputVideoEncoderContext.Open2(outputVideoEncoder, nil); err != nil {
		return newWriter, outputFormatContext, err
	}
	if err := outputVideoStream.CodecParameters().FromContext(outputVideoEncoderContext); err != nil {
		return newWriter, outputFormatContext, err
	}
	if err := outputFormatContext.WriteHeader(nil); err != nil {
		return newWriter, outputFormatContext, err
	}

	inputFrame := FrameAlloc()
	defer inputFrame.Free()

	var packet Packet
	defer packet.Unref()

	writeEncodedPackets := func(last bool) error {
		for {
			var outPacket Packet
			outPacket.Init()
			err := outputVideoEncoderContext.ReceivePacket(&outPacket)
			if err != nil {
				if IsEOF(err) {
					return nil
				}
				if !last && IsEAGAIN(err) {
					return nil
				}
				return err
			}
			outPacket.SetStreamIndex(outputVideoStream.Index())
			outPacket.RescaleTs(outputVideoEncoderContext.TimeBase(), outputVideoStream.TimeBase())
			if err := outputFormatContext.InterleavedWriteFrame(&outPacket); err != nil {
				return err
			}
		}
	}

	decoded := 0
	receiveDecodedFrames := func() (done bool, err error) {
		for {
			err := inputVideoDecoderContext.ReceiveFrame(inputFrame)
			if err != nil {
				if IsEAGAIN(err) || IsEOF(err) {
					return false, nil
				}
				return false, err
			}
			decoded++
			if maxFrames > 0 && decoded >= maxFrames {
				// Caller asked us to stop early; do not flush or write trailer.
				return true, nil
			}
			scaledPts := inputFrame.Pts().Rescale(inputVideoDecoderContext.TimeBase(), outputVideoEncoderContext.TimeBase())
			if scaledPts.IsNop() {
				scaledPts = 0
			}
			inputFrame.SetPts(scaledPts)
			if err := outputVideoEncoderContext.SendFrame(inputFrame); err != nil {
				return false, err
			}
			if err := writeEncodedPackets(false); err != nil {
				return false, err
			}
		}
	}

	for {
		packet.Init()
		err := inputFormatContext.ReadFrame(&packet)
		if err != nil {
			if IsEOF(err) {
				break
			}
			return newWriter, outputFormatContext, err
		}
		if packet.StreamIndex() != inputVideoStream.Index() {
			continue
		}
		packet.RescaleTs(inputVideoStream.TimeBase(), inputVideoDecoderContext.TimeBase())
		if err := inputVideoDecoderContext.SendPacket(&packet); err != nil {
			return newWriter, outputFormatContext, err
		}
		done, err := receiveDecodedFrames()
		if err != nil {
			return newWriter, outputFormatContext, err
		}
		if done {
			return newWriter, outputFormatContext, nil
		}
	}
	done, err := receiveDecodedFrames()
	if err != nil || done {
		return newWriter, outputFormatContext, err
	}

	if err := outputVideoEncoderContext.SendFrame(nil); err != nil {
		return newWriter, outputFormatContext, err
	}
	if err := writeEncodedPackets(true); err != nil {
		return newWriter, outputFormatContext, err
	}
	if err := outputFormatContext.WriteTrailer(); err != nil {
		return newWriter, outputFormatContext, err
	}
	return newWriter, outputFormatContext, nil
}

// transcodeSuccessfully runs a full in-memory transcode and returns the output
// bytes after committing the writer.
func transcodeSuccessfully(t *testing.T) []byte {
	t.Helper()
	src, err := loadSample()
	require.NoError(t, err)

	out := memfile.New()
	writer, muxer, err := transcodePrefetch(t, &readSeekerFromBytes{data: src}, int64(len(src)), out, 0)
	require.NoError(t, err)
	require.NotNil(t, writer)
	defer muxer.Free()
	defer writer.Free()

	require.NoError(t, writer.Error(), "a clean transcode must not record an error")
	writer.Commit()
	require.NoError(t, writer.Free())

	if _, err := out.Seek(0, io.SeekEnd); err != nil {
		require.NoError(t, err)
	}
	size, err := out.Seek(0, io.SeekCurrent)
	require.NoError(t, err)
	if _, err := out.Seek(0, io.SeekStart); err != nil {
		require.NoError(t, err)
	}
	data := make([]byte, size)
	_, err = io.ReadFull(out, data)
	require.NoError(t, err)
	return data
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// ---------------------------------------------------------------------------
// A1: a successful transcode yields a reopenable MP4 with the same frame count
// ---------------------------------------------------------------------------

func TestMemoryBridgeTranscodeSucceedsAndReopens(t *testing.T) {
	assert := assert.New(t)

	data := transcodeSuccessfully(t)
	require.NotEmpty(t, data, "output must not be empty")

	// A real MP4 starts with an ftyp box somewhere in its first bytes.
	assert.True(bytes.Contains(data[:minInt(len(data), 64)], []byte("ftyp")), "output should be an MP4")

	// The input sample decodes to 23 frames; the transcode must preserve that.
	frames, err := countVideoFrames(data)
	require.NoError(t, err)
	assert.Equal(23, frames)
}

// ---------------------------------------------------------------------------
// A2/A9: a read error is preserved, and later callbacks stop touching inner
// ---------------------------------------------------------------------------

func TestMemoryBridgeReaderErrorIsSticky(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	src, err := loadSample()
	require.NoError(err)

	failing := &countingReadSeeker{inner: &readSeekerFromBytes{data: src}}
	failing.setFailAt(1) // fail on the very first read

	reader := NewReader(failing, int64(len(src)))
	defer reader.Free()

	buf := make([]byte, 1024)
	ret := invokeReaderRead(reader.id, unsafePointerOf(buf), len(buf))
	assert.Less(ret, 0, "a failing read must surface as a negative AVERROR")

	require.Error(reader.Error())
	assert.Same(errInjected, reader.Error(), "Error must preserve the original error")
	assert.Equal(0, failing.readCalls())

	// Further callbacks must short-circuit without touching inner.
	for i := 0; i < 5; i++ {
		assert.Less(invokeReaderRead(reader.id, unsafePointerOf(buf), len(buf)), 0)
	}
	// Seeks are equally frozen.
	assert.Less(invokeReaderSeek(reader.id, 0, io.SeekStart), int64(0))
	assert.Equal(0, failing.readCalls(), "no callback after an error may touch the underlying ReadSeeker")
}

// TestMemoryBridgeReaderErrorNotSwallowed exercises an inner Read that returns
// data together with an error: the bridge must not report that as success.
func TestMemoryBridgeReaderErrorNotSwallowed(t *testing.T) {
	assert := assert.New(t)

	inner := &errAfterNReader{data: bytes.Repeat([]byte{0xAA}, 4096)}
	reader := NewReader(inner, 4096)
	defer reader.Free()

	buf := make([]byte, 4096)
	assert.Equal(4096, invokeReaderRead(reader.id, unsafePointerOf(buf), len(buf)))
	assert.NoError(reader.Error())

	assert.Less(invokeReaderRead(reader.id, unsafePointerOf(buf), len(buf)), 0,
		"data+error must not be reported as a successful read")
	assert.Error(reader.Error())
}

// ---------------------------------------------------------------------------
// A3: a write error is preserved and surfaces through the transcode
// ---------------------------------------------------------------------------

func TestMemoryBridgeWriterErrorIsSticky(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	sink := &failingWriteSeeker{failAt: 1}
	writer := NewWriter(sink)
	defer writer.Free()

	buf := make([]byte, 64)
	for i := range buf {
		buf[i] = byte(i)
	}

	assert.Less(invokeWriterWrite(writer.id, unsafePointerOf(buf), len(buf)), 0)
	require.Error(writer.Error())
	assert.Same(errInjected, writer.Error())

	for i := 0; i < 5; i++ {
		assert.Less(invokeWriterWrite(writer.id, unsafePointerOf(buf), len(buf)), 0)
	}
	assert.Equal(0, sink.written(), "no write after an error may reach the underlying WriteSeeker")
}

// TestMemoryBridgeWriterSeek drives the writer-seek trampoline: valid seeks
// reach the underlying seeker with the right whence, AVSEEK_SIZE is refused,
// and an unknown whence fails rather than silently seeking from the start.
func TestMemoryBridgeWriterSeek(t *testing.T) {
	assert := assert.New(t)

	sink := &failingWriteSeeker{}
	writer := NewWriter(sink)
	defer writer.Free()

	assert.Equal(int64(0), invokeWriterSeek(writer.id, 0, io.SeekStart))
	assert.Equal(int64(10), invokeWriterSeek(writer.id, 10, io.SeekStart))
	assert.Equal(int64(14), invokeWriterSeek(writer.id, 4, io.SeekCurrent))

	// AVSEEK_SIZE is not supported for an in-progress output.
	assert.Less(invokeWriterSeek(writer.id, 0, 0x10000), int64(0))
	// An unknown whence must be rejected, not treated as SEEK_SET.
	assert.Less(invokeWriterSeek(writer.id, 0, 12345), int64(0))
}

// TestMemoryBridgeWriteFailureFailsTranscode performs a full transcode into a
// sink that fails partway through and asserts the failure is observable.
func TestMemoryBridgeWriteFailureFailsTranscode(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	src, err := loadSample()
	require.NoError(err)

	sink := &failingWriteSeeker{failAt: 3}
	writer, muxer, err := transcodePrefetch(t, &readSeekerFromBytes{data: src}, int64(len(src)), sink, 0)
	require.NotNil(writer)
	defer writer.Free()
	if muxer != nil {
		defer muxer.Free()
	}

	if err == nil {
		err = writer.Error()
	}
	require.Error(err, "a failing sink must not yield a silent success")
	assert.Same(errInjected, writer.Error())

	// Whatever was written is a prefix, not a valid MP4; reopening must fail
	// or yield a different frame count than a complete transcode.
	partial := sink.bytes()
	if len(partial) > 0 {
		frames, decodeErr := countVideoFrames(partial)
		if decodeErr == nil {
			assert.NotEqual(23, frames, "a partial write must not decode as a complete transcode")
		}
	}
}

// ---------------------------------------------------------------------------
// A4: abandoning a transcode marks the output incomplete
// ---------------------------------------------------------------------------

func TestMemoryBridgeAbortMarksOutputIncomplete(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	src, err := loadSample()
	require.NoError(err)

	out := memfile.New()
	writer, muxer, _ := transcodePrefetch(t, &readSeekerFromBytes{data: src}, int64(len(src)), out, 8)
	require.NotNil(writer)
	defer writer.Free()
	if muxer != nil {
		defer muxer.Free()
	}

	writer.Abort()
	require.Error(writer.Error())
	assert.True(errors.Is(writer.Error(), ErrIncompleteOutput))
	assert.False(writer.Committed())

	// Abort is idempotent; Commit after Abort is a no-op.
	writer.Abort()
	writer.Commit()
	assert.True(errors.Is(writer.Error(), ErrIncompleteOutput))
	assert.False(writer.Committed())
}

// TestMemoryBridgeAbandonMidwayIsIncomplete covers the implicit abandon path:
// a caller stops after a few frames and never writes the trailer. Free must
// still report the output as incomplete, and the partial buffer must not
// reopen as a complete transcode.
func TestMemoryBridgeAbandonMidwayIsIncomplete(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	src, err := loadSample()
	require.NoError(err)

	out := memfile.New()
	writer, muxer, err := transcodePrefetch(t, &readSeekerFromBytes{data: src}, int64(len(src)), out, 8)
	require.NoError(err)
	require.NotNil(writer)
	if muxer != nil {
		defer muxer.Free()
	}

	// No Commit, no WriteTrailer: the muxer was abandoned midway.
	assert.False(writer.Committed())
	assert.Greater(writer.BytesWritten(), int64(0), "some bytes should already be buffered")

	freeErr := writer.Free()
	require.Error(freeErr, "Free must flag an abandoned output")
	assert.True(errors.Is(freeErr, ErrIncompleteOutput))

	// The half-written buffer must not decode as a full 23-frame transcode.
	size, err := out.Seek(0, io.SeekEnd)
	require.NoError(err)
	if size > 0 {
		data := make([]byte, size)
		require.NoError(err)
		if _, err := out.Seek(0, io.SeekStart); err == nil {
			if _, err := io.ReadFull(out, data); err == nil {
				frames, decodeErr := countVideoFrames(data)
				if decodeErr == nil {
					assert.NotEqual(23, frames, "an abandoned buffer must not look like a complete transcode")
				}
			}
		}
	}
}

func TestMemoryBridgeCommitMarksOutputComplete(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	src, err := loadSample()
	require.NoError(err)

	out := memfile.New()
	writer, muxer, err := transcodePrefetch(t, &readSeekerFromBytes{data: src}, int64(len(src)), out, 0)
	require.NoError(err)
	require.NotNil(writer)
	defer writer.Free()
	if muxer != nil {
		defer muxer.Free()
	}

	writer.Commit()
	assert.NoError(writer.Error())
	assert.True(writer.Committed())
	assert.Greater(writer.BytesWritten(), int64(0))

	// Abort after Commit must not downgrade a finished output.
	writer.Abort()
	assert.NoError(writer.Error())
	assert.True(writer.Committed())
}

// ---------------------------------------------------------------------------
// A5/A6/A7: release, late callbacks and concurrency
// ---------------------------------------------------------------------------

func TestMemoryBridgeFreeIsIdempotent(t *testing.T) {
	assert := assert.New(t)

	reader := NewReader(&readSeekerFromBytes{data: []byte("hello")}, 5)
	reader.Free()
	reader.Free() // must not panic or double-free

	writer := NewWriter(&failingWriteSeeker{})
	writer.Free()
	writer.Free()
	assert.NoError(writer.Error())
}

func TestMemoryBridgeLateCallbacksAfterFreeAreSafe(t *testing.T) {
	assert := assert.New(t)

	buf := make([]byte, 16)

	reader := NewReader(&readSeekerFromBytes{data: []byte("hello world")}, 11)
	id := reader.id
	reader.Free()

	for i := 0; i < 10; i++ {
		assert.Less(invokeReaderRead(id, unsafePointerOf(buf), len(buf)), 0)
	}
	assert.Less(invokeReaderSeek(id, 0, io.SeekStart), int64(0))

	writer := NewWriter(&failingWriteSeeker{})
	wid := writer.id
	writer.Free()
	for i := 0; i < 10; i++ {
		assert.Less(invokeWriterWrite(wid, unsafePointerOf(buf), len(buf)), 0)
	}
}

func TestMemoryBridgeManyReadersAndWritersConcurrently(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	src, err := loadSample()
	require.NoError(err)

	const workers = 16
	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sink := &memfileWriter{}
			writer, muxer, err := transcodePrefetch(t, &readSeekerFromBytes{data: src}, int64(len(src)), sink, 0)
			if muxer != nil {
				defer muxer.Free()
			}
			if writer != nil {
				defer writer.Free()
			}
			if err != nil {
				errCh <- err
				return
			}
			writer.Commit()
			if err := writer.Error(); err != nil {
				errCh <- err
				return
			}
			if sink.written() == 0 {
				errCh <- errors.New("empty output")
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		assert.NoError(err)
	}
}

// TestMemoryBridgeFreeRaceWithCallbacks hammers Free and callbacks on many
// readers concurrently to shake out registry/free races.
func TestMemoryBridgeFreeRaceWithCallbacks(t *testing.T) {
	src, err := loadSample()
	require.NoError(t, err)

	const iterations = 200
	var wg sync.WaitGroup
	for i := 0; i < iterations; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			start := int64(i) % int64(len(src)-16)
			libSrc := src[start:]
			reader := NewReader(&readSeekerFromBytes{data: libSrc}, int64(len(libSrc)))
			id := reader.id

			buf := make([]byte, 256)
			var inner sync.WaitGroup
			inner.Add(2)
			go func() {
				defer inner.Done()
				invokeReaderRead(id, unsafePointerOf(buf), len(buf))
			}()
			go func() {
				defer inner.Done()
				reader.Free()
			}()
			inner.Wait()
			// A late callback after Free completes.
			invokeReaderRead(id, unsafePointerOf(buf), len(buf))
		}(i)
	}
	wg.Wait()
}

// TestMemoryBridgeReleaseIsolation verifies that releasing one Reader does not
// disturb another that is still in use.
func TestMemoryBridgeReleaseIsolation(t *testing.T) {
	assert := assert.New(t)
	src, err := loadSample()
	require.NoError(t, err)

	keep := NewReader(&readSeekerFromBytes{data: src}, int64(len(src)))
	defer keep.Free()
	keepBuf := make([]byte, 512)
	assert.Greater(invokeReaderRead(keep.id, unsafePointerOf(keepBuf), len(keepBuf)), 0)

	drop := NewReader(&readSeekerFromBytes{data: src}, int64(len(src)))
	dropID := drop.id
	drop.Free()

	// Late callbacks on the dropped reader must fail...
	assert.Less(invokeReaderRead(dropID, unsafePointerOf(keepBuf), len(keepBuf)), 0)

	// ...but the reader still in use must keep working.
	for i := 0; i < 5; i++ {
		assert.Greater(invokeReaderRead(keep.id, unsafePointerOf(keepBuf), len(keepBuf)), 0)
	}
}
