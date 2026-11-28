
#include <stdio.h>
#include <stdlib.h>
#include <inttypes.h>
#include <stdint.h>
#include <string.h>
#include <libavutil/avutil.h>

#include "_cgo_export.h"

#define _GOFF_LOG_BUFFER_SIZE 1024

// Bridge handles are the integer ids we hand to FFmpeg as its `opaque`
// pointer. Converting an integer to a pointer (and back) is done here in C
// rather than in Go: cgo/checkptr (used by the race detector) rejects
// unsafe.Pointer(uintptr(...)) conversions, and a plain value round-trip
// through C keeps the handle opaque to the Go runtime.
void *goff_bridge_handle(uintptr_t id) {
  return (void *)id;
}

uintptr_t goff_bridge_id(void *handle) {
  return (uintptr_t)handle;
}

void goff_log_callback_trampoline(void *ptr, int level, const char *fmt, va_list vl) {
  if (!goff_should_send_log(level)) {
    return;
  }

  char line[_GOFF_LOG_BUFFER_SIZE];
  static int print_prefix = 1;
  vsnprintf(line, _GOFF_LOG_BUFFER_SIZE, fmt, vl);
  goff_send_log_to_go((uintptr_t)(ptr), level, line, print_prefix);
}

int goff_reader_read_packet_trampoline(void *opaque, uint8_t *buf, int buf_size) {
  return goff_reader_read_packet(goff_bridge_id(opaque), buf, buf_size);
}

int64_t goff_reader_seek_trampoline(void *opaque, int64_t offset, int whence) {
  return goff_reader_seek(goff_bridge_id(opaque), offset, whence);
}

int goff_writer_write_packet_trampoline(void *opaque, uint8_t *buf, int buf_size) {
  return goff_writer_write_packet(goff_bridge_id(opaque), buf, buf_size);
}

int64_t goff_writer_seek_trampoline(void *opaque, int64_t offset, int whence) {
  return goff_writer_seek(goff_bridge_id(opaque), offset, whence);
}

