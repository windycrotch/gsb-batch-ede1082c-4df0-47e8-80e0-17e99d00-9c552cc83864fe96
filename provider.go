// Copyright 2020 SEQSENSE, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package kinesisvideomanager

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kinesisvideo"
	"github.com/aws/aws-sdk-go-v2/service/kinesisvideo/types"

	"github.com/at-wat/ebml-go"

	"github.com/google/uuid"
)

const TimecodeScale = 1000000

var (
	// regexAmzCredHeader matches the signature related parameters of a
	// presigned URL. These must never be exposed in errors or logs.
	regexAmzCredHeader = regexp.MustCompile(`X-Amz-(Credential|Security-Token|Signature|SignedHeaders)=[^&"\s]*`)
)

var (
	ErrInvalidTimecode = errors.New("invalid timecode")
	ErrWriteTimeout    = errors.New("write timeout")

	// ErrPutMediaRetryExhausted is reported to OnError when all the PutMedia
	// retries for a fragment have failed.
	// Use errors.Is(err, ErrPutMediaRetryExhausted) to identify it.
	ErrPutMediaRetryExhausted = errors.New("putMedia retry exhausted")
)

// sanitizeErrorText removes the presigned URL credentials from an error text.
func sanitizeErrorText(s string) string {
	return regexAmzCredHeader.ReplaceAllString(s, "X-Amz-$1=***")
}

// sanitizedError wraps an error to keep the signature parameters out of its
// text. The wrapped error is still reachable with errors.Is/As.
type sanitizedError struct {
	err error
}

func (e *sanitizedError) Error() string {
	if e.err == nil {
		return ""
	}
	return sanitizeErrorText(e.err.Error())
}

func (e *sanitizedError) Unwrap() error {
	return e.err
}

// retryExhaustedError marks an error as a PutMedia retry exhaustion while
// keeping the original error reachable with errors.Is/As.
type retryExhaustedError struct {
	err error
}

func (e *retryExhaustedError) Error() string {
	if e.err == nil {
		return ErrPutMediaRetryExhausted.Error()
	}
	return sanitizeErrorText(e.err.Error())
}

func (e *retryExhaustedError) Unwrap() error {
	return e.err
}

func (e *retryExhaustedError) Is(target error) bool {
	return target == ErrPutMediaRetryExhausted
}

// sanitizeError returns an error whose text does not contain the presigned URL
// credentials. The original error is kept reachable for errors.Is/As.
func sanitizeError(err error) error {
	if err == nil {
		return nil
	}
	switch err.(type) {
	case *FragmentEventError, *sanitizedError, *retryExhaustedError:
		// The fragment event error contains only event fields, and the others
		// are already sanitized.
		return err
	}
	if me, ok := err.(multiError); ok {
		sanitized := make(multiError, len(me))
		for i, e := range me {
			sanitized[i] = sanitizeError(e)
		}
		return sanitized
	}
	return &sanitizedError{err: err}
}

type Provider struct {
	streamID StreamID
	endpoint string
	tracks   []TrackEntry
	cli      *Client

	bufferPool sync.Pool
}

// Provider creates a KVS provider client.
// Passed context is used only to get the KVS data endpint
// and does not control the future data write session.
func (c *Client) Provider(ctx context.Context, streamID StreamID, tracks []TrackEntry) (*Provider, error) {
	ep, err := c.kv.GetDataEndpoint(
		ctx,
		&kinesisvideo.GetDataEndpointInput{
			APIName:    types.APINamePutMedia,
			StreamName: streamID.StreamName(),
			StreamARN:  streamID.StreamARN(),
		},
	)
	if err != nil {
		return nil, err
	}
	return &Provider{
		streamID: streamID,
		endpoint: *ep.DataEndpoint + "/putMedia",
		tracks:   tracks,
		cli:      c,
		bufferPool: sync.Pool{
			New: func() interface{} {
				return bytes.NewBuffer(make([]byte, 1024))
			},
		},
	}, nil
}

