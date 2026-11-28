// Copyright ©2026 Evolution. All rights reserved.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.

// Small path and go-toolchain helpers used by the end-to-end batch tests.

package main

import (
	"os/exec"
	"path/filepath"
)

// repoDirOf returns the repository root given the path of a file inside it
// (this package lives at the repository root).
func repoDirOf(file string) string {
	return filepath.Dir(file)
}

// runGo runs a go sub-command in dir and returns its combined output.
func runGo(dir string, args ...string) ([]byte, error) {
	cmd := exec.Command(goBinary(), args...)
	cmd.Dir = dir
	return cmd.CombinedOutput()
}
