package server

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ybouhjira/claude-code-tts/internal/audio"
	"github.com/ybouhjira/claude-code-tts/internal/logging"
	"github.com/ybouhjira/claude-code-tts/internal/tts"
)

// Job status values. Every accepted job must end in exactly one terminal
// state: completed, failed or cancelled. It must never be left in pending or
// processing, and it must never be both cancelled and executed.
const (
	JobStatusPending    = "pending"
	JobStatusProcessing = "processing"
	JobStatusCompleted  = "completed"
	JobStatusFailed     = "failed"
	JobStatusCancelled  = "cancelled"
)

// ErrPoolStopped is returned when a job is submitted after (or while) the
// worker pool is shutting down. The returned job is marked as failed so the
// caller always gets an explicit result instead of hanging or panicking on a
// closed channel.
var ErrPoolStopped = errors.New("worker pool is stopped: not accepting new jobs after shutdown")

// synthesizer is the subset of *tts.Client used by the worker pool. It is an
// interface so tests can substitute a controllable implementation.
type synthesizer interface {
	Synthesize(text string, voice tts.Voice) ([]byte, error)
}

// audioPlayer is the subset of *audio.Player used by the worker pool.
type audioPlayer interface {
	Play(audioData []byte) error
	IsPlaying() bool
}

// Job represents a TTS job in the queue
type Job struct {
	ID        string    `json:"id"`
	Text      string    `json:"text"`
	Voice     tts.Voice `json:"voice"`
	CreatedAt time.Time `json:"created_at"`
	Status    string    `json:"status"` // pending, processing, completed, failed, cancelled
	Error     string    `json:"error,omitempty"`
	mu        sync.RWMutex
}

// transition atomically moves the job from "from" to "to". It reports whether
// the transition happened, which makes every state change idempotent and
// prevents a job from being, for example, both cancelled and completed.
func (j *Job) transition(from, to, errMsg string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.Status != from {
		return false
	}
	j.Status = to
	if errMsg != "" {
		j.Error = errMsg
	}
	return true
}

// status returns the current status under lock.
func (j *Job) status() string {
	j.mu.RLock()
	defer j.mu.RUnlock()
	return j.Status
}

// claimForProcessing moves a not-yet-started job into the processing state.
// It accepts jobs whose status is pending, empty (a job constructed directly
// by a caller without an explicit status) or already processing, and refuses
// anything with a terminal result. Returning false means another transition
// already finalized the job, so it must not be executed.
func (j *Job) claimForProcessing() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	switch j.Status {
	case JobStatusPending, "", JobStatusProcessing:
		j.Status = JobStatusProcessing
		return true
	default:
		return false
	}
}

// snapshot returns a deep copy of the job so callers never share mutable
// state with the worker goroutines.
func (j *Job) snapshot() *Job {
	j.mu.RLock()
	defer j.mu.RUnlock()
	return &Job{
		ID:        j.ID,
		Text:      j.Text,
		Voice:     j.Voice,
		CreatedAt: j.CreatedAt,
		Status:    j.Status,
		Error:     j.Error,
	}
}

// WorkerPool manages TTS job processing.
//
// Queue ownership is guarded by queueMu: Submit, Clear, Stop and the workers'
// dequeue path all take it, so a job is either still in the queue (and thus
// visible to Clear) or has been atomically claimed by a worker (and is no
// longer clearable). The condition variable wakes workers after a submit, a
// resume, or a stop.
type WorkerPool struct {
	ttsClient   synthesizer
	audioPlayer audioPlayer
	jobs        chan *Job
	jobHistory  []*Job
	historyMu   sync.RWMutex
	workerCount int
	queueSize   int

	queueMu sync.Mutex
	cond    *sync.Cond
	stopped bool

	processed atomic.Int64
	failed    atomic.Int64
	cancelled atomic.Int64
	paused    atomic.Bool
	jobSeq    atomic.Uint64

	stopOnce sync.Once
	wg       sync.WaitGroup
	shutdown chan struct{}
}