type BlockWriter interface {
	// Write a block to Kinesis Video Stream.
	// After Close or Shutdown the block is not submitted to the server and
	// Write returns nil. Write is safe to be called concurrently with Close and
	// Shutdown.
	Write(*BlockWithBaseTimecode) error
	// ReadResponse reads a response from Kinesis Video Stream.
	// The returned events are ordered by the actual persistence order.
	// io.EOF is returned after Shutdown or Close completed.
	ReadResponse() (*FragmentEvent, error)
	// Close immediately shuts down the client.
	Close() error
	// Shutdown gracefully shuts down the client without interrupting on-going PutMedia request.
	// After Shutdown returns, no new fragment is persisted and ReadResponse
	// returns io.EOF after the pending events.
	// If Shotdown returned an error, some of the internal resources might not released yet and
	// caller should call Shutdown or Close again.
	Shutdown(ctx context.Context) error
}

type blockWriter struct {
	fnWrite        func(*BlockWithBaseTimecode) error
	fnReadResponse func() (*FragmentEvent, error)
	fnClose        func() error
	fnShutdown     func(ctx context.Context) error
}

func (w *blockWriter) Write(bt *BlockWithBaseTimecode) error {
	return w.fnWrite(bt)
}

func (w *blockWriter) ReadResponse() (*FragmentEvent, error) {
	return w.fnReadResponse()
}

func (w *blockWriter) Close() error {
	return w.fnClose()
}

func (w *blockWriter) Shutdown(ctx context.Context) error {
	return w.fnShutdown(ctx)
}

type PutMediaOptions struct {
	segmentUID             []byte
	title                  string
	fragmentTimecodeType   FragmentTimecodeType
	producerStartTimestamp string
	connectionTimeout      time.Duration
	httpClient             aws.HTTPClient
	tags                   func() []SimpleTag
	retryCount             int
	retryIntervalBase      time.Duration
	fragmentHeadDumpLen    int
	lenBlockBuffer         int
	lenResponseBuffer      int
	logger                 LoggerIF

	onError      func(error)
	onNewConn    func()
	onSwitchConn func(uint64)
}

type PutMediaOption func(*PutMediaOptions)

// connectionQueue is an unbounded FIFO of prepared connections.
// It never blocks the producer, so Write cannot deadlock while the encoder is
// busy with a previous connection.
type connectionQueue struct {
	mu     sync.Mutex
	cond   *sync.Cond
	items  []*connection
	closed bool
}

func newConnectionQueue() *connectionQueue {
	q := &connectionQueue{}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *connectionQueue) push(c *connection) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	q.items = append(q.items, c)
	q.cond.Signal()
}

// close stops accepting new connections. Already queued connections are still
// returned by pop so that they can be discarded cleanly.
func (q *connectionQueue) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	q.cond.Broadcast()
}

// pop returns the next connection, or false when the queue is closed and empty.
func (q *connectionQueue) pop() (*connection, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.items) == 0 && !q.closed {
		q.cond.Wait()
	}
	if len(q.items) == 0 {
		return nil, false
	}
	c := q.items[0]
	q.items[0] = nil
	q.items = q.items[1:]
	return c, true
}

// connState is the lifecycle state of a connection.
type connState int

const (
	connStatePrepared connState = iota
	connStateActive
	connStateClosed
)

// connection is a single PutMedia request.
//
// A connection that is discarded before being activated must not produce any
// request, otherwise an empty fragment would be sent to the server.
type connection struct {
	*BlockChWithBaseTimecode
	baseTimecode uint64
	onceClose    sync.Once
	onceInit     sync.Once
	nBlock       uint64

	mu    sync.Mutex
	state connState

	// sendMu serializes a block submission with the Block channel close so a
	// concurrent Write never sends to a closed channel.
	sendMu sync.RWMutex

	// persisted is set when a PERSISTED event was received for this
	// connection. Once persisted, the connection must not be retried,
	// otherwise the same fragment would be stored twice.
	persisted atomic.Bool
	// timedOut is set when the connection was discarded by the connection
	// timeout. Write reports ErrWriteTimeout for the interrupted block.
	timedOut atomic.Bool
	// active is set when the connection was switched to. A connection that
	// was never active must not be sent to the server.
	active atomic.Bool

	// activated is closed when the connection is activated or closed.
	activated    chan struct{}
	activateOnce sync.Once
	// closedCh is closed when the connection is closed. It releases a blocked
	// block submission.
	closedCh chan struct{}
}

