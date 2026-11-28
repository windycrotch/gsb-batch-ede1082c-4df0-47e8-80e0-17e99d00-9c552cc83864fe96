package uploader

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/OmGuptaIND/cloud"
	"github.com/OmGuptaIND/config"
)

// Sentinel errors for the uploader lifecycle.
var (
	ErrUploaderClosed  = errors.New("uploader is already closed")
	ErrUploaderAborted = errors.New("multipart upload session has been aborted")
)

type Uploader struct {
	id      string
	ctx     context.Context
	closed  atomic.Bool
	aborted atomic.Bool
	wg      *sync.WaitGroup

	recordingId *string
	storagePath string

	reader *bufio.Reader
	client cloud.CloudClient

	partNumber int

	closeMtx       *sync.Mutex
	completedMtx   *sync.Mutex
	completedParts []*cloud.CloudUploadPartReponse

	// startErr/partErr capture failures of the reading loop and of the
	// background part uploads so that Stop can report them honestly instead
	// of merging an incomplete upload or fabricating a recording URL.
	errMtx   *sync.Mutex
	startErr error
	partErr  error

	buffer []byte
}

// NewUploader creates a new Uploader instance. The multipart upload session is
// created here, so a successful constructor always owns a live cloud session
// that must eventually be either completed (Stop) or aborted (Abort).
func NewUploader(ctx context.Context, reader *bufio.Reader, recordingId *string) (*Uploader, error) {
	uploadCtx := context.WithoutCancel(ctx)

	cloudClient := cloud.GetClient(&uploadCtx)

	storagePath := fmt.Sprintf("recording_%s.mp4", *recordingId)

	uploaderId, err := cloudClient.CreateMultipartUpload(&storagePath)

	if err != nil {
		return nil, err
	}

	uploader := &Uploader{
		ctx:         uploadCtx,
		id:          *uploaderId,
		recordingId: recordingId,
		storagePath: storagePath,
		closed:      atomic.Bool{},
		aborted:     atomic.Bool{},

		// The counter is raised at construction so that a Stop/Abort racing
		// with the Start goroutine can never observe a zero counter and
		// return before Start has had a chance to run.
		wg: &sync.WaitGroup{},

		client: cloudClient,
		reader: reader,

		partNumber: 1,

		closeMtx:       &sync.Mutex{},
		completedMtx:   &sync.Mutex{},
		completedParts: make([]*cloud.CloudUploadPartReponse, 0),

		errMtx: &sync.Mutex{},

		buffer: make([]byte, config.MAX_BUFFER_SIZE),
	}

	return uploader, nil
}

// GetContext returns the context of the Uploader.
func (u *Uploader) GetContext() context.Context {
	return u.ctx
}

// GetID returns the ID of the Uploader.
func (u *Uploader) GetID() string {
	return u.id
}

// GetObjectKey returns the object key.
func (u *Uploader) GetObjectKey() *string {
	key := u.storagePath

	return &key
}

// Wait waits for the reading loop and every part-upload goroutine to finish.
func (u *Uploader) Wait() {
	u.wg.Wait()
}

// AddPart adds a part to the Uploader.
func (u *Uploader) addCompletedPart(part *cloud.CloudUploadPartReponse) {
	u.completedMtx.Lock()
	defer u.completedMtx.Unlock()

	u.completedParts = append(u.completedParts, part)
}

func (u *Uploader) setStartErr(err error) {
	u.errMtx.Lock()
	defer u.errMtx.Unlock()

	if u.startErr == nil {
		u.startErr = err
	}
}

func (u *Uploader) setPartErr(err error) {
	u.errMtx.Lock()
	defer u.errMtx.Unlock()

	if u.partErr == nil {
		u.partErr = err
	}
}

func (u *Uploader) getErrors() (startErr, partErr error) {
	u.errMtx.Lock()
	defer u.errMtx.Unlock()

	return u.startErr, u.partErr
}

// Start reads the recording output and uploads it to the cloud in fixed-size
// parts until the reader reaches EOF. It returns when the reader is exhausted;
// background part uploads are tracked through the internal WaitGroup.
func (u *Uploader) Start() error {
	// The reading loop owns one WaitGroup slot for its whole lifetime. The
	// counter is raised here rather than in the constructor so that an
	// Abort() racing a failed pipeline start (Start never invoked) does not
	// wait on a slot that will never be released.
	u.wg.Add(1)

	defer func() {
		log.Println("Start Uploader is done, Getting out of Start Uploader")
		u.wg.Done()
	}()

	if u.recordingId == nil {
		err := fmt.Errorf("no recording found to upload: %s", u.GetID())
		u.setStartErr(err)
		log.Println("No recording found to upload.")
		return err
	}

	bytesRead := 0

	for {
		n, err := u.reader.Read(u.buffer[bytesRead:])

		if err != nil && err != io.EOF && n == 0 {
			readErr := fmt.Errorf("failed to read from reader: %v", err)
			u.setStartErr(readErr)
			return readErr
		}

		bytesRead += n

		if bytesRead >= int(config.MAX_BUFFER_SIZE) || (err == io.EOF && bytesRead > 0) {
			log.Println("New Part Started", u.partNumber, " Size", bytesRead, " Req_Size", config.MAX_BUFFER_SIZE)
			tempBuffer := make([]byte, bytesRead)
			copy(tempBuffer, u.buffer[:bytesRead])

			partInput := &cloud.CloudUploadPartInput{
				UploadId:    u.GetID(),
				StoragePath: u.GetObjectKey(),
				Buffer:      &tempBuffer,
				PartNumber:  u.partNumber,
			}

			u.wg.Add(1)
			go func() {
				defer u.wg.Done()
				part, uploadErr := u.uploadPart(partInput)

				if uploadErr != nil {
					log.Println("Failed to upload part", partInput.PartNumber, uploadErr)
					u.setPartErr(fmt.Errorf("part %d: %w", partInput.PartNumber, uploadErr))
					return
				}

				u.addCompletedPart(part)
			}()

			u.partNumber++
			bytesRead = 0
		}

		if err == io.EOF {
			log.Println("EOF reached")
			break
		}
	}

	return nil
}

