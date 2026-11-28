// Package colorlog is a minimal, dependency-free local shim of
// github.com/dualface/go-cli-colorlog used so the project builds and tests
// run in an offline environment (the upstream module is not reachable from
// the module proxy here). It keeps the same Printf-style entry points the
// codebase relies on and routes them to the standard library logger.
package colorlog

import "log"

func PrintInfo(format string, a ...interface{}) {
	log.Printf("[INFO] "+format, a...)
}

func PrintWarn(format string, a ...interface{}) {
	log.Printf("[WARN] "+format, a...)
}

func PrintError(format string, a ...interface{}) {
	log.Printf("[ERROR] "+format, a...)
}

func PrintFatal(format string, a ...interface{}) {
	log.Fatalf("[FATAL] "+format, a...)
}
