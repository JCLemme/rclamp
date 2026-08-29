// measure.c — stand-alone channel-probe firmware (ARC_MEASURE_MODE=1).
//
// Turns the base into a one-box channel analyzer: it both injects raw
// 802.11 beacons (radio_tx) and sniffs the channel in promiscuous mode, so
// a single radio sees its own channel both directions. It owns the USB
// console RAW (no COBS, no hostlink): type "BEGIN\n" to run every phase,
// "BEGINC\n" etc to select phases (A B C D E), "ABORT\n" at any point;
// CSV lines stream out, "DONE\n" at the end. Nothing runs on boot — the
// task waits for input.
//
// Phase A  survey ch 1..13 (2 s dwell): frame/byte/mgmt-data counts, RSSI,
//          airtime estimate, top talkers, AP census (SSID/BSSID/ch/interval).
// Phase B  differential ch 11 + quietest: 8 s sniff-only vs 8 s at 500 pps.
// Phase C  pps sweep {100..1500}, 5 s each, on ch 11 + quietest: achieved vs
//          attempted, tx_fail/no_mem/drops, tx-done gap histogram, pauses.
// Phase D  burst drain {5,20,50,100} x3 trials on both channels (bounded).
// Phase E  60 s ch 11 at 500 pps: unified timeline of our pauses and
//          neighbor "bursts" (>=4 frames in 10 ms) for correlation.
//
// Output lines (newline-terminated):
//   SURVEY   ch frames bytes mgmt data rssi_min rssi_avg rssi_max airtime_us
//   AP       ch bssid ch rssi ssid
//   TALKER   ch mac frames
//   BURDEN   ch state our_tx frames bytes rssi_avg rssi_max airtime_ms
//   SWEEP    ch target achieved txfail txerr pause_n gap_max hist[7]
//            hist bins: <1,1-2,2-4,4-8,8-16,16-32,>32 ms
//   BURST    ch size trial drain_us done
//   EVENT    t_us kind ... (our_pause gap_us | neighbor_burst frames bytes rssi)
//   INFO     text...

#include <stdarg.h>
#include <stdio.h>
#include <string.h>

#include "freertos/FreeRTOS.h"
#include "freertos/task.h"
#include "esp_timer.h"
#include "esp_rom_sys.h"
#include "esp_wifi.h"
#include "driver/usb_serial_jtag.h"

#include "config.h"
#include "radio.h"
#include "beacon.h"

#define PAUSE_THRESH_US 5000u
#define ACT_WIN_US      10000u
#define ACT_MIN_CT      4u
#define TOP_TALKERS     16u
#define MAX_APS         32u
#define PAUSE_RING      48u
#define ACT_RING        48u
#define RATE_LIST_LEN   7u
#define HIST_BINS       7u
#define DRAIN_TIMEOUT_US 3000000u

static volatile bool g_abort;

// ---------------- CSV emit (raw over USJ) ----------------
static void m_emit(const char *fmt, ...) {
    char b[384];
    va_list ap;
    va_start(ap, fmt);
    int n = vsnprintf(b, sizeof b, fmt, ap);
    va_end(ap);
    if (n < 0) return;
    size_t l = (size_t)(n < (int)sizeof b ? n : (int)sizeof b - 1);
    usb_serial_jtag_write_bytes(b, l, portMAX_DELAY);
}

// ---------------- sniff state ----------------
typedef struct {
    uint32_t frames, bytes, mgmt, data;
    int rs_min, rs_max;
    int64_t rs_sum;
    uint32_t rs_n;
    uint32_t airtime_us;
} chan_stat_t;

typedef struct { uint8_t mac[6]; uint32_t frames; } talker_t;

typedef struct {
    uint8_t bssid[6];
    uint8_t ch;
    uint8_t ssid[33];
    uint8_t ssid_len;
    int8_t rssi;
    uint16_t interval;
    uint32_t frames;
} ap_row_t;

static chan_stat_t g_cs;
static talker_t g_talk[TOP_TALKERS];
static ap_row_t g_ap[MAX_APS];
static uint8_t g_ap_n;

