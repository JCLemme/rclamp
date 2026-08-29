// protocol_cmd.h — host <-> base-station command/event wire protocol.
//
// Transport: each logical message is  [type:u8][payload...][crc16:u16(LE)]
// with CRC16-CCITT over type+payload, then COBS-encoded and terminated by a
// single 0x00 byte. COBS makes the stream self-delimiting and resynchronising.
//
// This header is the source of truth; host/basestation.py mirrors these codes.

#ifndef BASE_PROTOCOL_CMD_H
#define BASE_PROTOCOL_CMD_H

// ---- host -> device commands ----
#define CMD_PING          0x01u   // (no payload)
#define CMD_SET_CHANNEL   0x02u   // u8 channel (1..14)
#define CMD_SET_RATE      0x03u   // u8 wifi_phy_rate_t code (e.g. 0x0B = 6M)
#define CMD_SET_BW        0x04u   // u8 bandwidth: 1 = HT20, 2 = HT40
#define CMD_SET_TXPOWER   0x05u   // u8 max tx power in 0.25 dBm units (8..84)
#define CMD_SEND          0x06u   // u16 repeat (LE), then IE payload (LightUpdatePacket)
#define CMD_SET_KEEPALIVE 0x07u   // u16 interval_ms (LE), then IE payload; interval 0 clears
#define CMD_GET_STATUS    0x08u   // (no payload)
#define CMD_STOP          0x09u   // clear keepalive + drain queue (go idle)
#define CMD_SET_IDENTITY  0x0Au   // ASCII name (<= 31 bytes); persisted to NVS
#define CMD_SCAN          0x0Bu   // u8 chan_start, u8 chan_end, u16 dwell_ms (LE); reply = EVT_SCAN x N + EVT_ACK

// Channel / rate / tx power set via the commands above are persisted to NVS and
// reloaded on boot, so a base comes back on its configured radio settings and
// keeps its identity across reboots / USB re-enumeration.

// ---- device -> host events ----
#define EVT_PONG          0x81u   // u16 fw_version, u8 proto_version, u8 max_ie_payload, then ASCII identity name
#define EVT_ACK           0x82u   // u8 echoed cmd type
#define EVT_ERR           0x83u   // u8 error code, u8 echoed cmd type
#define EVT_STATUS        0x84u   // see hostlink.c (channel, rate, qdepth, counters)
#define EVT_LOG           0x85u   // ascii text (diagnostics)
#define EVT_SCAN          0x86u   // u8 ch, u8 settable, u32 frames, u32 bytes, u32 airtime_us, i16 rssi_avg/max, u8 ap_count (LE)

// ---- error codes (EVT_ERR) ----
#define ERR_BAD_CRC       0x01u
#define ERR_UNKNOWN_CMD   0x02u
#define ERR_BAD_ARG       0x03u
#define ERR_TOO_LONG      0x04u
#define ERR_QUEUE_FULL    0x05u
#define ERR_RADIO         0x06u

#define BASE_PROTO_VERSION 0x01u
#define BASE_FW_VERSION    0x0001u

#endif  // BASE_PROTOCOL_CMD_H