func newConnection(opts *PutMediaOptions) *connection {
	return &connection{
		BlockChWithBaseTimecode: &BlockChWithBaseTimecode{
			Timecode: make(chan uint64, 1),
			Block:    make(chan ebml.Block, opts.lenBlockBuffer),
			Tag:      make(chan *Tag, 1),
		},
		activated: make(chan struct{}),
		closedCh:  make(chan struct{}),
	}
}

func (c *connection) initialize(baseTimecode uint64, opts *PutMediaOptions) {
	c.onceInit.Do(func() {
		c.baseTimecode = baseTimecode
		c.Timecode <- c.baseTimecode
		close(c.Timecode)

		if opts.tags != nil {
			c.Tag <- &Tag{SimpleTag: opts.tags()}
		}
		close(c.Tag)
	})
}

// activate starts the connection. It must be called under the PutMedia state
// machine mutex.
func (c *connection) activate() {
	c.mu.Lock()
	c.state = connStateActive
	c.mu.Unlock()
	c.active.Store(true)
	c.activateOnce.Do(func() {
		close(c.activated)
	})
}

func (c *connection) isActive() bool {
	return c.active.Load()
}

func (c *connection) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state == connStateClosed
}

// submit sends a block to the encoder. It never panics even if the connection
// is closed concurrently: the Block channel is only closed while sendMu is
// held exclusively, and a blocked submission is released by closedCh.
func (c *connection) submit(block ebml.Block) bool {
	c.sendMu.RLock()
	defer c.sendMu.RUnlock()

	select {
	case <-c.closedCh:
		return false
	default:
	}
	select {
	case c.Block <- block:
		return true
	case <-c.closedCh:
		return false
	}
}

func (c *connection) close() {
	c.onceClose.Do(func() {
		c.mu.Lock()
		c.state = connStateClosed
		c.mu.Unlock()

		// Release a submission blocked on the block buffer before closing it.
		close(c.closedCh)
		// Unblock a consumer waiting for activation.
		c.activateOnce.Do(func() {
			close(c.activated)
		})

		// Ensure Timecode and Tag channels are closed.
		c.initialize(0, &PutMediaOptions{})

		c.sendMu.Lock()
		close(c.Block)
		c.sendMu.Unlock()
	})
}

func (c *connection) countBlock() {
	atomic.AddUint64(&c.nBlock, 1)
}

func (c *connection) numBlock() int {
	return int(atomic.LoadUint64(&c.nBlock))
}

