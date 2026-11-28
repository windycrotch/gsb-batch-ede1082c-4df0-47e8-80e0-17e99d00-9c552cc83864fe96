// Copyright ©2026 Evolution. All rights reserved.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.

package batch

import (
	"os"
	"path"
	"testing"
	"time"

	"github.com/evolution-gaming/ease/internal/it"
	"github.com/evolution-gaming/ease/internal/metric"
)

func sampleCommands() []EntryCommand {
	return []EntryCommand{
		{
			Name:           "s1",
			SourceFile:     "src.mp4",
			CompressedFile: path.Join("out", "src_s1.mp4"),
			OutputFile:     path.Join("out", "src_s1.out"),
			LogFile:        path.Join("out", "src_s1.log"),
			Cmd:            "cp src.mp4 out/src_s1.mp4",
		},
		{
			Name:           "s2",
			SourceFile:     "src.mp4",
			CompressedFile: path.Join("out", "src_s2.mp4"),
			OutputFile:     path.Join("out", "src_s2.out"),
			LogFile:        path.Join("out", "src_s2.log"),
			Cmd:            "cp src.mp4 out/src_s2.mp4",
		},
	}
}

func Test_State_NewAndPersist(t *testing.T) {
	outDir := t.TempDir()
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	s := New("plan.json", outDir, now, sampleCommands())

	it.Must(t, len(s.Entries) == 2, "want 2 entries, got = %d", len(s.Entries))
	for _, e := range s.Entries {
		it.Should(t, e.Status == StatusPending, "new entry must be pending, got = %s", e.Status)
	}
	it.Must(t, s.Save() == nil, "save state")
	it.Should(t, HasState(outDir), "HasState should be true after save")

	loaded, err := Load(outDir)
	it.Must(t, err == nil, "load state: %v", err)
	it.Should(t, loaded.Version == StateVersion, "version mismatch")
	it.Must(t, len(loaded.Entries) == 2, "want 2 loaded entries")
	it.Should(t, loaded.Entries[0].Key == s.Entries[0].Key, "entry order/key mismatch")
}

func Test_State_LoadMissing(t *testing.T) {
	_, err := Load(t.TempDir())
	it.Should(t, err == ErrNoState, "want ErrNoState, got = %v", err)
}

func Test_State_Transitions(t *testing.T) {
	outDir := t.TempDir()
	now := time.Now()
	s := New("plan.json", outDir, now, sampleCommands())
	it.Must(t, s.Save() == nil, "save")

	e := s.Entries[0]
	it.Must(t, s.MarkEncoding(e, now) == nil, "mark encoding")
	it.Should(t, e.Attempts == 1, "attempts should increment, got = %d", e.Attempts)
	it.Should(t, e.Status == StatusEncoding, "status = %s", e.Status)

	// A reloaded state must reflect the in-progress status, never completed.
	reloaded, err := Load(outDir)
	it.Must(t, err == nil, "reload: %v", err)
	it.Should(t, reloaded.Entries[0].Status == StatusEncoding,
		"persisted status should be encoding, got = %s", reloaded.Entries[0].Status)

	it.Must(t, s.MarkMeasuring(e, now) == nil, "mark measuring")
	it.Should(t, e.Status == StatusMeasuring, "status = %s", e.Status)

	rec := metric.Record{Name: e.Name, VMAFMean: 99.5}
	it.Must(t, s.MarkCompleted(e, rec, now) == nil, "mark completed")
	it.Should(t, e.Status == StatusCompleted, "status = %s", e.Status)
	it.Should(t, e.Record.VMAFMean == 99.5, "record not stored")
	it.Should(t, len(s.PendingEntries()) == 1, "only the second entry should be pending")

	failErr := os.ErrPermission
	it.Must(t, s.MarkFailed(s.Entries[1], failErr, now) == nil, "mark failed")
	it.Should(t, s.Entries[1].Status == StatusFailed, "status = %s", s.Entries[1].Status)
	it.Should(t, s.Entries[1].FailureReason != "", "failure reason must be recorded")
	failed := s.FailedEntries()
	it.Must(t, len(failed) == 1 && failed[0].Name == "s2", "unexpected failed entries: %v", failed)
}

func Test_State_Reconcile(t *testing.T) {
	outDir := t.TempDir()
	now := time.Now()
	cmds := sampleCommands()
	s := New("plan.json", outDir, now, cmds)
	it.Must(t, s.Save() == nil, "save")

	// Complete the first entry, fail the second.
	it.Must(t, s.MarkCompleted(s.Entries[0], metric.Record{Name: "s1"}, now) == nil, "complete s1")
	it.Must(t, s.MarkFailed(s.Entries[1], os.ErrInvalid, now) == nil, "fail s2")

	// New plan drops s2, adds s3.
	newCmds := []EntryCommand{
		cmds[0],
		{
			Name:           "s3",
			SourceFile:     "src.mp4",
			CompressedFile: path.Join("out", "src_s3.mp4"),
			OutputFile:     path.Join("out", "src_s3.out"),
			Cmd:            "cp src.mp4 out/src_s3.mp4",
		},
	}
	s.Reconcile(now, newCmds)

	it.Must(t, len(s.Entries) == 2, "want 2 reconciled entries, got = %d", len(s.Entries))
	it.Should(t, s.Entries[0].Name == "s1" && s.Entries[0].Status == StatusCompleted,
		"s1 must remain completed")
	it.Should(t, s.Entries[1].Name == "s3" && s.Entries[1].Status == StatusPending,
		"new s3 must be pending, got = %s", s.Entries[1].Status)
	// The dropped, previously failed s2 must no longer fail the batch.
	it.Should(t, len(s.FailedEntries()) == 0, "dropped entry must not linger as failed")
}

func Test_State_EntryByKey(t *testing.T) {
	outDir := t.TempDir()
	s := New("plan.json", outDir, time.Now(), sampleCommands())
	it.Should(t, s.EntryByKey(s.Entries[1].Key) == s.Entries[1], "lookup by key failed")
	it.Should(t, s.EntryByKey("missing") == nil, "missing key should return nil")
}