// NewWorkerPool creates a new worker pool
func NewWorkerPool(workerCount, queueSize int) *WorkerPool {
	wp := &WorkerPool{
		ttsClient:   tts.NewClient(),
		audioPlayer: audio.NewPlayer(),
		jobs:        make(chan *Job, queueSize),
		jobHistory:  make([]*Job, 0),
		workerCount: workerCount,
		queueSize:   queueSize,
		shutdown:    make(chan struct{}),
	}
	wp.cond = sync.NewCond(&wp.queueMu)
	return wp
}

// Start launches the worker goroutines
func (wp *WorkerPool) Start() {
	// Hold queueMu across the check and the wg.Add calls so Start cannot race
	// with Stop's wg.Wait. The launched workers block in dequeue until the
	// lock is released.
	wp.queueMu.Lock()
	if wp.stopped {
		wp.queueMu.Unlock()
		logging.Warn("Start called after worker pool was stopped; ignoring")
		return
	}
	for i := 0; i < wp.workerCount; i++ {
		wp.wg.Add(1)
		go wp.worker(i)
	}
	wp.queueMu.Unlock()
	logging.Info("Started %d TTS workers with queue size %d", wp.workerCount, wp.queueSize)
}

// Stop gracefully shuts down the worker pool.
//
// It can safely be called multiple times and concurrently with Submit, Clear,
// Pause and Resume. Pending jobs are cancelled so they still reach a terminal
// state, in-flight jobs are allowed to finish, and no new jobs are accepted
// once Stop has been entered.
func (wp *WorkerPool) Stop() {
	wp.stopOnce.Do(func() {
		logging.Info("Stopping worker pool...")

		wp.queueMu.Lock()
		wp.stopped = true
		// Cancel everything that has not started yet so no accepted job is
		// left pending after shutdown.
		wp.cancelQueuedLocked("worker pool stopped")
		// Wake any worker parked on the condition variable so it can observe
		// the stopped flag and exit. stopOnce guarantees the channel is closed
		// exactly once even if Stop is called repeatedly.
		close(wp.shutdown)
		wp.cond.Broadcast()
		wp.queueMu.Unlock()

		// Wait outside the queue lock: finishing jobs loop back into dequeue,
		// which itself needs queueMu.
		wp.wg.Wait()
		logging.Info("Worker pool stopped (processed=%d, failed=%d, cancelled=%d)",
			wp.processed.Load(), wp.failed.Load(), wp.cancelled.Load())
	})
	// If another goroutine already performed the shutdown, make sure we do
	// not return before the workers have actually finished.
	wp.wg.Wait()
}

// worker processes jobs from the queue
func (wp *WorkerPool) worker(id int) {
	defer wp.wg.Done()
	logging.Debug("Worker %d started", id)

	for {
		job, ok := wp.dequeue(id)
		if !ok {
			logging.Debug("Worker %d shutting down", id)
			return
		}
		wp.processJob(job)
	}
}

// dequeue atomically claims the next pending job. It blocks while the pool is
// paused or empty, and returns false only when the pool has been stopped. A
// claimed job is moved to "processing" before the worker releases queueMu, so
// Clear can never see (or cancel) a job that has already started.
func (wp *WorkerPool) dequeue(id int) (*Job, bool) {
	wp.queueMu.Lock()
	defer wp.queueMu.Unlock()

	for {
		if wp.stopped {
			return nil, false
		}
		if !wp.paused.Load() && len(wp.jobs) > 0 {
			job := <-wp.jobs
			if job.claimForProcessing() {
				logging.Debug("Worker %d claimed job %s", id, job.ID)
				return job, true
			}
			// Defensive: a job that already has a terminal result should never
			// be in the queue, but skip it rather than processing it twice.
			logging.Warn("Worker %d: skipping job %s in unexpected state %q", id, job.ID, job.status())
			continue
		}
		wp.cond.Wait()
	}
}

