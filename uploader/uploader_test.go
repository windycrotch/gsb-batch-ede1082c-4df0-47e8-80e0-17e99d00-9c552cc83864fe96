package uploader

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/OmGuptaIND/cloud"
	"github.com/OmGuptaIND/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeCloudClient records every cloud interaction so the uploader lifecycle
// can be asserted without a real S3 endpoint.
type fakeCloudClient struct {
	mu sync.Mutex

	createdPath   string
	createdCount  int
	abortCount    int
	completeCount int
	uploadedParts []int
	mergedParts   []int
	partETags     map[int]string

	uploadErr   error
	completeErr error
	abortErr    error
	emptyURL    bool
}

func (f *fakeCloudClient) CreateMultipartUpload(storagePath *string) (*string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.createdCount++
	f.createdPath = *storagePath

	id := "upload-123"
	return &id, nil
}

func (f *fakeCloudClient) UploadPart(input *cloud.CloudUploadPartInput) (*cloud.CloudUploadPartReponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.uploadErr != nil {
		return nil, f.uploadErr
	}

	partNumber := input.PartNumber
	f.uploadedParts = append(f.uploadedParts, partNumber)

	etag := f.partETags[partNumber]
	pn := int64(partNumber)

	return &cloud.CloudUploadPartReponse{ETag: &etag, PartNumber: &pn}, nil
}

func (f *fakeCloudClient) CompletePartUpload(input *cloud.CloudUploadPartInput) (*cloud.CloudUploadPartCompleted, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.completeCount++

	for _, part := range *input.Parts {
		f.mergedParts = append(f.mergedParts, int(*part.PartNumber))
	}

	if f.completeErr != nil {
		return nil, f.completeErr
	}

	if f.emptyURL {
		return &cloud.CloudUploadPartCompleted{Recording_Url: nil}, nil
	}

	url := "https://bucket.example.com/" + *input.StoragePath
	return &cloud.CloudUploadPartCompleted{Recording_Url: &url}, nil
}

func (f *fakeCloudClient) AbortMultipartUpload(input *cloud.CloudUploadPartInput) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.abortCount++
	return f.abortErr
}

func (f *fakeCloudClient) UploadFile(fileName *string, filePath string) error { return nil }
func (f *fakeCloudClient) DownloadFile(fileName *string, downloadPath string) error {
	return nil
}

func (f *fakeCloudClient) snapshot() (aborts, completes int, parts, merged []int) {
	f.mu.Lock()
	defer f.mu.Unlock()

	parts = append([]int(nil), f.uploadedParts...)
	merged = append([]int(nil), f.mergedParts...)
	return f.abortCount, f.completeCount, parts, merged
}

// newTestUploader builds an uploader whose reader returns the given data, with
// the fake cloud client injected through the context.
func newTestUploader(t *testing.T, data []byte, client cloud.CloudClient) *Uploader {
	t.Helper()

	ctx := context.WithValue(context.Background(), config.CloudClientKey, client)
	reader := bufio.NewReader(bytes.NewReader(data))
	recordingID := "rec-1"

	u, err := NewUploader(ctx, reader, &recordingID)
	require.NoError(t, err)

	return u
}

// TestUploaderHappyPathMergesParts: all parts upload, Stop completes the merge
// and returns the real cloud URL.
func TestUploaderHappyPathMergesParts(t *testing.T) {
	// Two full buffers plus a remainder -> three parts.
	data := make([]byte, (2*int(config.MAX_BUFFER_SIZE))+1024)
	client := &fakeCloudClient{partETags: map[int]string{}}
	for i := 1; i <= 3; i++ {
		client.partETags[i] = "etag"
	}

	u := newTestUploader(t, data, client)

	require.NoError(t, u.Start())

	resp, err := u.Stop()
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.NotEmpty(t, *resp.Recording_Url)

	aborts, completes, parts, _ := client.snapshot()
	assert.Equal(t, 0, aborts)
	assert.Equal(t, 1, completes)
	assert.ElementsMatch(t, []int{1, 2, 3}, parts)
}

// TestUploaderPartFailureAbortsAndReports: a failed part upload must abort the
// session and return an error instead of a fake URL.
func TestUploaderPartFailureAbortsAndReports(t *testing.T) {
	data := make([]byte, int(config.MAX_BUFFER_SIZE)+1024)
	client := &fakeCloudClient{
		partETags: map[int]string{1: "etag", 2: "etag"},
		uploadErr: errors.New("storage unavailable"),
	}

	u := newTestUploader(t, data, client)

	_ = u.Start()

	resp, err := u.Stop()
	require.Error(t, err)
	assert.Nil(t, resp)

	aborts, completes, _, _ := client.snapshot()
	assert.Equal(t, 1, aborts)
	assert.Equal(t, 0, completes)
}

// TestUploaderMergeFailureReturnsError: a failing CompletePartUpload must
// surface the error with no fabricated URL.
func TestUploaderMergeFailureReturnsError(t *testing.T) {
	data := make([]byte, 1024)
	client := &fakeCloudClient{
		partETags:   map[int]string{1: "etag"},
		completeErr: errors.New("merge rejected"),
	}

	u := newTestUploader(t, data, client)
	require.NoError(t, u.Start())

	resp, err := u.Stop()
	require.Error(t, err)
	assert.Nil(t, resp)

	_, completes, _, _ := client.snapshot()
	assert.Equal(t, 1, completes)
}

