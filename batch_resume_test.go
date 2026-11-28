// Copyright ©2026 Evolution. All rights reserved.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.

// Offline tests for resumable, recoverable and mutually exclusive batch
// runs of the "ease run" sub-command.
//
// All tests use locally built fake ffmpeg/ffprobe executables, so they do
// not require any real video tooling or network access.
package main

import (
	"encoding/csv"
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/evolution-gaming/ease/internal/batch"
	"github.com/evolution-gaming/ease/internal/it"
	"github.com/evolution-gaming/ease/internal/metric"
	"github.com/evolution-gaming/ease/internal/safelock"
)

// loadTestState reads the batch state from an output directory.
func loadTestState(t *testing.T, outDir string) *batch.State {
	t.Helper()
	state, err := batch.Load(outDir)
	it.Must(t, err == nil, "loading batch state: got = %v, want = nil", err)
	return state
}

// runOffline executes the run sub-command against the fake tooling.
func runOffline(t *testing.T, plan, outDir, conf string) error {
	t.Helper()
	return CreateRunCommand().Run([]string{
		"-plan", plan, "-out-dir", outDir, "-conf", conf,
	})
}

// A fully successful offline run completes every entry and produces a CSV
// report whose header matches the historical, pre-batch-state layout.
func Test_RunApp_Batch_OfflineSuccess(t *testing.T) {
	installFakeTools(t, fakeToolEnv{})
	conf := fakeToolsConfig(t)
	plan := fixMultiEntryPlan(t, "")
	outDir := path.Join(t.TempDir(), "out")

	err := runOffline(t, plan, outDir, conf)
	it.Must(t, err == nil, "offline run should succeed: got = %v", err)

	state := loadTestState(t, outDir)
	it.Must(t, len(state.Entries) == 2, "want 2 entries, got = %d", len(state.Entries))
	for _, e := range state.Entries {
		it.Should(t, e.Status == batch.StatusCompleted,
			"entry %s should be completed, got = %s", e.Name, e.Status)
	}

	fd, err := os.Open(path.Join(outDir, "report.csv"))
	it.Must(t, err == nil, "opening report: %v", err)
	defer fd.Close()
	records, err := csv.NewReader(fd).ReadAll()
	it.Must(t, err == nil, "reading report: %v", err)
	// Header + two data rows.
	it.Must(t, len(records) == 3, "want 3 CSV rows, got = %d", len(records))
	// The all-success report must keep the exact historical header, without
	// any batch-specific columns appended.
	wantHeader := []string{
		"Name", "SourceFile", "CompressedFile", "VQMResultFile", "Cmd",
		"HStime", "HUtime", "HElapsed", "Stime", "Utime", "Elapsed",
		"VQMStime", "VQMUtime", "VQMElapsed", "MaxRss", "VideoDuration",
		"AvgEncodingSpeed",
		"PSNRMin", "PSNRMax", "PSNRMean", "PSNRHarmonicMean", "PSNRStDev", "PSNRVariance",
		"MS_SSIMMin", "MS_SSIMMax", "MS_SSIMMean", "MS_SSIMHarmonicMean", "MS_SSIMStDev", "MS_SSIMVariance",
		"VMAFMin", "VMAFMax", "VMAFMean", "VMAFHarmonicMean", "VMAFStDev", "VMAFVariance",
		"BitrateMin", "BitrateMax", "BitrateMean",
	}
	it.Should(t, len(records[0]) == len(wantHeader),
		"header column count mismatch: got = %d, want = %d", len(records[0]), len(wantHeader))
	for i, h := range wantHeader {
		it.Should(t, records[0][i] == h, "header[%d]: got = %q, want = %q", i, records[0][i], h)
	}
	// Metric values from the fake VMAF JSON must be present and non-zero.
	vmafMeanIdx := indexOf(t, records[0], "VMAFMean")
	it.Should(t, records[1][vmafMeanIdx] != "" && records[1][vmafMeanIdx] != "0",
		"VMAFMean should be measured, got = %q", records[1][vmafMeanIdx])
}