// processJob handles a single TTS job
func (wp *WorkerPool) processJob(job *Job) {
	startTime := time.Now()
	logging.Info("Job %s: starting (voice=%s, text_len=%d)", job.ID, job.Voice, len(job.Text))

	// Jobs claimed by dequeue are already processing. This also supports
	// callers/tests that hand a not-yet-started job straight to processJob.
	if !job.claimForProcessing() {
		// It was cancelled or otherwise finalized in the meantime; never
		// execute a job that already has a terminal result.
		logging.Debug("Job %s: no longer startable (status %q), skipping execution", job.ID, job.status())
		return
	}

	// Synthesize audio
	logging.Debug("Job %s: calling OpenAI TTS API...", job.ID)
	audioData, err := wp.ttsClient.Synthesize(job.Text, job.Voice)
	if err != nil {
		if job.transition(JobStatusProcessing, JobStatusFailed, err.Error()) {
			wp.failed.Add(1)
		}
		logging.Error("Job %s: TTS synthesis failed after %v: %v", job.ID, time.Since(startTime), err)
		return
	}
	logging.Debug("Job %s: received %d bytes of audio", job.ID, len(audioData))

	// Play audio (mutex protected - only one plays at a time)
	logging.Debug("Job %s: starting audio playback...", job.ID)
	if err := wp.audioPlayer.Play(audioData); err != nil {
		if job.transition(JobStatusProcessing, JobStatusFailed, err.Error()) {
			wp.failed.Add(1)
		}
		logging.Error("Job %s: playback failed after %v: %v", job.ID, time.Since(startTime), err)
		return
	}

	if job.transition(JobStatusProcessing, JobStatusCompleted, "") {
		wp.processed.Add(1)
	}
	logging.Info("Job %s: completed successfully in %v", job.ID, time.Since(startTime))
}

// Submit adds a new job to the queue.
//
// The returned job always has a meaningful status: pending when accepted, or
// failed when the submission was rejected (queue full or pool stopped). A
// rejected job is never counted as pending.
func (wp *WorkerPool) Submit(text string, voice tts.Voice) (*Job, error) {
	job := &Job{
		ID:        fmt.Sprintf("job-%d-%d", time.Now().UnixNano(), wp.jobSeq.Add(1)),
		Text:      text,
		Voice:     voice,
		CreatedAt: time.Now(),
		Status:    JobStatusPending,
	}

	logging.Debug("Submit: created job %s", job.ID)

	// Serialize with Clear/Stop/worker dequeue so an accepted job is either
	// queued or rejected, never lost, and never queued into a stopping pool.
	wp.queueMu.Lock()
	defer wp.queueMu.Unlock()

	if wp.stopped {
		job.transition(JobStatusPending, JobStatusFailed, ErrPoolStopped.Error())
		wp.recordJob(job)
		logging.Warn("Submit: pool stopped, rejecting job %s", job.ID)
		return job, ErrPoolStopped
	}

	select {
	case wp.jobs <- job:
		wp.recordJob(job)
		wp.cond.Signal()
		logging.Debug("Submit: job %s queued (queue_pending=%d)", job.ID, len(wp.jobs))
		return job, nil
	default:
		job.transition(JobStatusPending, JobStatusFailed, "queue is full")
		wp.recordJob(job)
		logging.Warn("Submit: queue full, rejecting job %s", job.ID)
		return job, fmt.Errorf("job queue is full (size: %d)", wp.queueSize)
	}
}

// recordJob appends a job to the bounded history. Callers hold queueMu (and
// it takes historyMu) so status snapshots taken under queueMu see a
// consistent queue/history pair.
func (wp *WorkerPool) recordJob(job *Job) {
	wp.historyMu.Lock()
	wp.jobHistory = append(wp.jobHistory, job)
	if len(wp.jobHistory) > 100 {
		wp.jobHistory = wp.jobHistory[1:]
	}
	historyLen := len(wp.jobHistory)
	wp.historyMu.Unlock()
	logging.Debug("Submit: job history size = %d", historyLen)
}