// PutMedia opens connection to Kinesis Video Stream to put media blocks.
// This function immediately returns BlockWriter.
// BlockWriter.ReadResponse() must be called until getting io.EOF as error,
// otherwise Write() call will be blocked after the buffer is filled.
func (p *Provider) PutMedia(opts ...PutMediaOption) (BlockWriter, error) {
	var options *PutMediaOptions
	options = &PutMediaOptions{
		title:                  "kinesisvideomanager.Provider",
		fragmentTimecodeType:   FragmentTimecodeTypeRelative,
		producerStartTimestamp: "0",
		connectionTimeout:      15 * time.Second,
		onError:                func(err error) { options.logger.Error(sanitizeError(err)) },
		httpClient: &http.Client{
			Timeout: 15 * time.Second,
		},
		lenBlockBuffer:    10,
		lenResponseBuffer: 10,
		logger:            Logger(),
	}
	for _, o := range opts {
		o(options)
	}

	// muConn guards the connection state machine: conn, nextConn, lastAbsTime
	// and shuttingDown. All the transitions and closes are performed under this
	// mutex so Shutdown cannot race with a block submission.
	var muConn sync.Mutex
	var conn, nextConn *connection
	var lastAbsTime uint64
	var shuttingDown bool

	connQueue := newConnectionQueue()

	cleanConnectionsLocked := func() {
		if conn != nil {
			conn.close()
			conn = nil
		}
		if nextConn != nil {
			nextConn.close()
			nextConn = nil
		}
		// The discarded connection is dropped together with its timecode
		// base. The next Write establishes a new base instead of reusing the
		// stale one.
		lastAbsTime = 0
	}

	var timeout *time.Timer
	var timeoutGen uint64
	stopTimeoutLocked := func() {
		timeoutGen++
		if timeout != nil {
			timeout.Stop()
			timeout = nil
		}
	}
	startTimeoutLocked := func() {
		stopTimeoutLocked()
		gen := timeoutGen
		timeout = time.AfterFunc(options.connectionTimeout, func() {
			muConn.Lock()
			defer muConn.Unlock()
			if shuttingDown || gen != timeoutGen {
				return
			}
			options.logger.Debugf(`Receiving block timed out, clean connections: { StreamID: "%s" }`, p.streamID)
			if conn != nil {
				conn.timedOut.Store(true)
			}
			cleanConnectionsLocked()
		})
	}

	chResp := make(chan *FragmentEvent, options.lenResponseBuffer)
	ctx, cancel := context.WithCancel(context.Background())

	allDone := make(chan struct{})
	go func() {
		p.putSegments(ctx, connQueue, chResp, options)
		close(allDone)
	}()
	startTimeoutLocked()

	shutdown := func(ctx context.Context) error {
		muConn.Lock()
		shuttingDown = true
		stopTimeoutLocked()
		cleanConnectionsLocked()
		muConn.Unlock()
		connQueue.close()

		select {
		case <-allDone:
			cancel()
			// The context error takes precedence: it tells the caller that
			// some resources may still be in use.
			if err := ctx.Err(); err != nil {
				return err
			}
		case <-ctx.Done():
			return ctx.Err()
		}
		return nil
	}

	// prepareNextConnLocked creates a new connection and queues it to the
	// encoder. It must be called with muConn held. It never blocks.
	prepareNextConnLocked := func() bool {
		if shuttingDown {
			return false
		}
		if options.onNewConn != nil {
			options.onNewConn()
		}
		c := newConnection(options)
		connQueue.push(c)
		nextConn = c
		return true
	}

	// switchToNextConnLocked activates the prepared connection with the given
	// base timecode. It must be called with muConn held.
	switchToNextConnLocked := func(startTime uint64) bool {
		if nextConn == nil || nextConn.isClosed() {
			nextConn = nil
			if !prepareNextConnLocked() {
				return false
			}
		}
		if options.onSwitchConn != nil {
			options.onSwitchConn(startTime)
		}
		if conn != nil {
			conn.close()
		}
		conn = nextConn
		nextConn = nil
		conn.initialize(startTime, options)
		conn.activate()
		startTimeoutLocked()
		return true
	}

	writer := &blockWriter{
		fnWrite: func(bt *BlockWithBaseTimecode) error {
			absTime := uint64(bt.AbsTimecode())

			muConn.Lock()
			if shuttingDown {
				// The writer is already closed or closing. New fragments must
				// not be submitted to the server.
				muConn.Unlock()
				return nil
			}

			var forceSwitchConn bool
			if lastAbsTime != 0 {
				diff := int64(absTime - lastAbsTime)
				if diff < 0 {
					muConn.Unlock()
					return fmt.Errorf(`stream_id=%s, timecode=%d, last=%d, diff=%d: %w`,
						p.streamID, bt.AbsTimecode(), lastAbsTime, diff,
						ErrInvalidTimecode,
					)
				}
				if diff > math.MaxInt16 {
					options.logger.Debugf(`Forcing next connection: { StreamID: "%s", AbsTime: %d, LastAbsTime: %d, Diff: %d }`,
						p.streamID, bt.AbsTimecode(), lastAbsTime, diff,
					)
					forceSwitchConn = true
				}
			}

			if forceSwitchConn {
				if !switchToNextConnLocked(absTime) {
					muConn.Unlock()
					return nil
				}
			}

			if conn == nil {
				// The previous connection was discarded (e.g. by the
				// connection timeout). Establish a new base timecode from this
				// block instead of reusing the stale one.
				options.logger.Debugf(`Prepare next connection: { StreamID: "%s" }`, p.streamID)
				if !prepareNextConnLocked() {
					muConn.Unlock()
					return nil
				}
				options.logger.Debugf(`Switch to next connection: { StreamID: "%s", AbsTime: %d }`, p.streamID, absTime)
				if !switchToNextConnLocked(absTime) {
					muConn.Unlock()
					return nil
				}
			} else {
				if nextConn == nil && int16(absTime-conn.baseTimecode) > 8000 {
					options.logger.Debugf(`Prepare next connection: { StreamID: "%s" }`, p.streamID)
					if !prepareNextConnLocked() {
						muConn.Unlock()
						return nil
					}
				}
				if int16(absTime-conn.baseTimecode) > 9000 {
					options.logger.Debugf(`Switch to next connection: { StreamID: "%s", AbsTime: %d }`, p.streamID, absTime)
					if !switchToNextConnLocked(absTime) {
						muConn.Unlock()
						return nil
					}
				}
			}

			bt.Block.Timecode = int16(absTime - conn.baseTimecode)
			curConn := conn
			curGen := timeoutGen
			muConn.Unlock()

			// Submit the block without holding muConn. submit is safe against
			// a concurrent close of the connection.
			if !curConn.submit(bt.Block) {
				if curConn.timedOut.Load() {
					return fmt.Errorf(`stream_id=%s, timecode=%d: %w`,
						p.streamID, bt.AbsTimecode(),
						ErrWriteTimeout,
					)
				}
				// Closed by Shutdown. The block is not submitted.
				return nil
			}
			curConn.countBlock()

			muConn.Lock()
			// Do not update the base if the connection was discarded by the
			// timeout while submitting.
			if conn == curConn && timeoutGen == curGen {
				lastAbsTime = absTime
			}
			muConn.Unlock()
			return nil
		},
		fnReadResponse: func() (*FragmentEvent, error) {
			resp, ok := <-chResp
			if !ok {
				return nil, io.EOF
			}
			return resp, nil
		},
		fnShutdown: func(ctx context.Context) error {
			return shutdown(ctx)
		},
		fnClose: func() error {
			cancel()
			return shutdown(context.Background())
		},
	}

	return writer, nil
}

