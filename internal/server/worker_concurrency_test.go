package server

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ybouhjira/claude-code-tts/internal/tts"
)

// fakeSynth is a controllable synthesizer used by the concurrency tests. It can
// block (gate), slow down (delay) or fail, and it records how many times each
// distinct text was synthesized so tests can prove no job is executed twice.
type fakeSynth struct {
	mu      sync.Mutex
	calls   map[string]int
	delay   time.Duration
	err     error
	gate    chan struct{}
	entered chan string
}

func newFakeSynth() *fakeSynth {
	return &fakeSynth{calls: make(map[string]int), entered: make(chan string, 1024)}
}

func (f *fakeSynth) Synthesize(text string, _ tts.Voice) ([]byte, error) {
	f.mu.Lock()
	f.calls[text]++
	f.mu.Unlock()

	select {
	case f.entered <- text:
	default:
	}

	if f.gate != nil {
		<-f.gate
	}
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	if f.err != nil {
		return nil, f.err
	}
	return []byte("fake-mp3"), nil
}

func (f *fakeSynth) callCount(text string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[text]
}

func (f *fakeSynth) totalCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	total := 0
	for _, n := range f.calls {
		total += n
	}
	return total
}

// fakePlayer never touches real audio hardware.
type fakePlayer struct {
	playErr error
}

func (p *fakePlayer) Play([]byte) error { return p.playErr }
func (p *fakePlayer) IsPlaying() bool   { return false }

func newTestPool(workers, queue int, synth synthesizer, player audioPlayer) *WorkerPool {
	wp := NewWorkerPool(workers, queue)
	if synth != nil {
		wp.ttsClient = synth
	}
	if player != nil {
		wp.audioPlayer = player
	}
	return wp
}

// waitFor polls cond until it returns true or the deadline elapses.
func waitFor(t *testing.T, timeout time.Duration, msg string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", msg)
}

// assertTerminal verifies the job reached exactly one terminal state.
func assertTerminal(t *testing.T, job *Job) {
	t.Helper()
	switch job.status() {
	case JobStatusCompleted, JobStatusFailed, JobStatusCancelled:
	default:
		t.Errorf("job %s left in non-terminal status %q", job.ID, job.status())
	}
}

func TestPauseQueuesJobsAndResumeProcessesEachExactlyOnce(t *testing.T) {
	synth := newFakeSynth()
	wp := newTestPool(2, 50, synth, &fakePlayer{})
	wp.Start()
	defer wp.Stop()

	wp.Pause()
	const n = 20
	for i := 0; i < n; i++ {
		if _, err := wp.Submit(fmt.Sprintf("paused-%d", i), tts.VoiceAlloy); err != nil {
			t.Fatalf("submit %d failed: %v", i, err)
		}
	}

	// While paused nothing may be processed and everything stays pending.
	time.Sleep(50 * time.Millisecond)
	status := wp.GetStatus()
	if !status.IsPaused {
		t.Error("expected status to report paused")
	}
	if status.QueuePending != n {
		t.Errorf("expected %d pending while paused, got %d", n, status.QueuePending)
	}
	if status.TotalProcessed != 0 {
		t.Errorf("expected 0 processed while paused, got %d", status.TotalProcessed)
	}
	if synth.totalCalls() != 0 {
		t.Errorf("expected no synthesis while paused, got %d calls", synth.totalCalls())
	}

	wp.Resume()
	waitFor(t, 5*time.Second, "all paused jobs to complete", func() bool {
		return wp.GetStatus().TotalProcessed == n
	})

	for i := 0; i < n; i++ {
		if c := synth.callCount(fmt.Sprintf("paused-%d", i)); c != 1 {
			t.Errorf("text paused-%d synthesized %d times, want exactly 1", i, c)
		}
	}
	if got := wp.GetStatus().QueuePending; got != 0 {
		t.Errorf("expected 0 pending after resume, got %d", got)
	}
}