static void sniff_reset(void) {
    memset(&g_cs, 0, sizeof g_cs);
    g_cs.rs_min = 127;
    g_cs.rs_max = -128;
    memset(g_talk, 0, sizeof g_talk);
    g_ap_n = 0;
}

static void talker_add(const uint8_t *mac) {
    for (uint32_t i = 0; i < TOP_TALKERS; i++) {
        if (g_talk[i].frames && memcmp(g_talk[i].mac, mac, 6) == 0) { g_talk[i].frames++; return; }
        if (g_talk[i].frames == 0) { memcpy(g_talk[i].mac, mac, 6); g_talk[i].frames = 1; return; }
    }
    g_talk[0].frames++; // full table: coarse overflow note
}

static void ap_add(const uint8_t *bssid, uint8_t ch, const uint8_t *ssid, uint8_t ssid_len,
                   int8_t rssi, uint16_t interval) {
    for (uint32_t i = 0; i < g_ap_n; i++) {
        if (memcmp(g_ap[i].bssid, bssid, 6) == 0) {
            g_ap[i].frames++;
            if (rssi > g_ap[i].rssi) g_ap[i].rssi = rssi;
            return;
        }
    }
    if (g_ap_n >= MAX_APS) return;
    ap_row_t *a = &g_ap[g_ap_n++];
    memcpy(a->bssid, bssid, 6);
    a->ch = ch;
    a->rssi = rssi;
    a->interval = interval;
    a->frames = 1;
    uint8_t n = ssid_len > 32 ? 32 : ssid_len;
    a->ssid_len = n;
    memcpy(a->ssid, ssid, n);
    a->ssid[n] = 0;
}

static inline void rssi_add(int r) {
    g_cs.rs_sum += r;
    g_cs.rs_n++;
    if (r > g_cs.rs_max) g_cs.rs_max = r;
    if (r < g_cs.rs_min) g_cs.rs_min = r;
}

// ESP32-S3: rate (5-bit) is the non-HT index; sig_mode 0 = 11bg, 1+ = HT.
static uint32_t rate_bps(const wifi_pkt_rx_ctrl_t *r) {
    static const uint32_t legacy[12] = {1, 2, 5, 11, 6, 9, 12, 18, 24, 36, 48, 54}; // Mbps
    if (!r->sig_mode) {
        uint32_t i = r->rate;
        return (i < 12 && legacy[i]) ? legacy[i] * 1000000u : 6000000u;
    }
    return 65000000u; // HT, rough
}

// ---------------- activity burst detector (phase E), sniff-cb filled --------
typedef struct {
    int64_t t_us;
    uint32_t frames, bytes;
    int8_t rssi;
} act_t;

static int64_t s_win_t0;
static uint32_t s_win_ct;
static int64_t s_win_bytes;
static int s_win_rssi;
static act_t s_act[ACT_RING];
static uint32_t s_act_n, s_act_idx;

static void act_push(int64_t t_us, uint32_t frames, uint32_t bytes, int rssi) {
    s_act[s_act_idx].t_us = t_us;
    s_act[s_act_idx].frames = frames;
    s_act[s_act_idx].bytes = bytes;
    s_act[s_act_idx].rssi = (int8_t)rssi;
    s_act_idx = (s_act_idx + 1) % ACT_RING;
    if (s_act_n < ACT_RING) s_act_n++;
}

