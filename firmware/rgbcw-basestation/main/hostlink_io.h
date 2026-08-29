// hostlink_io.h — byte transport for the host link (UART bridge or native USB).
//
// The framed command protocol in hostlink.c is transport-agnostic; this is the
// only file that knows how bytes physically get in and out. Select the backend
// with HOSTLINK_TRANSPORT in config.h.

#ifndef BASE_HOSTLINK_IO_H
#define BASE_HOSTLINK_IO_H

#include <stddef.h>
#include <stdint.h>

void hostlink_io_init(void);

// Block until at least one byte is available, then drain whatever else is
// already buffered (up to maxlen). Returns bytes read (>0), or 0 on error.
// Reading this way keeps command latency at byte-arrival time.
int hostlink_io_read(uint8_t *buf, size_t maxlen);

void hostlink_io_write(const uint8_t *buf, size_t len);

#endif  // BASE_HOSTLINK_IO_H