// An encoding failure marks the entry failed, keeps the other entry
// completable, ends the run with a non-zero exit and renders the failed
// entry with an explicit marker and empty (not zero) metric cells.
func Test_RunApp_Batch_EncodingFailureThenResume(t *testing.T) {
	installFakeTools(t, fakeToolEnv{})
	conf := fakeToolsConfig(t)
	plan := fixMultiEntryPlan(t, "scheme_a")
	outDir := path.Join(t.TempDir(), "out")

	err := runOffline(t, plan, outDir, conf)
	var appErr *AppError
	it.Must(t, errors.As(err, &appErr), "want AppError, got = %v", err)
	it.Should(t, appErr.ExitCode() == 1, "want exit code 1, got = %d", appErr.ExitCode())

	state := loadTestState(t, outDir)
	var failed, completed *batch.Entry
	for _, e := range state.Entries {
		switch e.Status {
		case batch.StatusFailed:
			failed = e
		case batch.StatusCompleted:
			completed = e
		}
	}
	it.Must(t, failed != nil && failed.Name == "scheme_a", "scheme_a should be failed")
	it.Must(t, completed != nil && completed.Name == "scheme_b", "scheme_b should be completed")
	it.Should(t, failed.FailureReason != "", "failed entry should record a reason")

	// The report covers both entries; the failed row carries the marker and
	// empty metric cells rather than zeros.
	rows := readCSV(t, path.Join(outDir, "report.csv"))
	header := rows[0]
	statusIdx := indexOf(t, header, "Status")
	errorIdx := indexOf(t, header, "Error")
	vmafIdx := indexOf(t, header, "VMAFMean")
	var failedRow, completedRow []string
	for _, r := range rows[1:] {
		switch r[0] {
		case "scheme_a":
			failedRow = r
		case "scheme_b":
			completedRow = r
		}
	}
	it.Must(t, failedRow != nil && completedRow != nil, "report must contain both entries")
	it.Should(t, failedRow[statusIdx] == "failed", "failed marker: got = %q", failedRow[statusIdx])
	it.Should(t, failedRow[errorIdx] != "", "failed row should carry the error message")
	it.Should(t, failedRow[vmafIdx] == "", "failed metric cell must be empty, got = %q", failedRow[vmafIdx])
	it.Should(t, completedRow[statusIdx] == "completed", "completed marker: got = %q", completedRow[statusIdx])
	it.Should(t, completedRow[vmafIdx] != "" && completedRow[vmafIdx] != "0",
		"completed metric should be measured, got = %q", completedRow[vmafIdx])

	// Fix the plan so scheme_a can succeed, then resume into the same
	// directory. The completed entry must not be re-encoded.
	goodPlan := fixMultiEntryPlan(t, "")
	err = runOffline(t, goodPlan, outDir, conf)
	it.Must(t, err == nil, "resumed run should succeed: got = %v", err)

	state = loadTestState(t, outDir)
	for _, e := range state.Entries {
		it.Should(t, e.Status == batch.StatusCompleted,
			"entry %s should be completed after resume, got = %s", e.Name, e.Status)
	}
	// The compressed artifact of the untouched entry must carry its original
	// timestamp, proving it was not re-encoded.
	completedArtifact := completed.CompressedFile
	infoBefore, err := os.Stat(completedArtifact)
	it.Must(t, err == nil, "stat completed artifact: %v", err)
	// Re-run once more: nothing is pending, so the report is simply rebuilt.
	err = runOffline(t, goodPlan, outDir, conf)
	it.Must(t, err == nil, "idempotent resume should succeed: got = %v", err)
	infoAfter, err := os.Stat(completedArtifact)
	it.Must(t, err == nil, "stat completed artifact: %v", err)
	it.Should(t, infoBefore.ModTime().Equal(infoAfter.ModTime()),
		"completed entry artifact must not be rewritten on resume")
}

// A missing VMAF result file fails the metric stage (not encoding); on
// resume the encoding artifact is kept and only the metric calculation is
// redone.
func Test_RunApp_Batch_MissingMetricFileThenResume(t *testing.T) {
	installFakeTools(t, fakeToolEnv{SkipVMAFResult: true})
	conf := fakeToolsConfig(t)
	plan := fixMultiEntryPlan(t, "")
	outDir := path.Join(t.TempDir(), "out")

	err := runOffline(t, plan, outDir, conf)
	it.Must(t, err != nil, "run with missing metric files should fail")

	state := loadTestState(t, outDir)
	for _, e := range state.Entries {
		it.Should(t, e.Status == batch.StatusFailed,
			"entry %s should be failed, got = %s", e.Name, e.Status)
		// Encoding still produced the compressed artifact.
		it.Should(t, testutilFileExists(e.CompressedFile),
			"compressed artifact should exist for %s", e.Name)
		it.Should(t, !testutilFileExists(e.CompressedFile[:len(e.CompressedFile)-len(filepath.Ext(e.CompressedFile))]+"_vqm.json"),
			"VQM result file should be missing for %s", e.Name)
	}

	// Switch the fake ffmpeg back to writing result files and resume.
	t.Setenv("EASE_FAKE_FFMPEG_SKIP_RESULT", "")
	err = runOffline(t, plan, outDir, conf)
	it.Must(t, err == nil, "resumed run should succeed: got = %v", err)

	state = loadTestState(t, outDir)
	for _, e := range state.Entries {
		it.Should(t, e.Status == batch.StatusCompleted,
			"entry %s should be completed after resume, got = %s", e.Name, e.Status)
		it.Should(t, testutilFileExists(e.VQMResultFile),
			"VQM result file should now exist for %s", e.Name)
	}
}

