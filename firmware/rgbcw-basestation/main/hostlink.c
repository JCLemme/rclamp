// hostlink.c — framed command protocol over UART0 (the wired USB-UART bridge).
//
// Wire framing per protocol_cmd.h: [type|payload|crc16] -> COBS -> 0x00.
// All parsing/dispatch and all event emission happen on this one task, so no
// locking is needed around the UART or the emit buffer.

#include "hostlink.h"

#include <string.h>

#include "freertos/FreeRTOS.h"
#include "freertos/task.h"

#include "config.h"
#include "wire.h"
#include "protocol_cmd.h"
#include "framing.h"
#include "beacon.h"
#include "radio.h"
#include "txpump.h"
#include "hostlink_io.h"
#include "settings.h"
#include "esp_wifi.h"

#define MSG_MAX   (1u + MAX_IE_PAYLOAD + 8u)   // type + payload + crc + slack
#define ACC_MAX   (MSG_MAX + MSG_MAX / 254u + 4u)

static char s_name[SETTINGS_NAME_MAX];   // memorized identity (reported in PONG)

static inline uint16_t le16(const uint8_t *p) { return (uint16_t)(p[0] | (p[1] << 8)); }

// ---- event emission ----
static void emit(uint8_t type, const uint8_t *payload, size_t plen) {
    if (plen > MSG_MAX - 3) return;
    uint8_t msg[MSG_MAX];
    msg[0] = type;
    if (plen) memcpy(&msg[1], payload, plen);
    uint16_t crc = crc16_ccitt(msg, 1 + plen);
    msg[1 + plen] = (uint8_t)(crc & 0xFF);
    msg[2 + plen] = (uint8_t)(crc >> 8);

    uint8_t enc[ACC_MAX + 1];
    size_t elen = cobs_encode(msg, 3 + plen, enc);
    enc[elen++] = 0x00;
    hostlink_io_write(enc, elen);
}

static void ack(uint8_t cmd) { emit(EVT_ACK, &cmd, 1); }
static void nak(uint8_t code, uint8_t cmd) { uint8_t p[2] = {code, cmd}; emit(EVT_ERR, p, 2); }
static void ack_or_nak(esp_err_t e, uint8_t cmd) { if (e == ESP_OK) ack(cmd); else nak(ERR_RADIO, cmd); }

// ---- channel scan (CMD_SCAN / EVT_SCAN) ----
// Synchronous survey in the hostlink task: hop the radio through the requested
// range, sniff each channel for dwell_ms, emit one EVT_SCAN per channel, then
// return to the serving channel and ACK. The light path (txpump + wifi TX)
// keeps running; bulbs on the serving channel miss updates only while the
// radio is elsewhere. Promiscuous RX with the sniff callback is armed on the
// first scan and left on (harmless; the callback drops out immediately when no
// scan is active).
#define SCAN_CH_MIN       1u
#define SCAN_CH_MAX       14u
#define SCAN_DWELL_MIN_MS 100u
#define SCAN_DWELL_MAX_MS 5000u
#define SCAN_AP_CAP       32u

typedef struct {
    uint32_t frames, bytes, airtime_us;
    int64_t  rssi_sum;
    uint32_t rssi_n;
    int16_t  rssi_max;
    uint8_t  ap_count;
    uint8_t  ap_bssid[SCAN_AP_CAP][6];
} scan_stat_t;

static scan_stat_t s_scan;
static volatile bool s_scan_active;
static bool s_promisc_armed;

// ESP32-S3: rate (5-bit) is the non-HT index; sig_mode 0 = 11bg, 1+ = HT.
// Mirrors measure.c's airtime accounting so scan totals match the SURVEY line.
static uint32_t scan_rate_bps(const wifi_pkt_rx_ctrl_t *r) {
    static const uint32_t legacy[12] = {1, 2, 5, 11, 6, 9, 12, 18, 24, 36, 48, 54}; // Mbps
    if (!r->sig_mode) {
        uint32_t i = r->rate;
        return (i < 12 && legacy[i]) ? legacy[i] * 1000000u : 6000000u;
    }
    return 65000000u; // HT, rough
}

