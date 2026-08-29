// framing.c — CRC16-CCITT + COBS (see framing.h).

#include "framing.h"

uint16_t crc16_ccitt(const uint8_t *data, size_t len) {
    uint16_t crc = 0xFFFF;
    for (size_t i = 0; i < len; i++) {
        crc ^= (uint16_t)data[i] << 8;
        for (int b = 0; b < 8; b++) {
            crc = (crc & 0x8000) ? (uint16_t)((crc << 1) ^ 0x1021) : (uint16_t)(crc << 1);
        }
    }
    return crc;
}

size_t cobs_encode(const uint8_t *in, size_t len, uint8_t *out) {
    size_t out_i = 0;
    size_t code_i = out_i++;   // reserve slot for the first code byte
    uint8_t code = 1;
    for (size_t i = 0; i < len; i++) {
        if (in[i] == 0) {
            out[code_i] = code;
            code_i = out_i++;
            code = 1;
        } else {
            out[out_i++] = in[i];
            code++;
            if (code == 0xFF) {       // block full; emit code, start a new block
                out[code_i] = code;
                code_i = out_i++;
                code = 1;
            }
        }
    }
    out[code_i] = code;
    return out_i;
}

size_t cobs_decode(const uint8_t *in, size_t len, uint8_t *out, size_t out_cap) {
    size_t in_i = 0, out_i = 0;
    while (in_i < len) {
        uint8_t code = in[in_i++];
        if (code == 0) return 0;                       // unexpected delimiter inside frame
        for (uint8_t k = 1; k < code; k++) {
            if (in_i >= len || out_i >= out_cap) return 0;
            out[out_i++] = in[in_i++];
        }
        if (code != 0xFF && in_i < len) {              // implicit zero between blocks
            if (out_i >= out_cap) return 0;
            out[out_i++] = 0;
        }
    }
    return out_i;
}