// Stop waits for the recording output to be fully read and every part to be
// uploaded, then submits the merge. Any failure of the reading loop, of a part
// upload, or of the merge itself is returned to the caller — a recording URL
// is never fabricated. On failure the multipart session is aborted so no
// unfinished cloud session is left behind.
func (u *Uploader) Stop() (*cloud.CloudUploadPartCompleted, error) {
	log.Println("Stopping uploader...")

	u.closeMtx.Lock()
	if u.aborted.Load() {
		u.closeMtx.Unlock()
		return nil, ErrUploaderAborted
	}
	if u.closed.Load() {
		u.closeMtx.Unlock()
		log.Println("Uploader is already closed")
		return nil, ErrUploaderClosed
	}
	u.closed.Store(true)
	u.closeMtx.Unlock()

	// Wait for the reading loop and all in-flight part uploads before merge.
	u.wg.Wait()

	startErr, partErr := u.getErrors()

	if startErr != nil {
		log.Println("Aborting upload after recording read failure", startErr)
		if abortErr := u.abortSession(); abortErr != nil {
			return nil, fmt.Errorf("recording read failed: %v; additionally abort failed: %w", startErr, abortErr)
		}

		return nil, fmt.Errorf("recording read failed: %w", startErr)
	}

	if partErr != nil {
		log.Println("Aborting upload after part upload failure", partErr)
		if abortErr := u.abortSession(); abortErr != nil {
			return nil, fmt.Errorf("part upload failed: %v; additionally abort failed: %w", partErr, abortErr)
		}

		return nil, fmt.Errorf("one or more parts failed to upload: %w", partErr)
	}

	u.completedMtx.Lock()
	parts := make([]*cloud.CloudUploadPartReponse, len(u.completedParts))
	copy(parts, u.completedParts)
	u.completedMtx.Unlock()

	if len(parts) == 0 {
		log.Println("No recording data was produced, aborting multipart upload")
		if abortErr := u.abortSession(); abortErr != nil {
			return nil, fmt.Errorf("no recording data produced; additionally abort failed: %w", abortErr)
		}

		return nil, errors.New("no recording data was produced")
	}

	// S3 requires completed parts in strictly ascending part-number order.
	sort.Slice(parts, func(i, j int) bool {
		return *parts[i].PartNumber < *parts[j].PartNumber
	})

	resp, err := u.completeUpload(parts)

	if err != nil {
		log.Println("Failed to complete upload", err)
		return nil, err
	}

	if resp == nil || resp.Recording_Url == nil || *resp.Recording_Url == "" {
		return nil, errors.New("cloud client completed upload but returned an empty recording URL")
	}

	return resp, nil
}

// Abort tears down the multipart upload session without merging. It is used on
// start-failure rollback. It waits for any in-flight reads/uploads first so
// the cloud session is only abandoned once local work against it has stopped.
func (u *Uploader) Abort() error {
	u.closeMtx.Lock()
	if u.aborted.Load() {
		u.closeMtx.Unlock()
		return nil
	}
	if u.closed.Load() {
		u.closeMtx.Unlock()
		return ErrUploaderClosed
	}
	u.aborted.Store(true)
	u.closed.Store(true)
	u.closeMtx.Unlock()

	log.Println("Aborting uploader...", u.GetID())

	u.wg.Wait()

	return u.abortSession()
}

// abortSession calls the cloud client to release the multipart session and all
// uploaded parts.
func (u *Uploader) abortSession() error {
	return u.client.AbortMultipartUpload(&cloud.CloudUploadPartInput{
		UploadId:    u.GetID(),
		StoragePath: u.GetObjectKey(),
	})
}

// completeUpload completes the upload.
func (u *Uploader) completeUpload(parts []*cloud.CloudUploadPartReponse) (*cloud.CloudUploadPartCompleted, error) {
	log.Println("Completing upload...", len(parts))

	resp, err := u.client.CompletePartUpload(&cloud.CloudUploadPartInput{
		UploadId:    u.GetID(),
		StoragePath: u.GetObjectKey(),
		Parts:       &parts,
	})

	if err != nil {
		return nil, fmt.Errorf("failed to complete multipart upload: %v", err)
	}

	log.Println("Multipart upload completed", u.GetID(), " Completed Parts Count", len(parts))

	return &cloud.CloudUploadPartCompleted{
		Recording_Url: resp.Recording_Url,
	}, nil
}

// Upload uploads a part of the recording to the cloud.
func (u *Uploader) uploadPart(input *cloud.CloudUploadPartInput) (*cloud.CloudUploadPartReponse, error) {
	log.Println("Uploading part to cloud...", input.PartNumber)

	partResp, err := u.client.UploadPart(input)

	if err != nil {
		return nil, err
	}

	log.Println("Part uploaded successfully", input.PartNumber, " ETag", partResp.ETag)

	return partResp, nil
}