// putSegments encodes fragments and puts them to the server.
//
// Connections are processed one by one in the order they were prepared, so a
// retried connection and the next connection never overlap. This keeps the
// ReadResponse event order identical to the persistence order.
//
// A prepared connection that was discarded before being activated is skipped:
// sending it would produce an empty fragment and an extra connection event.
// chResp is closed when putSegments returns.
func (p *Provider) putSegments(ctx context.Context, connQueue *connectionQueue, chResp chan *FragmentEvent, opts *PutMediaOptions) {
	defer close(chResp)

	for {
		c, ok := connQueue.pop()
		if !ok {
			return
		}
		// Wait until the connection is activated or closed.
		select {
		case <-c.activated:
		case <-ctx.Done():
			return
		}
		if !c.isActive() {
			// Prepared but never used. It must not be sent to the server.
			continue
		}
		if c.isClosed() && c.numBlock() == 0 {
			// Activated but closed (e.g. by Shutdown) before any block was
			// submitted. Sending it would produce an empty fragment.
			continue
		}
		if err := p.putMedia(ctx, c, chResp, opts); err != nil {
			if ctx.Err() != nil {
				// The writer was closed. The error is a consequence of the
				// cancellation and is not a persistence failure.
				continue
			}
			opts.onError(sanitizeError(err))
		}
	}
}

