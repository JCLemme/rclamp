// beacon.h — build an 802.11 beacon carrying our vendor IE.

#ifndef BASE_BEACON_H
#define BASE_BEACON_H

#include <stddef.h>
#include <stdint.h>

// Build a beacon into `out` (must be >= MAX_BEACON_LEN): MAC header + beacon
// fixed params + a single vendor-specific IE (OUI 52 43 68) whose payload is
// `ie_payload` (the LightUpdatePacket, opaque here). Returns the total frame
// length, or 0 if payload_len exceeds MAX_IE_PAYLOAD.
//
// The result is the whole frame minus FCS — exactly what esp_wifi_80211_tx wants.
size_t beacon_build(uint8_t *out, const uint8_t *ie_payload, size_t payload_len);

#endif  // BASE_BEACON_H
