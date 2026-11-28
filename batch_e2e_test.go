// Copyright ©2026 Evolution. All rights reserved.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.

// End-to-end mutual exclusion test: two actual ease OS processes launched
// nearly simultaneously against the same output directory. Exactly one may
// run the batch; the other must exit non-zero with the lock message before
// touching any artifact.
package main

import (
	"os"
	"os/exec"
	"path"
	"strings"
	"sync"
	"testing"

	"github.com/evolution-gaming/ease/internal/batch"
	"github.com/evolution-gaming/ease/internal/it"
)

func Test_RunApp_Batch_TwoProcessesEndToEnd(t *testing.T) {
	installFakeTools(t, fakeToolEnv{})
	conf := fakeToolsConfig(t)
	plan := fixMultiEntryPlan(t, "")
	outDir := path.Join(t.TempDir(), "out")

	// Build the current ease binary so a separate process can be launched.
	binary := buildEaseBinary(t)

	const n = 2
	var wg sync.WaitGroup
	type procResult struct {
		err    error
		output string
	}
	results := make([]procResult, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			cmd := exec.Command(binary, "run", "-plan", plan, "-out-dir", outDir, "-conf", conf)
			out, err := cmd.CombinedOutput()
			results[idx] = procResult{err: err, output: string(out)}
		}(i)
	}
	close(start)
	wg.Wait()

	var succeeded, lockedOut int
	for _, r := range results {
		switch {
		case r.err == nil:
			succeeded++
		case strings.Contains(r.output, "already working on batch"):
			lockedOut++
		}
	}
	it.Should(t, succeeded == 1, "exactly one process should succeed: got = %d", succeeded)
	it.Should(t, lockedOut == 1, "exactly one process should be rejected by the lock: got = %d", lockedOut)

	// The winning process must have left a consistent, fully completed batch.
	state := loadTestState(t, outDir)
	for _, e := range state.Entries {
		it.Should(t, e.Status == batch.StatusCompleted,
			"entry %s should be completed, got = %s", e.Name, e.Status)
	}
	// Lock must be released after the successful run.
	_, err := os.Stat(batch.LockFilePath(outDir))
	it.Should(t, os.IsNotExist(err), "lock file should be cleaned up, stat err = %v", err)
}