static void sniff_cb(void *buf, wifi_promiscuous_pkt_type_t type) {
    if (!buf) return;
    if (type != WIFI_PKT_MGMT && type != WIFI_PKT_DATA) return;
    const wifi_promiscuous_pkt_t *p = (const wifi_promiscuous_pkt_t *)buf;
    const wifi_pkt_rx_ctrl_t *rc = &p->rx_ctrl;
    const uint8_t *f = p->payload;
    uint32_t len = rc->sig_len; // includes FCS; parsing only needs the header
    if (len < 24) return;

    g_cs.frames++;
    g_cs.bytes += len;
    if (type == WIFI_PKT_MGMT) g_cs.mgmt++; else g_cs.data++;
    rssi_add(rc->rssi);
    g_cs.airtime_us += (uint32_t)((uint64_t)len * 8u * 1000000u / rate_bps(rc));

    const uint8_t *src = f + 10; // addr2
    talker_add(src);

    int64_t now = esp_timer_get_time();
    if (now - s_win_t0 > ACT_WIN_US) {
        if (s_win_ct >= ACT_MIN_CT) {
            act_push(s_win_t0, s_win_ct, (uint32_t)s_win_bytes, s_win_rssi / (int)s_win_ct);
        }
        s_win_t0 = now;
        s_win_ct = 0;
        s_win_bytes = 0;
        s_win_rssi = 0;
    }
    s_win_ct++;
    s_win_bytes += len;
    s_win_rssi += rc->rssi;

    // AP census: beacon (subtype 8) / probe response (subtype 5)
    if (type == WIFI_PKT_MGMT) {
        uint8_t sub = f[0] >> 4;
        if (sub == 8 || sub == 5) {
            uint16_t interval = (uint16_t)(f[32] | (f[33] << 8));
            const uint8_t *bssid = f + 16; // addr3
            const uint8_t *tag = f + 36;   // after fixed params
            const uint8_t *tag_end = f + len;
            uint8_t ssid[33], ssid_len = 0, ds_ch = 0;
            while (tag + 2 <= tag_end) {
                uint8_t id = tag[0], tlen = tag[1];
                if (tag + 2 + tlen > tag_end) break;
                if (id == 0 && tlen <= 32) { memcpy(ssid, tag + 2, tlen); ssid_len = tlen; }
                else if (id == 3 && tlen >= 1) ds_ch = tag[2];
                tag += 2 + tlen;
            }
            ap_add(bssid, ds_ch ? ds_ch : (uint8_t)radio_channel(), ssid, ssid_len,
                   rc->rssi, interval);
        }
    }
}

// ---------------- our TX stats (txdone cb) ----------------
static volatile uint32_t s_tx_ok, s_tx_err, s_txfail, s_txdone_total;
static volatile int64_t s_prev_txd_t;
static volatile uint32_t s_pause_idx, s_pause_n;
static volatile uint32_t s_pause_t[PAUSE_RING], s_pause_gap[PAUSE_RING];
static volatile uint32_t s_gap_max;
static volatile uint32_t s_hist[HIST_BINS];

static void txdone_cb(const esp_80211_tx_info_t *info) {
    s_txdone_total++;
    int64_t now = esp_timer_get_time();
    if (s_prev_txd_t) {
        int64_t gap = now - s_prev_txd_t;
        if (gap < 0) gap = 0;
        uint32_t g = (uint32_t)gap;
        if (g > s_gap_max) s_gap_max = g;
        uint32_t bin = g < 1000 ? 0 : g < 2000 ? 1 : g < 4000 ? 2 : g < 8000 ? 3
                    : g < 16000 ? 4 : g < 32000 ? 5 : 6;
        s_hist[bin]++;
        if (g >= PAUSE_THRESH_US) {
            uint32_t i = s_pause_idx;
            s_pause_t[i] = (uint32_t)now;
            s_pause_gap[i] = g;
            s_pause_idx = (i + 1) % PAUSE_RING;
            if (s_pause_n < PAUSE_RING) s_pause_n++;
        }
    }
    s_prev_txd_t = now;
    if (info && info->tx_status != WIFI_SEND_SUCCESS) s_txfail++;
}

static void tx_reset(void) {
    s_tx_ok = s_tx_err = s_txfail = s_txdone_total = 0;
    s_prev_txd_t = 0;
    s_pause_n = s_pause_idx = 0;
    memset((void *)s_pause_t, 0, sizeof s_pause_t);
    memset((void *)s_pause_gap, 0, sizeof s_pause_gap);
    s_gap_max = 0;
    memset((void *)s_hist, 0, sizeof s_hist);
}

static void tx_one(const uint8_t *frame, uint16_t len) {
    esp_err_t e = ESP_FAIL;
    for (int t = 0; t < 8; t++) {
        e = radio_tx(frame, len);
        if (e == ESP_OK) break;
        esp_rom_delay_us(100);
    }
    if (e == ESP_OK) s_tx_ok++; else s_tx_err++;
}