func TestPauseThenClearThenResumeDoesNotExecuteCancelledJobs(t *testing.T) {
	synth := newFakeSynth()
	wp := newTestPool(2, 50, synth, &fakePlayer{})
	wp.Start()
	defer wp.Stop()

	wp.Pause()
	const n = 10
	for i := 0; i < n; i++ {
		if _, err := wp.Submit(fmt.Sprintf("clear-%d", i), tts.VoiceNova); err != nil {
			t.Fatalf("submit %d failed: %v", i, err)
		}
	}

	cleared := wp.Clear()
	if cleared != n {
		t.Fatalf("expected Clear to cancel %d jobs, got %d", n, cleared)
	}

	status := wp.GetStatus()
	if status.QueuePending != 0 {
		t.Errorf("expected 0 pending after clear, got %d", status.QueuePending)
	}
	if status.TotalCancelled != int64(n) {
		t.Errorf("expected %d cancelled, got %d", n, status.TotalCancelled)
	}
	if status.TotalProcessed != 0 {
		t.Errorf("expected 0 processed after clear, got %d", status.TotalProcessed)
	}

	// Resume must not resurrect cancelled jobs.
	wp.Resume()
	time.Sleep(100 * time.Millisecond)
	if synth.totalCalls() != 0 {
		t.Errorf("cancelled jobs were synthesized %d times", synth.totalCalls())
	}
	if got := wp.GetStatus().TotalProcessed; got != 0 {
		t.Errorf("cancelled jobs were counted as processed: %d", got)
	}

	// The pool still works after a clear.
	if _, err := wp.Submit("after-clear", tts.VoiceAlloy); err != nil {
		t.Fatalf("submit after clear failed: %v", err)
	}
	waitFor(t, 2*time.Second, "post-clear job to complete", func() bool {
		return wp.GetStatus().TotalProcessed == 1
	})
}

func TestClearDoesNotCancelJobAlreadyProcessing(t *testing.T) {
	synth := newFakeSynth()
	gate := make(chan struct{})
	synth.gate = gate
	wp := newTestPool(1, 10, synth, &fakePlayer{})
	wp.Start()
	defer wp.Stop()

	processing, err := wp.Submit("already-running", tts.VoiceAlloy)
	if err != nil {
		t.Fatalf("submit failed: %v", err)
	}
	// Wait until the worker has claimed and entered synthesis.
	waitFor(t, 2*time.Second, "first job to start processing", func() bool {
		return processing.status() == JobStatusProcessing
	})

	pending, err := wp.Submit("still-queued", tts.VoiceEcho)
	if err != nil {
		t.Fatalf("submit failed: %v", err)
	}
	waitFor(t, 2*time.Second, "second job to be queued", func() bool {
		return wp.GetStatus().QueuePending == 1
	})

	cleared := wp.Clear()
	if cleared != 1 {
		t.Fatalf("expected Clear to cancel only the queued job, got %d", cleared)
	}
	if pending.status() != JobStatusCancelled {
		t.Errorf("expected queued job cancelled, got %q", pending.status())
	}
	if got := processing.status(); got == JobStatusCancelled {
		t.Error("processing job must not be cancelled by Clear")
	}

	close(gate)
	waitFor(t, 2*time.Second, "in-flight job to finish", func() bool {
		return processing.status() == JobStatusCompleted
	})
	if synth.callCount("still-queued") != 0 {
		t.Error("cleared job was executed")
	}
}

