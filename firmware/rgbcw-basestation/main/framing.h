// framing.h — CRC16-CCITT and COBS for the host-link message framing.

#ifndef BASE_FRAMING_H
#define BASE_FRAMING_H

#include <stddef.h>
#include <stdint.h>

// CRC16-CCITT (poly 0x1021, init 0xFFFF), no final xor. Used over [type|payload].
uint16_t crc16_ccitt(const uint8_t *data, size_t len);

// COBS encode `len` bytes from `in` into `out`. Does NOT append the 0x00
// delimiter (caller does). `out` must hold at least cobs_max_encoded(len) bytes.
// Returns encoded length.
size_t cobs_encode(const uint8_t *in, size_t len, uint8_t *out);

// COBS decode `len` bytes (a single frame, WITHOUT the trailing 0x00) from `in`
// into `out`. Returns decoded length, or 0 on malformed input.
size_t cobs_decode(const uint8_t *in, size_t len, uint8_t *out, size_t out_cap);

static inline size_t cobs_max_encoded(size_t len) { return len + len / 254 + 1; }

#endif  // BASE_FRAMING_H
