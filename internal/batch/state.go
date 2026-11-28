// Copyright ©2026 Evolution. All rights reserved.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.

// Package batch implements resumable batch state for the "ease run"
// sub-command.
//
// A batch is the unit of work defined by an encoding plan: every combination
// of a source (mezzanine) file and an encoding scheme is one batch entry.
// The batch state is persisted as a JSON document inside the output
// directory and records, for every entry, its encoding artifacts, metric
// result file and completion status.
//
// A persisted state makes a run resumable: a subsequent invocation pointing
// at the same output directory loads the state and only re-executes entries
// that never completed. Entries are persisted as "in progress" before the
// corresponding work starts, so a process that is interrupted during
// encoding or metric calculation can never leave an entry marked as
// completed - such an entry is simply redone on the next run.
package batch

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/evolution-gaming/ease/internal/metric"
	"github.com/evolution-gaming/ease/internal/safelock"
)

// StateDirName is the name of the directory, inside the output directory,
// that holds ease's own batch bookkeeping files.
const StateDirName = ".ease"

// StateFileName is the JSON file with the persisted batch state.
const StateFileName = "batch_state.json"

// LockFileName is the cross-process lock file guarding the batch.
const LockFileName = "batch.lock"

// StateVersion is the schema version of the persisted state.
const StateVersion = 1

// EntryStatus is the lifecycle status of a single batch entry.
type EntryStatus string

const (
	// StatusPending means the entry has not been processed yet.
	StatusPending EntryStatus = "pending"
	// StatusEncoding means encoding of this entry is in progress. A process
	// interrupted in this state leaves the entry here, so a resumed run
	// re-encodes it.
	StatusEncoding EntryStatus = "encoding"
	// StatusMeasuring means encoding succeeded and VQM metric calculation is
	// in progress. A process interrupted in this state leaves the entry
	// here, so a resumed run redos the metric calculation.
	StatusMeasuring EntryStatus = "measuring"
	// StatusCompleted means both encoding and metric calculation finished
	// successfully. Completed entries are never redone.
	StatusCompleted EntryStatus = "completed"
	// StatusFailed means the last attempt at this entry failed. The entry
	// stays in the report with an explicit failure marker and is retried on
	// the next run.
	StatusFailed EntryStatus = "failed"
)

// IsTerminal reports whether the status is one of the statuses a run ends
// an entry in.
func (s EntryStatus) IsTerminal() bool {
	return s == StatusCompleted || s == StatusFailed
}

// Entry describes a single "source file x encoding scheme" work item.
type Entry struct {
	// Key uniquely identifies an entry within the batch. It is derived from
	// the encoded output file path, which itself is derived from the source
	// file name and scheme name.
	Key string `json:"key"`
	// Name is the encoding scheme name.
	Name string `json:"name"`
	// SourceFile is the uncompressed source (mezzanine) video file.
	SourceFile string `json:"source_file"`
	// CompressedFile is the encoding output artifact.
	CompressedFile string `json:"compressed_file"`
	// OutputFile captures encoder stdout/stderr output.
	OutputFile string `json:"output_file"`
	// LogFile is an optional encoder log file.
	LogFile string `json:"log_file"`
	// Cmd is the fully expanded encoder command line.
	Cmd string `json:"cmd"`
	// VQMResultFile is the libvmaf JSON result file.
	VQMResultFile string `json:"vqm_result_file,omitempty"`
	// Status is the current lifecycle status.
	Status EntryStatus `json:"status"`
	// FailureReason holds the last failure message when Status is failed.
	FailureReason string `json:"failure_reason,omitempty"`
	// Attempts counts how many times the entry was (re-)executed.
	Attempts int `json:"attempts"`
	// Record holds all measured metrics once the entry completed. It is
	// embedded so the CSV report can be regenerated from the state alone.
	Record metric.Record `json:"record"`
	// UpdatedAt is the last time the entry was persisted.
	UpdatedAt time.Time `json:"updated_at"`
}