func TestClearRacesWithDequeueAndNeverLosesOrDuplicatesJobs(t *testing.T) {
	synth := newFakeSynth()
	synth.delay = time.Millisecond
	wp := newTestPool(4, 400, synth, &fakePlayer{})
	wp.Start()

	const n = 200
	var mu sync.Mutex
	accepted := make([]*Job, 0, n)

	var submitWG sync.WaitGroup
	submitWG.Add(1)
	go func() {
		defer submitWG.Done()
		for i := 0; i < n; i++ {
			if job, err := wp.Submit(fmt.Sprintf("race-%d", i), tts.VoiceAlloy); err == nil {
				mu.Lock()
				accepted = append(accepted, job)
				mu.Unlock()
			}
		}
	}()

	// Clear aggressively while jobs are being submitted and dequeued.
	clearDone := make(chan struct{})
	go func() {
		defer close(clearDone)
		for i := 0; i < 500; i++ {
			wp.Clear()
			time.Sleep(100 * time.Microsecond)
		}
	}()

	submitWG.Wait()
	<-clearDone
	wp.Stop()

	mu.Lock()
	jobs := append([]*Job(nil), accepted...)
	mu.Unlock()

	status := wp.GetStatus()
	if status.QueuePending != 0 {
		t.Errorf("expected empty queue after stop, got %d pending", status.QueuePending)
	}

	byStatus := map[string]int{}
	for _, job := range jobs {
		assertTerminal(t, job)
		byStatus[job.status()]++
	}

	// Every accepted job ends in exactly one state; totals must agree.
	if got := int64(len(jobs)); got != status.TotalProcessed+status.TotalFailed+status.TotalCancelled {
		t.Errorf("accepted=%d but processed+failed+cancelled=%d (p=%d f=%d c=%d)",
			got, status.TotalProcessed+status.TotalFailed+status.TotalCancelled,
			status.TotalProcessed, status.TotalFailed, status.TotalCancelled)
	}
	if int64(byStatus[JobStatusCompleted]) != status.TotalProcessed {
		t.Errorf("completed jobs=%d but processed counter=%d", byStatus[JobStatusCompleted], status.TotalProcessed)
	}

	// No job may be executed more than once.
	for i := 0; i < n; i++ {
		if c := synth.callCount(fmt.Sprintf("race-%d", i)); c > 1 {
			t.Errorf("text race-%d executed %d times", i, c)
		}
	}
}

func TestStopRejectsNewSubmissionsWithExplicitError(t *testing.T) {
	wp := newTestPool(2, 10, newFakeSynth(), &fakePlayer{})
	wp.Start()
	wp.Stop()

	job, err := wp.Submit("after-stop", tts.VoiceAlloy)
	if !errors.Is(err, ErrPoolStopped) {
		t.Fatalf("expected ErrPoolStopped, got %v", err)
	}
	if job == nil {
		t.Fatal("expected a job to be returned even when rejected")
	}
	if job.Status != JobStatusFailed {
		t.Errorf("expected rejected job status failed, got %q", job.Status)
	}
	if job.Error == "" {
		t.Error("expected rejected job to carry an error message")
	}
	if got := wp.GetStatus().QueuePending; got != 0 {
		t.Errorf("rejected submission must not be pending, got %d", got)
	}
}

func TestStopCancelsStillQueuedJobs(t *testing.T) {
	synth := newFakeSynth()
	wp := newTestPool(1, 20, synth, &fakePlayer{})

	// Never start the workers: everything stays queued.
	queued := make([]*Job, 0, 5)
	for i := 0; i < 5; i++ {
		job, err := wp.Submit(fmt.Sprintf("queued-%d", i), tts.VoiceFable)
		if err != nil {
			t.Fatalf("submit failed: %v", err)
		}
		queued = append(queued, job)
	}

	done := make(chan struct{})
	go func() {
		wp.Stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop hung with queued jobs")
	}

	for _, job := range queued {
		if job.status() != JobStatusCancelled {
			t.Errorf("queued job %s not cancelled on stop: %q", job.ID, job.status())
		}
	}
	status := wp.GetStatus()
	if status.QueuePending != 0 {
		t.Errorf("expected 0 pending after stop, got %d", status.QueuePending)
	}
	if status.TotalCancelled != 5 {
		t.Errorf("expected 5 cancelled after stop, got %d", status.TotalCancelled)
	}
	if synth.totalCalls() != 0 {
		t.Errorf("queued jobs were executed during stop: %d calls", synth.totalCalls())
	}
}

func TestStopIsIdempotentAndSafeConcurrently(t *testing.T) {
	wp := newTestPool(3, 10, newFakeSynth(), &fakePlayer{})
	wp.Start()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			wp.Stop()
		}()
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("concurrent Stop calls hung or panicked")

	}

	// Stop after stop must also be a no-op.
	wp.Stop()
	wp.Stop()
}

