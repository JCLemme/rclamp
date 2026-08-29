// wire.h — 802.11 / vendor-IE constants for the beacons we transmit.
//
// These MUST match the bulb firmware (rc-bulb-firmware/main/protocol.h). The
// base station only *builds* frames; the bulb parses them. Keep in sync.

#ifndef BASE_WIRE_H
#define BASE_WIRE_H

// Vendor OUI carried in the 0xDD IE — the bulb keys on exactly these 3 bytes.
#define VENDOR_OUI_0 0x52u
#define VENDOR_OUI_1 0x43u
#define VENDOR_OUI_2 0x68u

#define IE_TAG_VENDOR 0xDDu

// 802.11 beacon fixed geometry.
#define IEEE80211_HDR_LEN   24u   // MAC header
#define BEACON_FIXED_LEN    12u   // timestamp(8) + interval(2) + capability(2)
#define IE_HDR_LEN          2u    // tag(1) + length(1)
#define VENDOR_OUI_LEN      3u

// The LightUpdatePacket the bulb expects as the IE payload (after the OUI) is
// opaque to the base station — the host supplies it verbatim. We only bound it.
// Bulb limit: 4-byte header + 11 * 6-byte entries = 70 bytes; allow headroom.
#define MAX_IE_PAYLOAD 200u

// Largest beacon we ever build.
#define MAX_BEACON_LEN (IEEE80211_HDR_LEN + BEACON_FIXED_LEN + IE_HDR_LEN + \
                        VENDOR_OUI_LEN + MAX_IE_PAYLOAD)

#endif  // BASE_WIRE_H
