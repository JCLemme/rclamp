// txpump.h — serialized beacon transmitter with a windowed, tx-done-gated pump.
//
// A single task (pinned off the wifi core) owns all esp_wifi_80211_tx calls.
// Frames submitted from the host-link task are queued and sent ASAP; when the
// queue is idle, an optional keepalive frame is re-sent at a fixed interval so
// bulbs never hit their fallback timeout.

#ifndef BASE_TXPUMP_H
#define BASE_TXPUMP_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

void txpump_start(void);

// Enqueue a prebuilt frame for immediate transmission `repeat` times.
// Returns false if the queue is full (caller reports backpressure).
bool txpump_submit(const uint8_t *frame, size_t len, uint16_t repeat);

// Set (or clear, interval_ms == 0) the idle keepalive frame. Routed through the
// pump queue so only the pump task touches keepalive state.
bool txpump_set_keepalive(const uint8_t *frame, size_t len, uint16_t interval_ms);

// Clear keepalive and drop anything queued (go idle).
bool txpump_stop(void);

void txpump_stats(uint32_t *tx_total, uint32_t *tx_err, uint32_t *tx_fail,
                  uint32_t *dropped, uint16_t *qdepth);
// Instrumentation: arrival-gap / tx-done-gap / in-flight-wait stats, us.
void txpump_gaps(uint32_t *arr_last, uint32_t *arr_min, uint32_t *arr_max, uint32_t *arr_avg,
                 uint32_t *txd_last, uint32_t *txd_min, uint32_t *txd_max, uint32_t *txd_avg,
                 uint32_t *wait_last, uint32_t *wait_max);
// Copy the ring of recent significant tx-done pauses (>= TXD_PAUSE_US), oldest
// first; *n = populated count (<= 16).
void txpump_pauses(uint32_t *out, uint32_t *n);

// Firmware-internal submit->transmit latency in microseconds (excludes host USB
// delivery and over-air time). Accumulators reset on txpump_stop().
void txpump_latency(uint32_t *last, uint32_t *min, uint32_t *max, uint32_t *avg);

#endif  // BASE_TXPUMP_H