func TestStopRacesWithConcurrentSubmit(t *testing.T) {
	synth := newFakeSynth()
	synth.delay = time.Millisecond
	wp := newTestPool(4, 100, synth, &fakePlayer{})
	wp.Start()

	const submitters = 16
	const perSubmitter = 40

	var mu sync.Mutex
	var accepted []*Job
	var rejected int

	var wg sync.WaitGroup
	for g := 0; g < submitters; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < perSubmitter; i++ {
				job, err := wp.Submit(fmt.Sprintf("stop-race-%d-%d", g, i), tts.VoiceOnyx)
				if err == nil {
					mu.Lock()
					accepted = append(accepted, job)
					mu.Unlock()
					continue
				}
				// Rejections are legitimate here: the fixed-size queue can fill
				// before Stop is reached, and anything attempted afterwards must
				// be refused. Either way the job must carry a failed status and
				// must not be counted as pending.
				if !errors.Is(err, ErrPoolStopped) && !strings.Contains(err.Error(), "queue is full") {
					t.Errorf("unexpected submit error: %v", err)
				}
				if job == nil || job.Status != JobStatusFailed {
					t.Errorf("rejected job should be marked failed, got %+v", job)
				}
				mu.Lock()
				rejected++
				mu.Unlock()
			}
		}(g)
	}

	// Stop while submissions are in flight.
	time.Sleep(5 * time.Millisecond)
	wp.Stop()

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("submit goroutines hung during stop")
	}

	mu.Lock()
	acceptedCopy := append([]*Job(nil), accepted...)
	rejectedCount := rejected
	mu.Unlock()

	// Stop guarantees the pool is closed, so every submission attempted after
	// it must have been rejected with an explicit error (never silently
	// dropped, never panicking on a closed channel).
	if post, err := wp.Submit("definitely-after-stop", tts.VoiceAlloy); !errors.Is(err, ErrPoolStopped) {
		t.Fatalf("expected ErrPoolStopped after stop, got %v (job=%v)", err, post)
	}

	for _, job := range acceptedCopy {
		assertTerminal(t, job)
	}

	status := wp.GetStatus()
	if int64(len(acceptedCopy)) != status.TotalProcessed+status.TotalFailed+status.TotalCancelled {
		t.Errorf("accepted=%d but terminal totals=%d", len(acceptedCopy),
			status.TotalProcessed+status.TotalFailed+status.TotalCancelled)
	}
	t.Logf("accepted=%d rejected=%d processed=%d failed=%d cancelled=%d",
		len(acceptedCopy), rejectedCount, status.TotalProcessed, status.TotalFailed, status.TotalCancelled)
}

