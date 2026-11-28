package goff

// This file exposes the C trampolines to the package's white-box tests.
//
// cgo is not permitted in _test.go files, but the tests need to drive the
// exact production entrypoints — the goff.c trampolines — rather than calling
// the exported Go functions directly. These thin wrappers do that.

/*
#include <stdint.h>
void *goff_bridge_handle(uintptr_t id);
int goff_reader_read_packet_trampoline(void *opaque, uint8_t *buf, int buf_size);
int64_t goff_reader_seek_trampoline(void *opaque, int64_t offset, int whence);
int goff_writer_write_packet_trampoline(void *opaque, uint8_t *buf, int buf_size);
int64_t goff_writer_seek_trampoline(void *opaque, int64_t offset, int whence);
*/
import "C"

import "unsafe"

// invokeReaderRead calls goff_reader_read_packet_trampoline, i.e. it goes
// through the same C -> Go transition FFmpeg uses for reads.
func invokeReaderRead(id uintptr, buf unsafe.Pointer, size int) int {
	return int(C.goff_reader_read_packet_trampoline(
		C.goff_bridge_handle(C.uintptr_t(id)),
		(*C.uint8_t)(buf),
		C.int(size),
	))
}

// invokeReaderSeek calls goff_reader_seek_trampoline.
func invokeReaderSeek(id uintptr, offset int64, whence int) int64 {
	return int64(C.goff_reader_seek_trampoline(
		C.goff_bridge_handle(C.uintptr_t(id)),
		C.int64_t(offset),
		C.int(whence),
	))
}

// invokeWriterWrite calls goff_writer_write_packet_trampoline.
func invokeWriterWrite(id uintptr, buf unsafe.Pointer, size int) int {
	return int(C.goff_writer_write_packet_trampoline(
		C.goff_bridge_handle(C.uintptr_t(id)),
		(*C.uint8_t)(buf),
		C.int(size),
	))
}

// invokeWriterSeek calls goff_writer_seek_trampoline.
func invokeWriterSeek(id uintptr, offset int64, whence int) int64 {
	return int64(C.goff_writer_seek_trampoline(
		C.goff_bridge_handle(C.uintptr_t(id)),
		C.int64_t(offset),
		C.int(whence),
	))
}