// putMedia encodes a fragment as mkv and puts to the server.
// Received FragmentEvents are forwarded to chResp.
func (p *Provider) putMedia(ctx context.Context, conn *connection, chResp chan *FragmentEvent, opts *PutMediaOptions) error {
	segmentUuid := opts.segmentUID
	if segmentUuid == nil {
		var err error
		segmentUuid, err = generateRandomUUID()
		if err != nil {
			return err
		}
	}

	data := struct {
		Header  EBMLHeader   `ebml:"EBML"`
		Segment SegmentWrite `ebml:",size=unknown"`
	}{
		Header: EBMLHeader{
			EBMLVersion:            1,
			EBMLReadVersion:        1,
			EBMLMaxIDLength:        4,
			EBMLMaxSizeLength:      8,
			EBMLDocType:            "matroska",
			EBMLDocTypeVersion:     2,
			EBMLDocTypeReadVersion: 2,
		},
		Segment: SegmentWrite{
			Info: Info{
				SegmentUID:    segmentUuid,
				TimecodeScale: TimecodeScale,
				Title:         opts.title,
				MuxingApp:     "kinesisvideomanager.Provider",
				WritingApp:    "kinesisvideomanager.Provider",
			},
			Tracks: Tracks{
				TrackEntry: p.tracks,
			},
			Cluster: ClusterWrite{
				Timecode:    conn.BlockChWithBaseTimecode.Timecode,
				SimpleBlock: conn.BlockChWithBaseTimecode.Block,
			},
			Tags: Tags{
				Tag: conn.BlockChWithBaseTimecode.Tag,
			},
		},
	}

	r, wOutRaw := io.Pipe()
	wOutBuf := bufio.NewWriter(wOutRaw)
	writeErr := func() error { return nil }
	var w io.Writer
	var backup *bytes.Buffer

	if opts.retryCount > 0 {
		// Ignore error when http request body is closed.
		// Continue marshalling whole fragment and retry sending later.
		noErrWriter := &ignoreErrWriter{Writer: wOutBuf}
		writeErr = noErrWriter.Err

		// Take copy of the fragment.
		backup = p.bufferPool.Get().(*bytes.Buffer)
		defer p.bufferPool.Put(backup)
		backup.Reset()
		w = io.MultiWriter(backup, noErrWriter)
	} else {
		w = io.Writer(wOutBuf)
	}

	var errFlush, errMarshal error
	chMarshalDone := make(chan struct{})
	go func() {
		defer func() {
			close(chMarshalDone)
			wOutRaw.CloseWithError(io.EOF)
		}()
		if err := ebml.Marshal(&data, w); err != nil {
			errMarshal = fmt.Errorf("ebml marshalling: %w", err)
			return
		}
		if err := wOutBuf.Flush(); err != nil {
			errFlush = fmt.Errorf("flushing buffer: %w", err)
		}
	}()

	var wgResp sync.WaitGroup

	handleResp := func() chan *FragmentEvent {
		chRespRaw := make(chan *FragmentEvent)
		wgResp.Add(1)
		go func() {
			defer wgResp.Done()
			for fe := range chRespRaw {
				if fe.ErrorId == INVALID_MKV_DATA && conn.numBlock() == 0 {
					// Ignore INVALID_MKV_DATA due to zero Block segment.
					continue
				}
				if fe.EventType == FRAGMENT_EVENT_PERSISTED {
					conn.persisted.Store(true)
				}
				chResp <- fe
			}
		}()
		return chRespRaw
	}

	errPutMedia := p.putMediaRaw(ctx, r, handleResp(), opts)
	_ = r.Close()

	<-chMarshalDone
	// Wait for the events to be delivered before the next connection starts,
	// so ReadResponse order is always the persistence order.
	wgResp.Wait()

	if errMarshal != nil {
		// Marshal error is not recoverable.
		return errMarshal
	}
	if conn.numBlock() == 0 {
		// No Block is written and INVALID_MKV_DATA is returned.
		return nil
	}

	err := newMultiError(errPutMedia, errFlush, writeErr())
	if err != nil && conn.persisted.Load() {
		// The fragment was already persisted by one of the attempts.
		// Retrying would store the same fragment twice, and the fragment must
		// stay bound to this connection's base timecode.
		return nil
	}
	if err == nil {
		return nil
	}

	if opts.retryCount == 0 {
		return sanitizeError(err)
	}

	opts.logger.Debug("Retrying PutMedia")
	interval := opts.retryIntervalBase
L_RETRY:
	for i := 0; i < opts.retryCount; i++ {
		select {
		case <-time.After(interval):
		case <-ctx.Done():
			break L_RETRY
		}

		opts.logger.Infof(
			`Retrying PutMedia: { StreamID: "%s", RetryCount: %d, Err: %s }`,
			p.streamID, i,
			strconv.Quote(sanitizeErrorText(err.Error())),
		)
		// The retried body is the backup taken when this connection was
		// marshalled. It contains only this connection's blocks and its
		// original base timecode, so a retried fragment can never be mixed
		// into another connection.
		err = p.putMediaRaw(ctx, bytes.NewReader(backup.Bytes()), handleResp(), opts)
		wgResp.Wait()
		if err == nil || conn.persisted.Load() {
			return nil
		}
		if fe, ok := err.(*FragmentEventError); ok && opts.fragmentHeadDumpLen > 0 {
			bb := backup.Bytes()
			if len(bb) > opts.fragmentHeadDumpLen {
				fe.fragmentHead = bb[:opts.fragmentHeadDumpLen]
			} else {
				fe.fragmentHead = bb
			}
		}
		if ctx.Err() != nil {
			break
		}
		interval *= 2
	}
	return markRetryExhausted(err)
}