func TestStatusInvariantsUnderConcurrentOperations(t *testing.T) {
	synth := newFakeSynth()
	synth.delay = time.Millisecond
	wp := newTestPool(3, 200, synth, &fakePlayer{})
	wp.Start()

	var mu sync.Mutex
	var accepted []*Job

	stopOps := make(chan struct{})
	var ops sync.WaitGroup

	// Submitters.
	for g := 0; g < 6; g++ {
		ops.Add(1)
		go func(g int) {
			defer ops.Done()
			for i := 0; i < 40; i++ {
				if job, err := wp.Submit(fmt.Sprintf("inv-%d-%d", g, i), tts.VoiceShimmer); err == nil {
					mu.Lock()
					accepted = append(accepted, job)
					mu.Unlock()
				}
				time.Sleep(time.Duration(i%3) * 100 * time.Microsecond)
			}
		}(g)
	}

	// Pause/resume flapping.
	ops.Add(1)
	go func() {
		defer ops.Done()
		for i := 0; i < 40; i++ {
			wp.Pause()
			time.Sleep(200 * time.Microsecond)
			wp.Resume()
			time.Sleep(200 * time.Microsecond)
		}
		wp.Resume()
	}()

	// Clearer.
	ops.Add(1)
	go func() {
		defer ops.Done()
		for i := 0; i < 40; i++ {
			wp.Clear()
			time.Sleep(300 * time.Microsecond)
		}
	}()

	// Status readers checking invariants on every snapshot.
	statusErrs := make(chan string, 1000)
	ops.Add(1)
	go func() {
		defer ops.Done()
		for i := 0; i < 400; i++ {
			select {
			case <-stopOps:
				return
			default:
			}
			st := wp.GetStatus()
			if st.QueuePending < 0 {
				statusErrs <- "negative queue_pending"
			}
			if st.QueuePending > st.QueueSize {
				statusErrs <- fmt.Sprintf("queue_pending %d exceeds queue_size %d", st.QueuePending, st.QueueSize)
			}
			if st.TotalProcessed < 0 || st.TotalFailed < 0 || st.TotalCancelled < 0 {
				statusErrs <- "negative counter"
			}
			pendingInRecent := 0
			seen := map[string]bool{}
			for _, j := range st.RecentJobs {
				if seen[j.ID] {
					statusErrs <- "duplicate job in recent_jobs"
				}
				seen[j.ID] = true
				switch j.Status {
				case JobStatusPending:
					pendingInRecent++
				case JobStatusProcessing, JobStatusCompleted, JobStatusFailed, JobStatusCancelled:
				default:
					statusErrs <- "unexpected job status " + j.Status
				}
			}
			if pendingInRecent > st.QueuePending {
				statusErrs <- fmt.Sprintf("%d pending jobs in recent list but queue_pending=%d", pendingInRecent, st.QueuePending)
			}
			time.Sleep(100 * time.Microsecond)
		}
	}()

	ops.Wait()
	close(stopOps)
	wp.Resume()
	wp.Stop()

	close(statusErrs)
	for msg := range statusErrs {
		t.Error(msg)
	}

	mu.Lock()
	jobs := append([]*Job(nil), accepted...)
	mu.Unlock()

	byStatus := map[string]int{}
	for _, job := range jobs {
		assertTerminal(t, job)
		byStatus[job.status()]++
	}

	status := wp.GetStatus()
	if got := int64(len(jobs)); got != status.TotalProcessed+status.TotalFailed+status.TotalCancelled {
		t.Errorf("accepted=%d but processed+failed+cancelled=%d", got,
			status.TotalProcessed+status.TotalFailed+status.TotalCancelled)
	}
	if int64(byStatus[JobStatusCompleted]) != status.TotalProcessed {
		t.Errorf("completed=%d processed counter=%d", byStatus[JobStatusCompleted], status.TotalProcessed)
	}
	if int64(byStatus[JobStatusCancelled]) != status.TotalCancelled {
		t.Errorf("cancelled jobs=%d cancelled counter=%d", byStatus[JobStatusCancelled], status.TotalCancelled)
	}
	if status.QueuePending != 0 {
		t.Errorf("expected 0 pending after stop, got %d", status.QueuePending)
	}
}

func TestRejectedSubmissionNotCountedAsPending(t *testing.T) {
	wp := newTestPool(1, 2, newFakeSynth(), &fakePlayer{})

	// Fill the queue exactly (workers not started).
	for i := 0; i < 2; i++ {
		if _, err := wp.Submit("fill", tts.VoiceAlloy); err != nil {
			t.Fatalf("submit %d failed: %v", i, err)
		}
	}
	if got := wp.GetStatus().QueuePending; got != 2 {
		t.Fatalf("expected 2 pending, got %d", got)
	}

	rejected, err := wp.Submit("overflow", tts.VoiceAlloy)
	if err == nil {
		t.Fatal("expected rejection when queue is full")
	}
	if rejected.Status != JobStatusFailed {
		t.Errorf("expected rejected job failed, got %q", rejected.Status)
	}
	if got := wp.GetStatus().QueuePending; got != 2 {
		t.Errorf("rejected submission changed pending count to %d, want 2", got)
	}

	// The rejected job must not inflate the failure counter (it never ran).
	if got := wp.GetStatus().TotalFailed; got != 0 {
		t.Errorf("rejected job counted as failed processing: %d", got)
	}
}