// State is the persisted batch state.
type State struct {
	// Version is the state schema version.
	Version int `json:"version"`
	// PlanPath is the encoding plan file used for the batch.
	PlanPath string `json:"plan_path"`
	// OutDir is the absolute output directory of the batch.
	OutDir string `json:"out_dir"`
	// CreatedAt is when the batch was first created.
	CreatedAt time.Time `json:"created_at"`
	// UpdatedAt is the last time the state was persisted.
	UpdatedAt time.Time `json:"updated_at"`
	// Entries is the full list of batch entries, kept in plan order.
	Entries []*Entry `json:"entries"`

	// stateFile is the on-disk location; not persisted.
	stateFile string `json:"-"`
}

// ErrNoState is returned by Load when the output directory does not contain
// a batch state written by this tool.
var ErrNoState = errors.New("no ease batch state found in output directory")

// StateFilePath returns the expected state file path inside an output
// directory.
func StateFilePath(outDir string) string {
	return filepath.Join(outDir, StateDirName, StateFileName)
}

// LockFilePath returns the expected lock file path inside an output
// directory.
func LockFilePath(outDir string) string {
	return filepath.Join(outDir, StateDirName, LockFileName)
}

// HasState reports whether outDir contains a batch state written by this
// tool.
func HasState(outDir string) bool {
	_, err := os.Stat(StateFilePath(outDir))
	return err == nil
}

// Load reads and validates the batch state from outDir.
//
// ErrNoState is returned when no state file exists.
func Load(outDir string) (*State, error) {
	stateFile := StateFilePath(outDir)
	b, err := os.ReadFile(stateFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNoState
		}
		return nil, fmt.Errorf("batch: reading state file: %w", err)
	}

	s := &State{}
	if err := json.Unmarshal(b, s); err != nil {
		return nil, fmt.Errorf("batch: parsing state file: %w", err)
	}
	if s.Version != StateVersion {
		return nil, fmt.Errorf("batch: unsupported state version %d, want %d", s.Version, StateVersion)
	}
	s.stateFile = stateFile
	return s, nil
}

// New creates a fresh batch state for the given plan commands and output
// directory. Nothing is written to disk until Save is called.
func New(planPath, outDir string, now time.Time, cmds []EntryCommand) *State {
	s := &State{
		Version:   StateVersion,
		PlanPath:  planPath,
		OutDir:    outDir,
		CreatedAt: now,
		UpdatedAt: now,
		Entries:   make([]*Entry, 0, len(cmds)),
		stateFile: StateFilePath(outDir),
	}
	for _, c := range cmds {
		s.Entries = append(s.Entries, &Entry{
			Key:            c.CompressedFile,
			Name:           c.Name,
			SourceFile:     c.SourceFile,
			CompressedFile: c.CompressedFile,
			OutputFile:     c.OutputFile,
			LogFile:        c.LogFile,
			Cmd:            c.Cmd,
			Status:         StatusPending,
			UpdatedAt:      now,
		})
	}
	return s
}

// EntryCommand is the minimal command description needed to create a batch
// entry. It mirrors the fields of encoding.EncoderCmd that define the work
// item and its artifacts.
type EntryCommand struct {
	Name           string
	SourceFile     string
	CompressedFile string
	OutputFile     string
	LogFile        string
	Cmd            string
}

// EntryByKey returns the entry with the given key, or nil when absent.
func (s *State) EntryByKey(key string) *Entry {
	for _, e := range s.Entries {
		if e.Key == key {
			return e
		}
	}
	return nil
}