static void scan_sniff_cb(void *buf, wifi_promiscuous_pkt_type_t type) {
    if (!s_scan_active || !buf) return;
    if (type != WIFI_PKT_MGMT && type != WIFI_PKT_DATA) return;
    const wifi_promiscuous_pkt_t *p = (const wifi_promiscuous_pkt_t *)buf;
    const wifi_pkt_rx_ctrl_t *rc = &p->rx_ctrl;
    const uint8_t *f = p->payload;
    uint32_t len = rc->sig_len; // includes FCS; parsing only needs the header
    if (len < 24) return;

    s_scan.frames++;
    s_scan.bytes += len;
    s_scan.airtime_us += (uint32_t)((uint64_t)len * 8u * 1000000u / scan_rate_bps(rc));
    s_scan.rssi_sum += rc->rssi;
    s_scan.rssi_n++;
    if (rc->rssi > s_scan.rssi_max) s_scan.rssi_max = (int16_t)rc->rssi;

    // AP census (count only): beacon (subtype 8) / probe response (subtype 5)
    if (type != WIFI_PKT_MGMT) return;
    uint8_t sub = f[0] >> 4;
    if (sub != 8 && sub != 5) return;
    const uint8_t *bssid = f + 16; // addr3
    for (uint32_t i = 0; i < s_scan.ap_count; i++) {
        if (memcmp(s_scan.ap_bssid[i], bssid, 6) == 0) return;
    }
    if (s_scan.ap_count < SCAN_AP_CAP) {
        memcpy(s_scan.ap_bssid[s_scan.ap_count], bssid, 6);
        s_scan.ap_count++;
    }
}

static void scan_arm_promiscuous(void) {
    if (s_promisc_armed) return;
    wifi_promiscuous_filter_t filter = {
        .filter_mask = WIFI_PROMIS_FILTER_MASK_MGMT | WIFI_PROMIS_FILTER_MASK_DATA};
    esp_wifi_set_promiscuous_filter(&filter);
    esp_wifi_set_promiscuous_rx_cb(scan_sniff_cb);
    esp_wifi_set_promiscuous(true);
    s_promisc_armed = true;
}

static void scan_reset(void) {
    memset(&s_scan, 0, sizeof s_scan);
    s_scan.rssi_max = -128;
}

static void emit_scan(uint8_t ch, bool settable) {
    uint8_t r[19];
    r[0] = ch;
    r[1] = settable ? 1u : 0u;
    memcpy(&r[2], &s_scan.frames, 4);
    memcpy(&r[6], &s_scan.bytes, 4);
    memcpy(&r[10], &s_scan.airtime_us, 4);
    int16_t avg = 0, max = 0;
    if (s_scan.rssi_n) {
        avg = (int16_t)(s_scan.rssi_sum / (int64_t)s_scan.rssi_n);
        max = s_scan.rssi_max;
    }
    memcpy(&r[14], &avg, 2);
    memcpy(&r[16], &max, 2);
    r[18] = s_scan.ap_count;
    emit(EVT_SCAN, r, sizeof r);
}

static void scan_run(uint8_t start, uint8_t end, uint16_t dwell_ms) {
    uint8_t orig = radio_channel();
    for (uint8_t ch = start; ; ch++) {
        scan_reset();
        bool settable = radio_channel_settable(ch);
        if (settable) {
            radio_set_channel(ch);        // stay on the channel for the dwell
            s_scan_active = true;
            vTaskDelay(pdMS_TO_TICKS(dwell_ms));
            s_scan_active = false;
        }
        emit_scan(ch, settable);
        if (ch == end) break;
    }
    if (orig != 0) radio_set_channel(orig);   // back on the serving channel
    ack(CMD_SCAN);
}