// Status returns current worker pool statistics
type PoolStatus struct {
	WorkerCount    int    `json:"worker_count"`
	QueueSize      int    `json:"queue_size"`
	QueuePending   int    `json:"queue_pending"`
	TotalProcessed int64  `json:"total_processed"`
	TotalFailed    int64  `json:"total_failed"`
	TotalCancelled int64  `json:"total_cancelled"`
	IsPlaying      bool   `json:"is_playing"`
	IsPaused       bool   `json:"is_paused"`
	RecentJobs     []*Job `json:"recent_jobs,omitempty"`
}

// GetStatus returns the current pool status.
//
// QueuePending is derived from the actual queue length while holding queueMu,
// and the recent-jobs snapshots are taken under the same lock, so the reported
// count and list are mutually consistent: a job shown as pending is in the
// queue, and cleared or rejected jobs never inflate the pending count.
// Counters are monotonic atomic totals and can never go negative.
func (wp *WorkerPool) GetStatus() PoolStatus {
	// Take queueMu so pending and the job snapshots describe the same instant.
	// The per-job locks held inside are short-lived single-word reads/writes,
	// so this never blocks on network or audio I/O.
	wp.queueMu.Lock()
	pending := len(wp.jobs)
	paused := wp.paused.Load()

	wp.historyMu.RLock()
	historyLen := len(wp.jobHistory)
	start := historyLen - 10
	if start < 0 {
		start = 0
	}
	recentJobs := make([]*Job, 0, historyLen-start)
	for _, job := range wp.jobHistory[start:] {
		recentJobs = append(recentJobs, job.snapshot())
	}
	wp.historyMu.RUnlock()
	wp.queueMu.Unlock()

	return PoolStatus{
		WorkerCount:    wp.workerCount,
		QueueSize:      wp.queueSize,
		QueuePending:   pending,
		TotalProcessed: wp.processed.Load(),
		TotalFailed:    wp.failed.Load(),
		TotalCancelled: wp.cancelled.Load(),
		IsPlaying:      wp.audioPlayer.IsPlaying(),
		IsPaused:       paused,
		RecentJobs:     recentJobs,
	}
}

// Pause pauses job processing. Jobs already being processed are allowed to
// finish; queued jobs stay in the queue until Resume or Clear.
func (wp *WorkerPool) Pause() {
	wp.queueMu.Lock()
	wp.paused.Store(true)
	wp.queueMu.Unlock()
	logging.Info("Worker pool paused")
}

// Resume resumes job processing and wakes the waiting workers.
func (wp *WorkerPool) Resume() {
	wp.queueMu.Lock()
	wp.paused.Store(false)
	wp.cond.Broadcast()
	wp.queueMu.Unlock()
	logging.Info("Worker pool resumed")
}

// cancelIfNotStarted moves a queued job to the cancelled state. Jobs still in
// the queue have never been claimed by a worker, so they are always safe to
// cancel; a terminal or processing status is refused so a job can never be
// both cancelled and executed.
func (j *Job) cancelIfNotStarted(reason string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	switch j.Status {
	case JobStatusPending, "":
		j.Status = JobStatusCancelled
		if reason != "" {
			j.Error = reason
		}
		return true
	default:
		return false
	}
}

// cancelQueuedLocked cancels every job still sitting in the queue, moving it
// to the cancelled state and incrementing the cancelled counter. Callers must
// hold queueMu. Jobs already claimed by a worker are not in the channel and
// are therefore unaffected.
func (wp *WorkerPool) cancelQueuedLocked(reason string) int {
	cancelled := 0
	for {
		select {
		case job := <-wp.jobs:
			if job.cancelIfNotStarted(reason) {
				wp.cancelled.Add(1)
				cancelled++
			}
		default:
			return cancelled
		}
	}
}

// Clear cancels all jobs that have not started processing yet and reports how
// many were cancelled.
//
// Because claiming a job and draining the queue both hold queueMu, a job is
// either still queued (and gets cancelled) or already processing (and is left
// alone to complete or fail). Jobs are never both cancelled and executed.
func (wp *WorkerPool) Clear() int {
	wp.queueMu.Lock()
	defer wp.queueMu.Unlock()

	cleared := wp.cancelQueuedLocked("queue cleared")
	logging.Info("Cleared %d pending jobs from queue", cleared)
	return cleared
}