// Reconcile aligns the persisted state with the commands of the current
// plan:
//
//   - entries are (re)ordered to match the plan;
//   - plan entries missing from the state are added as pending;
//   - entries no longer present in the plan are dropped from the state. The
//     plan is the single source of truth of what belongs to the batch, so a
//     stale entry (including one that previously failed and was since
//     removed from the plan) must not keep failing resumed runs. Artifacts
//     already written to disk are left untouched.
func (s *State) Reconcile(now time.Time, cmds []EntryCommand) {
	byKey := make(map[string]*Entry, len(s.Entries))
	for _, e := range s.Entries {
		byKey[e.Key] = e
	}

	merged := make([]*Entry, 0, len(cmds))
	for _, c := range cmds {
		if e, ok := byKey[c.CompressedFile]; ok {
			// Refresh artifact paths from the current plan in case the plan
			// file was regenerated with identical keys.
			e.Name = c.Name
			e.SourceFile = c.SourceFile
			e.CompressedFile = c.CompressedFile
			e.OutputFile = c.OutputFile
			e.LogFile = c.LogFile
			e.Cmd = c.Cmd
			merged = append(merged, e)
			continue
		}
		merged = append(merged, &Entry{
			Key:            c.CompressedFile,
			Name:           c.Name,
			SourceFile:     c.SourceFile,
			CompressedFile: c.CompressedFile,
			OutputFile:     c.OutputFile,
			LogFile:        c.LogFile,
			Cmd:            c.Cmd,
			Status:         StatusPending,
			UpdatedAt:      now,
		})
	}
	s.Entries = merged
}

// PendingEntries returns entries that must be (re-)executed: anything that
// did not reach the completed status.
func (s *State) PendingEntries() []*Entry {
	var out []*Entry
	for _, e := range s.Entries {
		if e.Status != StatusCompleted {
			out = append(out, e)
		}
	}
	return out
}

// FailedEntries returns entries that ended in the failed status.
func (s *State) FailedEntries() []*Entry {
	var out []*Entry
	for _, e := range s.Entries {
		if e.Status == StatusFailed {
			out = append(out, e)
		}
	}
	return out
}

// MarkEncoding transitions an entry to the encoding status and persists the
// state before encoding work starts.
func (s *State) MarkEncoding(e *Entry, now time.Time) error {
	e.Status = StatusEncoding
	e.FailureReason = ""
	e.Attempts++
	e.UpdatedAt = now
	return s.Save()
}

// MarkMeasuring transitions an entry to the measuring status and persists
// the state before metric calculation starts.
func (s *State) MarkMeasuring(e *Entry, now time.Time) error {
	e.Status = StatusMeasuring
	e.UpdatedAt = now
	return s.Save()
}

// MarkCompleted stores the measured record, marks the entry completed and
// persists the state.
func (s *State) MarkCompleted(e *Entry, rec metric.Record, now time.Time) error {
	e.Status = StatusCompleted
	e.FailureReason = ""
	e.Record = rec
	e.VQMResultFile = rec.VQMResultFile
	e.UpdatedAt = now
	return s.Save()
}

// MarkFailed records the failure reason, marks the entry failed and
// persists the state. The entry is never marked completed, so a resumed run
// will redo it.
func (s *State) MarkFailed(e *Entry, reason error, now time.Time) error {
	e.Status = StatusFailed
	if reason != nil {
		e.FailureReason = reason.Error()
	}
	e.UpdatedAt = now
	return s.Save()
}

// Save atomically persists the state: the JSON document is written to a
// temporary file in the same directory and then renamed over the previous
// state file, so readers never observe a partially written document.
func (s *State) Save() error {
	now := time.Now()
	s.UpdatedAt = now
	if s.stateFile == "" {
		s.stateFile = StateFilePath(s.OutDir)
	}
	if err := os.MkdirAll(filepath.Dir(s.stateFile), os.FileMode(0o775)); err != nil {
		return fmt.Errorf("batch: creating state directory: %w", err)
	}

	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("batch: marshaling state: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.stateFile), ".batch_state-*.tmp")
	if err != nil {
		return fmt.Errorf("batch: creating temporary state file: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("batch: writing state file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("batch: syncing state file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("batch: closing state file: %w", err)
	}
	if err := os.Rename(tmpName, s.stateFile); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("batch: replacing state file: %w", err)
	}
	return nil
}

// AcquireLock acquires the exclusive batch lock for the output directory.
//
// Only one process can hold the lock at a time. A second process receives
// safelock.ErrLocked and must terminate before doing any work.
func AcquireLock(outDir string) (*safelock.FileLock, error) {
	return safelock.Acquire(LockFilePath(outDir))
}