func TestClearIsIdempotentWhenNothingQueued(t *testing.T) {
	wp := newTestPool(1, 5, newFakeSynth(), &fakePlayer{})
	wp.Start()
	defer wp.Stop()

	if got := wp.Clear(); got != 0 {
		t.Errorf("expected Clear on empty queue to cancel 0, got %d", got)
	}
	if got := wp.GetStatus().TotalCancelled; got != 0 {
		t.Errorf("expected 0 cancelled after empty clear, got %d", got)
	}
}

func TestPauseIsIdempotentAndResumeWithoutPauseWorks(t *testing.T) {
	synth := newFakeSynth()
	wp := newTestPool(1, 10, synth, &fakePlayer{})
	wp.Start()
	defer wp.Stop()

	wp.Pause()
	wp.Pause()
	wp.Resume()
	wp.Resume()

	job, err := wp.Submit("after-double-resume", tts.VoiceAlloy)
	if err != nil {
		t.Fatalf("submit failed: %v", err)
	}
	waitFor(t, 2*time.Second, "job to complete after double resume", func() bool {
		return job.status() == JobStatusCompleted
	})
}

func TestPauseDoesNotInterruptInFlightJob(t *testing.T) {
	synth := newFakeSynth()
	gate := make(chan struct{})
	synth.gate = gate
	wp := newTestPool(1, 10, synth, &fakePlayer{})
	wp.Start()
	defer wp.Stop()

	job, err := wp.Submit("in-flight", tts.VoiceAlloy)
	if err != nil {
		t.Fatalf("submit failed: %v", err)
	}
	waitFor(t, 2*time.Second, "job to start", func() bool {
		return job.status() == JobStatusProcessing
	})

	// Pause while the job is mid-synthesis: it must still complete.
	wp.Pause()
	close(gate)
	waitFor(t, 2*time.Second, "in-flight job to finish while paused", func() bool {
		return job.status() == JobStatusCompleted
	})

	// A job submitted while paused must stay queued.
	wp.Pause()
	queued, err := wp.Submit("queued-under-pause", tts.VoiceAlloy)
	if err != nil {
		t.Fatalf("submit failed: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if queued.status() != JobStatusPending {
		t.Errorf("expected job queued while paused to stay pending, got %q", queued.status())
	}
	if got := wp.GetStatus().QueuePending; got != 1 {
		t.Errorf("expected 1 pending while paused, got %d", got)
	}

	wp.Resume()
	waitFor(t, 2*time.Second, "queued job to run after resume", func() bool {
		return queued.status() == JobStatusCompleted
	})
}

func TestStartAfterStopIsIgnored(t *testing.T) {
	wp := newTestPool(2, 10, newFakeSynth(), &fakePlayer{})
	wp.Start()
	wp.Stop()

	// Starting a stopped pool must not spawn workers or panic.
	wp.Start()
	wp.Stop()
	if _, err := wp.Submit("post-restart", tts.VoiceAlloy); !errors.Is(err, ErrPoolStopped) {
		t.Errorf("expected stopped pool to reject submission, got %v", err)
	}
}

func TestFailedJobsReachFailedTerminalState(t *testing.T) {
	synth := newFakeSynth()
	synth.err = errors.New("synthesis exploded")
	wp := newTestPool(1, 10, synth, &fakePlayer{})
	wp.Start()
	defer wp.Stop()

	job, err := wp.Submit("will-fail", tts.VoiceAlloy)
	if err != nil {
		t.Fatalf("submit failed: %v", err)
	}
	waitFor(t, 2*time.Second, "job to fail", func() bool {
		return job.status() == JobStatusFailed
	})
	if job.Error == "" {
		t.Error("expected job error to be recorded")
	}
	status := wp.GetStatus()
	if status.TotalFailed != 1 {
		t.Errorf("expected 1 failed, got %d", status.TotalFailed)
	}
	if status.TotalProcessed != 0 {
		t.Errorf("failed job must not count as processed, got %d", status.TotalProcessed)
	}
	if status.QueuePending != 0 {
		t.Errorf("failed job must not remain pending, got %d", status.QueuePending)
	}
}