// A non-empty directory without a batch state is still rejected, preserving
// the original safety rule.
func Test_RunApp_Batch_RejectsForeignNonEmptyDir(t *testing.T) {
	installFakeTools(t, fakeToolEnv{})
	conf := fakeToolsConfig(t)
	plan := fixMultiEntryPlan(t, "")

	outDir := t.TempDir()
	it.Must(t, os.WriteFile(path.Join(outDir, "unrelated.txt"), []byte("x"), 0o644) == nil,
		"seed unrelated file")

	err := runOffline(t, plan, outDir, conf)
	var appErr *AppError
	it.Must(t, errors.As(err, &appErr), "want AppError, got = %v", err)
	it.Should(t, appErr.ExitCode() == 1, "want exit code 1, got = %d", appErr.ExitCode())
	it.Should(t, strings.Contains(err.Error(), "non-empty out dir"),
		"got = %v, want non-empty out dir message", err)
	it.Should(t, !batch.HasState(outDir), "no batch state must be created on rejection")
}

// An entry persisted in an in-progress status is redone on resume and can
// never be mistaken for completed. This simulates a process killed while
// encoding or while calculating metrics.
func Test_RunApp_Batch_InterruptedEntriesAreRedone(t *testing.T) {
	installFakeTools(t, fakeToolEnv{})
	conf := fakeToolsConfig(t)
	plan := fixMultiEntryPlan(t, "")
	outDir := path.Join(t.TempDir(), "out")

	// First, create a real batch state by running once successfully, then
	// corrupt two entries into the in-progress statuses as if the process
	// had been killed mid-stage.
	err := runOffline(t, plan, outDir, conf)
	it.Must(t, err == nil, "seed run should succeed: got = %v", err)

	state := loadTestState(t, outDir)
	measuringRec := state.Entries[1].Record
	// Killed while encoding: no metrics and no usable record, the whole
	// entry must be redone.
	state.Entries[0].Status = batch.StatusEncoding
	state.Entries[0].Record = metric.Record{}
	// Killed while measuring: encoding already finished, so the encoding
	// statistics survive but VQ metrics must be (re)calculated.
	state.Entries[1].Status = batch.StatusMeasuring
	state.Entries[1].Record = metric.Record{
		Name:           measuringRec.Name,
		SourceFile:     measuringRec.SourceFile,
		CompressedFile: measuringRec.CompressedFile,
		Cmd:            measuringRec.Cmd,
		// Encoding-stage statistics that must survive the resume.
		Stime:   measuringRec.Stime,
		Utime:   measuringRec.Utime,
		Elapsed: measuringRec.Elapsed,
	}
	it.Must(t, state.Save() == nil, "persisting interrupted state")

	// Reinstall call logging to observe re-execution.
	callLog := path.Join(t.TempDir(), "ffmpeg-calls.log")
	t.Setenv("EASE_FAKE_FFMPEG_CALLS", callLog)

	err = runOffline(t, plan, outDir, conf)
	it.Must(t, err == nil, "resume after interruption should succeed: got = %v", err)

	state = loadTestState(t, outDir)
	for _, e := range state.Entries {
		it.Should(t, e.Status == batch.StatusCompleted,
			"interrupted entry %s must be redone to completed, got = %s", e.Name, e.Status)
		it.Should(t, e.Record.VMAFMean != 0, "interrupted entry must get fresh metrics, %s", e.Name)
	}
	calls, rErr := os.ReadFile(callLog)
	it.Must(t, rErr == nil, "reading ffmpeg call log: %v", rErr)
	// Every interrupted entry triggered at least one ffmpeg invocation.
	it.Should(t, strings.Count(string(calls), "libvmaf") >= 2,
		"both interrupted entries must redo metric calculation:\n%s", calls)
}