// LightUpdateV2 frame with 11 entries (ids 1..11), ~110 B total
static void build_tx_frame(uint8_t *frame, uint16_t *len) {
    uint8_t ie[2 + 11 * 6];
    ie[0] = 0x03;
    ie[1] = 11;
    for (int i = 0; i < 11; i++) {
        uint8_t *e = ie + 2 + i * 6;
        e[0] = (uint8_t)(i + 1);
        e[1] = e[2] = e[3] = e[4] = e[5] = 0x40;
    }
    *len = beacon_build(frame, ie, sizeof ie);
}

// paced transmitter: attempts/sec for `secs`, sub-ms busy-wait pacing
static void paced_tx(const uint8_t *frame, uint16_t len, uint32_t pps, uint32_t secs) {
    int64_t slot = esp_timer_get_time();
    int64_t end = slot + (int64_t)secs * 1000000;
    int64_t step = 1000000 / (int64_t)pps;
    while (esp_timer_get_time() < end && !g_abort) {
        tx_one(frame, len);
        slot += step;
        int64_t now = esp_timer_get_time();
        if (slot > now + 500) {
            esp_rom_delay_us((uint32_t)(slot - now));
        } else if (slot < now - step) {
            slot = now; // fell behind a full slot: resync
        }
    }
}

// ---------------- phase engines ----------------
static uint32_t survey_quietest_ch(void) {
    uint32_t quiet = 6, quiet_util = 0xFFFFFFFF;
    for (int ch = 1; ch <= 13 && !g_abort; ch++) {
        radio_set_channel((uint8_t)ch);
        sniff_reset();
        vTaskDelay(pdMS_TO_TICKS(2000));
        m_emit("SURVEY %d %u %u %u %u %d %d %d %u\n",
               ch, g_cs.frames, g_cs.bytes, g_cs.mgmt, g_cs.data,
               g_cs.rs_min, (int)(g_cs.rs_n ? g_cs.rs_sum / (int64_t)g_cs.rs_n : 0),
               g_cs.rs_max, g_cs.airtime_us);
        for (uint32_t i = 0; i < g_ap_n; i++) {
            m_emit("AP %d %02x:%02x:%02x:%02x:%02x:%02x %d %d %s\n",
                   ch, g_ap[i].bssid[0], g_ap[i].bssid[1], g_ap[i].bssid[2],
                   g_ap[i].bssid[3], g_ap[i].bssid[4], g_ap[i].bssid[5],
                   g_ap[i].ch, g_ap[i].rssi, g_ap[i].ssid);
        }
        for (uint32_t i = 0; i < TOP_TALKERS; i++) {
            if (g_talk[i].frames == 0) break;
            m_emit("TALKER %d %02x:%02x:%02x:%02x:%02x:%02x %u\n", ch,
                   g_talk[i].mac[0], g_talk[i].mac[1], g_talk[i].mac[2],
                   g_talk[i].mac[3], g_talk[i].mac[4], g_talk[i].mac[5],
                   g_talk[i].frames);
        }
        if (g_cs.airtime_us < quiet_util) { quiet_util = g_cs.airtime_us; quiet = (uint32_t)ch; }
    }
    return quiet;
}

static void burden_run(const uint8_t *frame, uint16_t len, uint32_t ch, uint32_t pps) {
    radio_set_channel((uint8_t)ch);
    sniff_reset();
    tx_reset();
    m_emit("INFO phaseB ch%u off 8s\n", ch);
    vTaskDelay(pdMS_TO_TICKS(8000));
    m_emit("BURDEN %u off 0 %u %u %d %d %u\n", ch,
           g_cs.frames, g_cs.bytes,
           (int)(g_cs.rs_n ? g_cs.rs_sum / (int64_t)g_cs.rs_n : 0), g_cs.rs_max,
           g_cs.airtime_us / 1000);
    m_emit("INFO phaseB ch%u on %u pps 8s\n", ch, pps);
    for (uint32_t s = 0; s < 8 && !g_abort; s++) {
        sniff_reset();
        uint32_t pre_ok = s_tx_ok;
        paced_tx(frame, len, pps, 1);
        vTaskDelay(pdMS_TO_TICKS(40));
        m_emit("BURDEN %u on %u %u %u %d %d %u\n", ch,
               s_tx_ok - pre_ok, g_cs.frames, g_cs.bytes,
               (int)(g_cs.rs_n ? g_cs.rs_sum / (int64_t)g_cs.rs_n : 0), g_cs.rs_max,
               g_cs.airtime_us / 1000);
    }
}