// ---- command dispatch ----
static void dispatch(uint8_t type, const uint8_t *p, size_t plen) {
    static uint8_t frame[MAX_BEACON_LEN];
    switch (type) {
    case CMD_PING: {
        uint8_t r[4 + SETTINGS_NAME_MAX];
        r[0] = (uint8_t)(BASE_FW_VERSION & 0xFF);
        r[1] = (uint8_t)(BASE_FW_VERSION >> 8);
        r[2] = BASE_PROTO_VERSION;
        r[3] = (uint8_t)MAX_IE_PAYLOAD;
        size_t nlen = strlen(s_name);
        memcpy(&r[4], s_name, nlen);       // identity name (no null terminator on the wire)
        emit(EVT_PONG, r, 4 + nlen);
        break;
    }
    case CMD_SET_CHANNEL: {
        if (plen < 1) { nak(ERR_BAD_ARG, type); break; }
        esp_err_t e = radio_set_channel(p[0]);
        if (e == ESP_OK) settings_set_channel(p[0]);   // persist across reboots
        ack_or_nak(e, type);
        break;
    }
    case CMD_SET_RATE: {
        if (plen < 1) { nak(ERR_BAD_ARG, type); break; }
        esp_err_t e = radio_set_rate(p[0]);
        if (e == ESP_OK) settings_set_rate(p[0]);
        ack_or_nak(e, type);
        break;
    }
    case CMD_SET_BW:
        if (plen < 1) { nak(ERR_BAD_ARG, type); break; }
        ack_or_nak(radio_set_bandwidth(p[0]), type);
        break;
    case CMD_SET_TXPOWER: {
        if (plen < 1) { nak(ERR_BAD_ARG, type); break; }
        esp_err_t e = radio_set_txpower(p[0]);
        if (e == ESP_OK) settings_set_txpower(p[0]);
        ack_or_nak(e, type);
        break;
    }
    case CMD_SET_IDENTITY: {
        size_t nlen = plen < SETTINGS_NAME_MAX ? plen : SETTINGS_NAME_MAX - 1;
        memcpy(s_name, p, nlen);
        s_name[nlen] = '\0';
        settings_set_name(s_name);
        ack(type);
        break;
    }
    case CMD_SEND: {
        if (plen < 2) { nak(ERR_BAD_ARG, type); break; }
        uint16_t repeat = le16(p);
        size_t ie_len = plen - 2;
        if (ie_len > MAX_IE_PAYLOAD) { nak(ERR_TOO_LONG, type); break; }
        size_t flen = beacon_build(frame, p + 2, ie_len);
        if (flen == 0) { nak(ERR_TOO_LONG, type); break; }
        // Truly fire-and-forget: never emit a reply (async errors would pollute
        // the next command's reply stream). Backpressure is observable via the
        // `dropped` counter in CMD_GET_STATUS.
        txpump_submit(frame, flen, repeat);
        break;
    }
    case CMD_SET_KEEPALIVE: {
        if (plen < 2) { nak(ERR_BAD_ARG, type); break; }
        uint16_t interval = le16(p);
        size_t ie_len = plen - 2;
        if (ie_len > MAX_IE_PAYLOAD) { nak(ERR_TOO_LONG, type); break; }
        size_t flen = ie_len ? beacon_build(frame, p + 2, ie_len) : 0;
        ack_or_nak(txpump_set_keepalive(frame, flen, interval) ? ESP_OK : ESP_FAIL, type);
        break;
    }
    case CMD_GET_STATUS: {
        uint32_t total, err, fail, dropped; uint16_t qd;
        uint32_t l_last, l_min, l_max, l_avg;
        uint32_t a_last, a_min, a_max, a_avg;
        uint32_t td_last, td_min, td_max, td_avg;
        uint32_t w_last, w_max;
        uint32_t pauses[16], pause_n = 0;
        txpump_stats(&total, &err, &fail, &dropped, &qd);
        txpump_latency(&l_last, &l_min, &l_max, &l_avg);
        txpump_gaps(&a_last, &a_min, &a_max, &a_avg,
                    &td_last, &td_min, &td_max, &td_avg,
                    &w_last, &w_max);
        txpump_pauses(pauses, &pause_n);
        uint8_t r[141];
        memset(r, 0, sizeof(r));
        r[0] = radio_channel();
        r[1] = radio_rate();
        r[2] = (uint8_t)(qd & 0xFF); r[3] = (uint8_t)(qd >> 8);
        memcpy(&r[4], &total, 4);
        memcpy(&r[8], &err, 4);
        memcpy(&r[12], &fail, 4);
        memcpy(&r[16], &dropped, 4);
        memcpy(&r[20], &l_last, 4);   // submit->transmit latency, microseconds
        memcpy(&r[24], &l_min, 4);
        memcpy(&r[28], &l_max, 4);
        memcpy(&r[32], &l_avg, 4);
        memcpy(&r[36], &a_last, 4);   // arrival-gap stats (us)
        memcpy(&r[40], &a_min, 4);
        memcpy(&r[44], &a_max, 4);
        memcpy(&r[48], &a_avg, 4);
        memcpy(&r[52], &td_last, 4);  // tx-done gap stats (us)
        memcpy(&r[56], &td_min, 4);
        memcpy(&r[60], &td_max, 4);
        memcpy(&r[64], &td_avg, 4);
        memcpy(&r[68], &w_last, 4);   // in-flight gate wait (us)
        memcpy(&r[72], &w_max, 4);
        r[76] = (uint8_t)pause_n;     // pause ring: count + up to 16 x u32 (us)
        for (uint32_t i = 0; i < pause_n && i < 16; i++)
            memcpy(&r[77 + 4 * i], &pauses[i], 4);
        emit(EVT_STATUS, r, sizeof(r));
        break;
    }
    case CMD_STOP:
        ack_or_nak(txpump_stop() ? ESP_OK : ESP_FAIL, type);
        break;
    case CMD_SCAN: {
        if (plen < 4) { nak(ERR_BAD_ARG, type); break; }
        uint8_t start = p[0], end = p[1];
        uint16_t dwell = le16(p + 2);
        if (start < SCAN_CH_MIN) start = SCAN_CH_MIN;
        if (start > SCAN_CH_MAX) start = SCAN_CH_MAX;
        if (end < SCAN_CH_MIN) end = SCAN_CH_MIN;
        if (end > SCAN_CH_MAX) end = SCAN_CH_MAX;
        if (start > end) { nak(ERR_BAD_ARG, type); break; }
        if (dwell < SCAN_DWELL_MIN_MS) dwell = SCAN_DWELL_MIN_MS;
        if (dwell > SCAN_DWELL_MAX_MS) dwell = SCAN_DWELL_MAX_MS;
        scan_arm_promiscuous();
        scan_run(start, end, dwell);      // synchronous: EVT_SCAN x N then EVT_ACK
        break;
    }
    default:
        nak(ERR_UNKNOWN_CMD, type);
        break;
    }
}

