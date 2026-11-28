package restream

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"time"

	"github.com/shaunschembri/restreamer/pkg/restream/provider"
)

const decrypterBuffer = 32768

// getSegments is the background writer. It consumes segments from the input
// channel, downloads/decrypts each of them and writes the media payload to
// r.Writer. It exits when the input channel is closed or the context is
// cancelled, and always signals completion through done. A non-recoverable
// error is delivered on errCh and reported through onError so the poll loop
// can stop waiting on its own upstream request.
func (r *Restream) getSegments(ctx context.Context, segments <-chan provider.Segment, errCh chan<- error, done chan<- struct{}, onError func()) {
	defer close(done)

	for {
		select {
		case <-ctx.Done():
			return
		case segment, ok := <-segments:
			if !ok {
				return
			}

			if err := r.writeSegment(ctx, segment); err != nil {
				select {
				case errCh <- err:
				default:
				}

				if onError != nil {
					onError()
				}

				return
			}
		}
	}
}

func (r *Restream) writeSegment(ctx context.Context, segment provider.Segment) error {
	if err := r.selectDecrypter(ctx, segment); err != nil {
		return err
	}

	return r.copySegment(ctx, segment.URL)
}

// selectDecrypter configures the decrypter required for segment. Unsupported
// key methods produce an error so that encrypted payloads are never written
// out unmodified.
func (r *Restream) selectDecrypter(ctx context.Context, segment provider.Segment) error {
	switch segment.KeyMethod {
	case "AES-128":
		newDecrypter := &aes128{
			iv:         segment.IV,
			keyURL:     segment.KeyURL,
			bufferSize: decrypterBuffer,
			request:    r.newRequest(),
		}

		if err := newDecrypter.init(ctx); err != nil {
			return fmt.Errorf("error initiating decrypter %s: %w", newDecrypter.info(), err)
		}

		r.decrypter = newDecrypter
		r.decrypterName.Store(newDecrypter.info())

	case "NONE", "":
		r.decrypter = nil
		r.decrypterName.Store("")

	default:
		r.decrypter = nil
		r.decrypterName.Store("")
		return fmt.Errorf("key method %s is not supported", segment.KeyMethod)
	}

	return nil
}

func (r *Restream) copySegment(ctx context.Context, url string) error {
	req := r.newRequest()
	response, err := req.Do(ctx, url)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("request aborted: %w", ctxErr)
		}

		return fmt.Errorf("request failed: %w", err)
	}
	defer response.Body.Close()

	if r.Writer == nil {
		return fmt.Errorf("stopping streaming as writer is nil")
	}

	reader := bufio.NewReaderSize(response.Body, r.ReadBufferSize)
	startTime := time.Now()
	if _, err := reader.Peek(r.ReadBufferSize); err != nil {
		if !errors.Is(err, io.EOF) {
			return fmt.Errorf("error filling buffer: %w", err)
		}
	}
	if buffered := reader.Buffered(); buffered > 0 {
		elapsed := time.Since(startTime).Seconds()
		if elapsed > 0 {
			r.setCurrentBandwidth(uint32(float64(buffered*8) / elapsed))
		}
	}

	writer := NewStreamWriter(ctx, r.Writer)

	// Drain the segment in fixed chunks. The chunk size is a multiple of the
	// AES block size, and io.ReadFull is used, so every non-final chunk is a
	// full-size aligned block for the (stateful) CBC decrypter. Only the final
	// chunk may be short and carry the PKCS#7 padding.
	//
	// A clean end of segment and an interrupted transfer both surface as
	// io.ErrUnexpectedEOF from ReadFull on a short final chunk. They are told
	// apart using the advertised Content-Length when the origin provides one:
	// receiving fewer bytes than advertised is a truncation and fails the
	// session instead of being silently accepted.
	//
	// Two alternating buffers are used so the held-back chunk is not
	// overwritten by the next read before it has been written out.
	buffers := [2][]byte{make([]byte, decrypterBuffer), make([]byte, decrypterBuffer)}
	curr := 0

	var pending []byte
	var totalRead int64

	expectedLength := response.ContentLength

	for {
		buf := buffers[curr]
		curr ^= 1

		bytesRead, readErr := io.ReadFull(reader, buf)

		atEOF := errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF)
		totalRead += int64(bytesRead)

		if readErr != nil && !atEOF {
			return fmt.Errorf("error reading stream: %w", readErr)
		}

		if atEOF && expectedLength >= 0 && totalRead < expectedLength {
			return fmt.Errorf("error reading stream: segment truncated after %d of %d bytes: %w",
				totalRead, expectedLength, io.ErrUnexpectedEOF)
		}

		var output []byte

		if bytesRead > 0 {
			decrypted, err := r.decrypt(buf[:bytesRead], atEOF)
			if err != nil {
				return fmt.Errorf("cannot decrypt: %w", err)
			}

			output = decrypted
		}

		if pending != nil {
			out := pending
			// The held-back chunk is final only when the current read yielded no
			// data; its padding must be stripped now.
			if bytesRead == 0 && atEOF && r.decrypter != nil {
				out = removePKCS7Padding(out)
			}

			if err := r.writeOutput(writer, out); err != nil {
				return err
			}

			pending = nil
		}

		if output != nil {
			if atEOF {
				if err := r.writeOutput(writer, output); err != nil {
					return err
				}
			} else {
				pending = output
			}
		}

		if readErr != nil {
			return nil
		}
	}
}

func (r *Restream) writeOutput(writer io.Writer, payload []byte) error {
	bytesWritten, err := writer.Write(payload)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("stopping stream: %w", err)
		}

		return fmt.Errorf("error writing output: %w", err)
	}

	atomic.AddInt64(&r.streamedBytes, int64(bytesWritten))

	return nil
}

func (r *Restream) decrypt(payload []byte, final bool) ([]byte, error) {
	if r.decrypter != nil {
		decryptedPayload, err := r.decrypter.decrypt(payload, final)
		if err != nil {
			return nil, fmt.Errorf("[%s] %w", r.decrypter.info(), err)
		}

		return decryptedPayload, nil
	}

	return payload, nil
}

type writerCtx struct {
	ctx    context.Context
	writer io.Writer
}

func (w *writerCtx) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, fmt.Errorf("context error: %w", err)
	}

	n, err := w.writer.Write(p)
	if err != nil {
		return n, fmt.Errorf("write error: %w", err)
	}

	return n, nil
}

func NewStreamWriter(ctx context.Context, writer io.Writer) io.Writer {
	return &writerCtx{ctx: ctx, writer: writer}
}