// markRetryExhausted marks the error as a PutMedia retry exhaustion.
// FragmentEventError is returned as-is (with the mark) so callers can keep
// type-asserting it.
func markRetryExhausted(err error) error {
	if fe, ok := err.(*FragmentEventError); ok {
		fe.retryExhausted = true
		return fe
	}
	return &retryExhaustedError{err: err}
}

// putMediaRaw puts a fragment to the server.
// chResp will be closed by putMediaRaw.
func (p *Provider) putMediaRaw(ctx context.Context, r io.Reader, chResp chan *FragmentEvent, opts *PutMediaOptions) error {
	ctx2, cancel := context.WithCancel(ctx)
	defer cancel()

	var closeRespOnce sync.Once
	defer func() {
		closeRespOnce.Do(func() {
			// Close chResp on error
			close(chResp)
		})
	}()

	req, err := http.NewRequestWithContext(ctx2, "POST", p.endpoint, r)
	if err != nil {
		return fmt.Errorf("creating http request: %w", err)
	}
	if p.streamID.StreamName() != nil {
		req.Header.Set("x-amzn-stream-name", *p.streamID.StreamName())
	}
	if p.streamID.StreamARN() != nil {
		req.Header.Set("x-amzn-stream-arn", *p.streamID.StreamARN())
	}
	req.Header.Set("x-amzn-fragment-timecode-type", string(opts.fragmentTimecodeType))
	req.Header.Set("x-amzn-producer-start-timestamp", opts.producerStartTimestamp)

	if err := p.cli.sign(ctx, req, nil); err != nil {
		return fmt.Errorf("presigning http request: %w", err)
	}
	res, err := opts.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("sending http request: %w", err)
	}

	defer func() {
		_ = res.Body.Close()
	}()

	if res.StatusCode != 200 {
		body, err := ioutil.ReadAll(res.Body)
		if err != nil {
			return fmt.Errorf("reading http response: %w", err)
		}
		return fmt.Errorf("%d: %s", res.StatusCode, string(body))
	}

	closeRespOnce.Do(func() {
		// chResp will be closed in fragment event receive goroutine
	})

	chFE := make(chan *FragmentEvent)
	chErr := make(chan error, 1)
	go func() {
		for fe := range chFE {
			switch fe.EventType {
			case FRAGMENT_EVENT_ERROR:
				chErr <- fe.AsError()
				cancel()
			case FRAGMENT_EVENT_PERSISTED:
				cancel()
			}
			chResp <- fe
		}
		close(chErr)
		close(chResp)
	}()
	if err := parseFragmentEvent(
		res.Body, chFE,
	); err != nil && err != context.Canceled {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return <-chErr
}