// Two run processes targeting the same directory cannot work concurrently:
// the second one must fail with a non-zero exit before doing any work and
// must not damage the first process's state.
func Test_RunApp_Batch_ConcurrentProcessesAreExclusive(t *testing.T) {
	installFakeTools(t, fakeToolEnv{})

	// Hold the batch lock from this test process to simulate a run already
	// in progress.
	outDir := path.Join(t.TempDir(), "out")
	it.Must(t, os.MkdirAll(outDir, 0o755) == nil, "create out dir")
	held, err := batch.AcquireLock(outDir)
	it.Must(t, err == nil, "acquiring first lock: %v", err)
	defer func() { _ = held.Unlock() }()

	conf := fakeToolsConfig(t)
	plan := fixMultiEntryPlan(t, "")
	startEntries, _ := os.ReadDir(outDir)

	gotErr := runOffline(t, plan, outDir, conf)
	var appErr *AppError
	it.Must(t, errors.As(gotErr, &appErr), "want AppError, got = %v", gotErr)
	it.Should(t, appErr.ExitCode() == 1, "want exit code 1, got = %d", appErr.ExitCode())
	it.Should(t, strings.Contains(gotErr.Error(), "already working on batch"),
		"got = %v, want understandable lock message", gotErr)

	// The rejected process must not have created batch state or artifacts.
	it.Should(t, !batch.HasState(outDir), "rejected process must not create state")
	endEntries, _ := os.ReadDir(outDir)
	it.Should(t, len(endEntries) == len(startEntries),
		"rejected process must not modify the directory: before=%d after=%d",
		len(startEntries), len(endEntries))

	// Releasing the lock allows a subsequent run to proceed normally.
	it.Must(t, held.Unlock() == nil, "releasing first lock")
	err = runOffline(t, plan, outDir, conf)
	it.Must(t, err == nil, "run after lock release should succeed: got = %v", err)
}

// A stale lock left by a dead process (here the lock file exists but is not
// locked) does not block a new run.
func Test_RunApp_Batch_StaleLockFileDoesNotBlock(t *testing.T) {
	installFakeTools(t, fakeToolEnv{})
	conf := fakeToolsConfig(t)
	plan := fixMultiEntryPlan(t, "")
	outDir := path.Join(t.TempDir(), "out")

	// Simulate a leftover, unlocked lock file.
	it.Must(t, os.MkdirAll(path.Join(outDir, batch.StateDirName), 0o755) == nil, "create state dir")
	lockPath := batch.LockFilePath(outDir)
	it.Must(t, os.WriteFile(lockPath, []byte("pid=dead\n"), 0o644) == nil, "write stale lock")

	err := runOffline(t, plan, outDir, conf)
	it.Must(t, err == nil, "run with stale unlocked lock file should succeed: got = %v", err)
	state := loadTestState(t, outDir)
	for _, e := range state.Entries {
		it.Should(t, e.Status == batch.StatusCompleted, "entry %s should complete", e.Name)
	}
}

// Direct unit test of the cross-process lock primitives.
func Test_SafeLock_MutualExclusion(t *testing.T) {
	dir := t.TempDir()
	lockPath := path.Join(dir, "test.lock")

	first, err := safelock.Acquire(lockPath)
	it.Must(t, err == nil, "first acquire: %v", err)

	_, err = safelock.Acquire(lockPath)
	it.Must(t, errors.Is(err, safelock.ErrLocked), "second acquire should fail with ErrLocked, got = %v", err)

	it.Must(t, first.Unlock() == nil, "unlock: %v", err)

	second, err := safelock.Acquire(lockPath)
	it.Must(t, err == nil, "acquire after unlock: %v", err)
	it.Must(t, second.Unlock() == nil, "second unlock: %v", err)

	// Lock file is removed on clean release.
	it.Should(t, !testutilFileExists(lockPath), "lock file should be removed after unlock")
}

// helpers -----------------------------------------------------------------

func indexOf(t *testing.T, header []string, name string) int {
	t.Helper()
	for i, h := range header {
		if h == name {
			return i
		}
	}
	t.Fatalf("column %q not found in header %v", name, header)
	return -1
}

func readCSV(t *testing.T, p string) [][]string {
	t.Helper()
	fd, err := os.Open(p)
	it.Must(t, err == nil, "opening %s: %v", p, err)
	defer fd.Close()
	rows, err := csv.NewReader(fd).ReadAll()
	it.Must(t, err == nil, "reading %s: %v", p, err)
	return rows
}

func testutilFileExists(p string) bool {
	info, err := os.Lstat(p)
	if err != nil {
		return false
	}
	return !info.IsDir()
}