// TestUploaderEmptyRecordingAborts: zero bytes means no parts; the session is
// aborted rather than completing an empty object.
func TestUploaderEmptyRecordingAborts(t *testing.T) {
	client := &fakeCloudClient{}

	u := newTestUploader(t, []byte{}, client)
	require.NoError(t, u.Start())

	resp, err := u.Stop()
	require.Error(t, err)
	assert.Nil(t, resp)

	aborts, completes, _, _ := client.snapshot()
	assert.Equal(t, 1, aborts)
	assert.Equal(t, 0, completes)
}

// TestUploaderAbortReleasesSession: Abort during rollback calls the cloud abort
// exactly once and subsequent Stop reports the aborted state.
func TestUploaderAbortReleasesSession(t *testing.T) {
	client := &fakeCloudClient{}
	u := newTestUploader(t, make([]byte, 1024), client)

	require.NoError(t, u.Abort())

	aborts, _, _, _ := client.snapshot()
	assert.Equal(t, 1, aborts)

	// A second abort is a no-op...
	require.NoError(t, u.Abort())
	aborts, _, _, _ = client.snapshot()
	assert.Equal(t, 1, aborts)

	// ...and Stop must not attempt a merge on an aborted session.
	resp, err := u.Stop()
	require.ErrorIs(t, err, ErrUploaderAborted)
	assert.Nil(t, resp)
}

// TestUploaderDoubleStopIsClosedError: once Stop has completed, another Stop
// returns ErrUploaderClosed without re-merging.
func TestUploaderDoubleStopIsClosedError(t *testing.T) {
	client := &fakeCloudClient{partETags: map[int]string{1: "etag"}}
	u := newTestUploader(t, make([]byte, 1024), client)

	require.NoError(t, u.Start())
	_, err := u.Stop()
	require.NoError(t, err)

	resp, err := u.Stop()
	require.ErrorIs(t, err, ErrUploaderClosed)
	assert.Nil(t, resp)

	_, completes, _, _ := client.snapshot()
	assert.Equal(t, 1, completes)
}

// TestUploaderReadErrorAborts: a reader that fails (rather than clean EOF)
// makes Stop abort and report the read failure.
type failingReader struct{}

func (failingReader) Read(p []byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestUploaderReadErrorAborts(t *testing.T) {
	client := &fakeCloudClient{}
	ctx := context.WithValue(context.Background(), config.CloudClientKey, client)
	recordingID := "rec-err"

	u, err := NewUploader(ctx, bufio.NewReader(failingReader{}), &recordingID)
	require.NoError(t, err)

	require.Error(t, u.Start())

	resp, err := u.Stop()
	require.Error(t, err)
	assert.Nil(t, resp)

	aborts, completes, _, _ := client.snapshot()
	assert.Equal(t, 1, aborts)
	assert.Equal(t, 0, completes)
}

// TestUploaderPartsSortedBeforeMerge: the merge input must carry parts in
// ascending part-number order even though uploads finish out of order.
// outOfOrderClient delays part 1 so the background uploads complete out of
// part-number order, then asserts the merge still receives ascending parts.
type outOfOrderClient struct {
	*fakeCloudClient
}

func (c *outOfOrderClient) UploadPart(input *cloud.CloudUploadPartInput) (*cloud.CloudUploadPartReponse, error) {
	if input.PartNumber == 1 {
		time.Sleep(150 * time.Millisecond)
	}

	return c.fakeCloudClient.UploadPart(input)
}

// TestUploaderPartsSortedBeforeMerge: even when uploads finish out of order,
// the part list handed to CompletePartUpload must be ascending.
func TestUploaderPartsSortedBeforeMerge(t *testing.T) {
	data := make([]byte, (3*int(config.MAX_BUFFER_SIZE))+10)
	client := &outOfOrderClient{
		fakeCloudClient: &fakeCloudClient{partETags: map[int]string{1: "a", 2: "b", 3: "c", 4: "d"}},
	}

	u := newTestUploader(t, data, client)
	require.NoError(t, u.Start())

	_, err := u.Stop()
	require.NoError(t, err)

	_, _, _, merged := client.snapshot()
	assert.Equal(t, []int{1, 2, 3, 4}, merged, "merge must receive ascending part numbers")
}

// TestUploaderStopWaitsForInFlightParts: Stop must block until background part
// uploads finish before completing, even if they take a moment.
func TestUploaderStopWaitsForInFlightParts(t *testing.T) {
	data := make([]byte, int(config.MAX_BUFFER_SIZE)+1024)
	client := &slowFakeClient{
		fakeCloudClient: &fakeCloudClient{partETags: map[int]string{1: "a", 2: "b"}},
		delay:           100 * time.Millisecond,
	}

	u := newTestUploader(t, data, client)
	require.NoError(t, u.Start())

	done := make(chan struct{})

	go func() {
		_, _ = u.Stop()
		close(done)
	}()

	select {
	case <-done:
		// Fine if it naturally completed.
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not return after in-flight parts settled")
	}

	_, _, parts, _ := client.fakeCloudClient.snapshot()
	assert.ElementsMatch(t, []int{1, 2}, parts)
}

type slowFakeClient struct {
	*fakeCloudClient
	delay time.Duration
}

func (s *slowFakeClient) UploadPart(input *cloud.CloudUploadPartInput) (*cloud.CloudUploadPartReponse, error) {
	time.Sleep(s.delay)
	return s.fakeCloudClient.UploadPart(input)
}