func generateRandomUUID() ([]byte, error) {
	return uuid.New().MarshalBinary()
}

func WithSegmentUID(segmentUID []byte) PutMediaOption {
	return func(p *PutMediaOptions) {
		p.segmentUID = segmentUID
	}
}

func WithTitle(title string) PutMediaOption {
	return func(p *PutMediaOptions) {
		p.title = title
	}
}

func WithFragmentTimecodeType(fragmentTimecodeType FragmentTimecodeType) PutMediaOption {
	return func(p *PutMediaOptions) {
		p.fragmentTimecodeType = fragmentTimecodeType
	}
}

func WithProducerStartTimestamp(producerStartTimestamp time.Time) PutMediaOption {
	return func(p *PutMediaOptions) {
		p.producerStartTimestamp = ToTimestamp(producerStartTimestamp)
	}
}

func WithConnectionTimeout(timeout time.Duration) PutMediaOption {
	return func(p *PutMediaOptions) {
		p.connectionTimeout = timeout
	}
}

// WithFragmentHeadDumpLen sets fragment data head dump length embedded to the FragmentEvent error message.
// Data dump is enabled only if PutMediaRetry is enabled.
// Set zero to disable.
func WithFragmentHeadDumpLen(n int) PutMediaOption {
	return func(p *PutMediaOptions) {
		p.fragmentHeadDumpLen = n
	}
}

func WithHttpClient(client aws.HTTPClient) PutMediaOption {
	return func(p *PutMediaOptions) {
		p.httpClient = client
	}
}

func WithTags(tags func() []SimpleTag) PutMediaOption {
	return func(p *PutMediaOptions) {
		p.tags = tags
	}
}

func OnError(onError func(error)) PutMediaOption {
	return func(p *PutMediaOptions) {
		p.onError = onError
	}
}

// OnPutMediaNewConn registers a func that will be called before
// creating a new PutMedia API connection.
// Media stream processing is blocked until the func returns.
func OnPutMediaNewConn(onNewConn func()) PutMediaOption {
	return func(p *PutMediaOptions) {
		p.onNewConn = onNewConn
	}
}

// OnPutMediaSwitchConn registers a func that will be called before
// switching a PutMedia API connection.
// Media stream processing is blocked until the func returns.
func OnPutMediaSwitchConn(onSwitchConn func(timecode uint64)) PutMediaOption {
	return func(p *PutMediaOptions) {
		p.onSwitchConn = onSwitchConn
	}
}

func WithPutMediaRetry(count int, intervalBase time.Duration) PutMediaOption {
	return func(p *PutMediaOptions) {
		p.retryCount = count
		p.retryIntervalBase = intervalBase
	}
}

func WithPutMediaBufferLen(n int) PutMediaOption {
	return func(p *PutMediaOptions) {
		p.lenBlockBuffer = n
	}
}

func WithPutMediaResponseBufferLen(n int) PutMediaOption {
	return func(p *PutMediaOptions) {
		p.lenResponseBuffer = n
	}
}

func WithPutMediaLogger(logger LoggerIF) PutMediaOption {
	return func(p *PutMediaOptions) {
		p.logger = logger
	}
}