static void sweep_ch(const uint8_t *frame, uint16_t len, uint32_t ch) {
    static const uint32_t rates[RATE_LIST_LEN] = {100, 250, 500, 750, 1000, 1250, 1500};
    radio_set_channel((uint8_t)ch);
    for (uint32_t r = 0; r < RATE_LIST_LEN && !g_abort; r++) {
        uint32_t pps = rates[r];
        sniff_reset();
        tx_reset();
        paced_tx(frame, len, pps, 5);
        vTaskDelay(pdMS_TO_TICKS(80)); // drain tx-done queue
        m_emit("SWEEP %u %u %u %u %u 0 %u %u %u %u %u %u %u %u %u\n",
               ch, pps, s_tx_ok, s_txfail, s_tx_err, s_pause_n, s_gap_max,
               s_hist[0], s_hist[1], s_hist[2], s_hist[3], s_hist[4], s_hist[5], s_hist[6]);
        m_emit("SURVEY %u %u %u %u %u %d %d %d %u\n",
               ch, g_cs.frames, g_cs.bytes, g_cs.mgmt, g_cs.data,
               g_cs.rs_min, (int)(g_cs.rs_n ? g_cs.rs_sum / (int64_t)g_cs.rs_n : 0),
               g_cs.rs_max, g_cs.airtime_us);
    }
}

static void burst_ch(const uint8_t *frame, uint16_t len, uint32_t ch) {
    static const uint32_t sizes[4] = {5, 20, 50, 100};
    radio_set_channel((uint8_t)ch);
    for (uint32_t s = 0; s < 4 && !g_abort; s++) {
        uint32_t sz = sizes[s];
        for (uint32_t trial = 0; trial < 3 && !g_abort; trial++) {
            tx_reset();
            int64_t t0 = esp_timer_get_time();
            for (uint32_t i = 0; i < sz; i++) tx_one(frame, len);
            // drain: wait up to DRAIN_TIMEOUT_US for sz more tx-done callbacks.
            // The wifi driver's dynamic TX-buffer pool is 32 (sdkconfig), so a
            // burst > pool can never fully complete; the cap is real behavior.
            uint32_t base = s_txdone_total;
            uint32_t goal = base + sz;
            int64_t deadline = esp_timer_get_time() + DRAIN_TIMEOUT_US;
            while (s_txdone_total < goal && !g_abort) {
                if (esp_timer_get_time() > deadline) break;
                vTaskDelay(pdMS_TO_TICKS(2));
            }
            int64_t drain_us = esp_timer_get_time() - t0;
            m_emit("BURST %u %u %u %lld %u\n", ch, sz, trial,
                   (long long)drain_us, s_txdone_total - base);
        }
    }
}

static void phaseE(const uint8_t *frame, uint16_t len) {
    radio_set_channel(11);
    sniff_reset();
    tx_reset();
    s_win_t0 = esp_timer_get_time();
    s_win_ct = 0;
    s_win_bytes = 0;
    s_win_rssi = 0;
    s_act_n = s_act_idx = 0;
    m_emit("INFO phaseE 60s ch11 500pps snifflog\n");
    uint32_t prev = 0;
    int64_t t0 = esp_timer_get_time();
    int64_t step = 1000000 / 500;
    int64_t slot = esp_timer_get_time();
    while (esp_timer_get_time() - t0 < 60 * 1000000 && !g_abort) {
        uint32_t n = s_pause_n;
        if (n > prev) {
            for (uint32_t i = prev; i < n; i++) {
                m_emit("EVENT %u our_pause %u\n", s_pause_t[i], s_pause_gap[i]);
            }
            prev = n;
        }
        if (s_act_n) {
            uint32_t start = (s_act_n < ACT_RING) ? 0 : s_act_idx;
            uint32_t cnt = s_act_n;
            for (uint32_t i = 0; i < cnt; i++) {
                act_t *a = &s_act[(start + i) % ACT_RING];
                m_emit("EVENT %lld neighbor_burst %u %u %d\n",
                       (long long)a->t_us, a->frames, a->bytes, a->rssi);
            }
            s_act_n = 0;
        }
        tx_one(frame, len);
        slot += step;
        int64_t now = esp_timer_get_time();
        if (slot > now + 500) esp_rom_delay_us((uint32_t)(slot - now));
        else if (slot < now - step) slot = now;
    }
}

