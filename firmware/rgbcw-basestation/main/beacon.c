// beacon.c — inverse of the bulb's protocol.c parser: LightUpdatePacket -> frame.

#include "beacon.h"

#include <string.h>

#include "wire.h"
#include "config.h"

size_t beacon_build(uint8_t *out, const uint8_t *ie_payload, size_t payload_len) {
    if (payload_len > MAX_IE_PAYLOAD) return 0;

    const uint8_t bssid[6] = BASE_BSSID;
    size_t i = 0;

    // ---- MAC header (24 bytes) ----
    out[i++] = 0x80;  out[i++] = 0x00;            // frame control: beacon (mgmt subtype 8)
    out[i++] = 0x00;  out[i++] = 0x00;            // duration
    memset(&out[i], 0xFF, 6); i += 6;             // addr1 = broadcast
    memcpy(&out[i], bssid, 6); i += 6;            // addr2 = BSSID
    memcpy(&out[i], bssid, 6); i += 6;            // addr3 = BSSID
    out[i++] = 0x00;  out[i++] = 0x00;            // seq/frag (driver overwrites, en_sys_seq)

    // ---- beacon fixed params (12 bytes) ----
    memset(&out[i], 0x00, 8); i += 8;             // timestamp
    out[i++] = 0x64;  out[i++] = 0x00;            // beacon interval (100 TU)
    out[i++] = 0x01;  out[i++] = 0x00;            // capability info

    // ---- vendor-specific IE — the ONLY IE, as the bulb requires ----
    out[i++] = IE_TAG_VENDOR;
    out[i++] = (uint8_t)(VENDOR_OUI_LEN + payload_len);   // IE data length
    out[i++] = VENDOR_OUI_0;
    out[i++] = VENDOR_OUI_1;
    out[i++] = VENDOR_OUI_2;
    memcpy(&out[i], ie_payload, payload_len); i += payload_len;

    return i;
}