static void process_frame(const uint8_t *cobs, size_t len) {
    uint8_t msg[MSG_MAX];
    size_t dlen = cobs_decode(cobs, len, msg, sizeof(msg));
    if (dlen < 3) return;                              // need type + crc16
    uint16_t crc_calc = crc16_ccitt(msg, dlen - 2);
    uint16_t crc_rx = (uint16_t)(msg[dlen - 2] | (msg[dlen - 1] << 8));
    if (crc_calc != crc_rx) { nak(ERR_BAD_CRC, msg[0]); return; }
    dispatch(msg[0], &msg[1], dlen - 3);
}

static void rx_task(void *arg) {
    (void)arg;
    static uint8_t acc[ACC_MAX];
    size_t acc_len = 0;
    uint8_t buf[256];
    for (;;) {
        int n = hostlink_io_read(buf, sizeof(buf));
        if (n <= 0) continue;
        for (int i = 0; i < n; i++) {
            uint8_t b = buf[i];
            if (b == 0x00) {
                if (acc_len) process_frame(acc, acc_len);
                acc_len = 0;
            } else if (acc_len < sizeof(acc)) {
                acc[acc_len++] = b;
            } else {
                acc_len = 0;                          // overflow: resync on next 0x00
            }
        }
    }
}

void hostlink_start(const char *name) {
    if (name) {
        strncpy(s_name, name, SETTINGS_NAME_MAX - 1);
        s_name[SETTINGS_NAME_MAX - 1] = '\0';
    }
    hostlink_io_init();
    xTaskCreatePinnedToCore(rx_task, "hostlink", 4096, NULL, 10, NULL, 0);
}