// ---------------- console task ----------------
static void measure_task(void *arg) {
    (void)arg;
    wifi_promiscuous_filter_t filter = {
        .filter_mask = WIFI_PROMIS_FILTER_MASK_MGMT | WIFI_PROMIS_FILTER_MASK_DATA};
    esp_wifi_set_promiscuous_filter(&filter);
    esp_wifi_set_promiscuous_rx_cb(sniff_cb);
    esp_wifi_set_promiscuous(true);
    radio_register_txdone(txdone_cb);

    uint8_t frame[128];
    uint16_t fwlen = 0;
    build_tx_frame(frame, &fwlen);

    m_emit("MEASURE-READY\n");

    for (;;) {
        char line[64];
        size_t ln = 0;
        bool got = false;
        int64_t idle_t0 = esp_timer_get_time();
        while (esp_timer_get_time() - idle_t0 < 600 * 1000000) { // 10 min idle
            uint8_t b;
            int n = usb_serial_jtag_read_bytes(&b, 1, 0);
            if (n == 1) {
                if (b == '\n' || b == '\r') {
                    if (ln) { line[ln] = 0; got = true; break; }
                } else if (ln < sizeof line - 1) {
                    line[ln++] = (char)b;
                }
            } else {
                vTaskDelay(pdMS_TO_TICKS(50));
            }
        }
        if (!got || ln == 0) continue;

        if (memcmp(line, "BEGIN", 5) == 0) {
            g_abort = false;
            // Optional suffix selects phases (A B C D E); bare BEGIN = all.
            bool doA = false, doB = false, doC = false, doD = false, doE = false;
            bool any = (line[5] == 0);
            for (size_t i = 5; line[i]; i++) {
                switch (line[i]) {
                    case 'A': doA = true; break;
                    case 'B': doB = true; break;
                    case 'C': doC = true; break;
                    case 'D': doD = true; break;
                    case 'E': doE = true; break;
                }
            }
            if (any) doA = doB = doC = doD = doE = true;

            m_emit("INFO suite start\n");
            uint32_t quiet = 13; // measured quietest in the first run
            if (doA) {
                m_emit("INFO phaseA survey\n");
                quiet = survey_quietest_ch();
                m_emit("INFO quietest ch=%u\n", quiet);
            }
            if (doB) {
                m_emit("INFO phaseB\n");
                burden_run(frame, fwlen, 11, 500);
                if (!g_abort) burden_run(frame, fwlen, quiet, 500);
            }
            if (doC) {
                m_emit("INFO phaseC\n");
                if (!g_abort) sweep_ch(frame, fwlen, 11);
                if (!g_abort && quiet != 11) sweep_ch(frame, fwlen, quiet);
            }
            if (doD) {
                m_emit("INFO phaseD\n");
                if (!g_abort) burst_ch(frame, fwlen, 11);
                if (!g_abort && quiet != 11) burst_ch(frame, fwlen, quiet);
            }
            if (doE) {
                m_emit("INFO phaseE\n");
                if (!g_abort) phaseE(frame, fwlen);
            }
            m_emit(g_abort ? "ABORT\n" : "DONE\n");
            g_abort = false;
        } else if (memcmp(line, "ABORT", 5) == 0) {
            m_emit("ABORT\n");
            g_abort = false;
        } else {
            m_emit("INFO unknown \"%s\"\n", line);
        }
    }
}

void measure_start(void) {
    xTaskCreatePinnedToCore(measure_task, "measure", 8192, NULL, 9, NULL, 1);
}