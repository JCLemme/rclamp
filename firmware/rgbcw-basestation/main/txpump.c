// txpump.c — the windowed, tx-done-gated pump (validated in rf-tx-probe).

#include "txpump.h"

#include "freertos/FreeRTOS.h"
#include "freertos/task.h"
#include "freertos/queue.h"
#include "esp_timer.h"
#include "esp_rom_sys.h"

#include "config.h"
#include "wire.h"
#include "radio.h"

typedef enum { JOB_FRAME = 0, JOB_KEEPALIVE } job_kind_t;

typedef struct {
    uint8_t  kind;
    uint16_t repeat;
    uint16_t interval_ms;
    uint16_t len;
    int64_t  t_submit;                  // esp_timer_get_time() at submit (latency probe)
    uint8_t  frame[MAX_BEACON_LEN];
} tx_job_t;

static QueueHandle_t s_queue;

// tx-done counters (written in wifi-task context by the callback).
static volatile uint32_t s_txdone_total;
static volatile uint32_t s_txfail_total;

// stats
static volatile uint32_t s_tx_total;   // frames handed to esp_wifi_80211_tx OK
static volatile uint32_t s_tx_err;     // sends that never went (retries exhausted)
static volatile uint32_t s_dropped;    // submits rejected because the queue was full

// latency: submit -> frame handed to the driver (us). Firmware-internal only;
// excludes host USB delivery and over-air time.
static volatile uint32_t s_lat_last, s_lat_min = 0xFFFFFFFF, s_lat_max, s_lat_n;
static volatile uint64_t s_lat_sum;

// instrumentation: inter-frame arrival gap at the pump (delta of successive
// submit timestamps, us). Reveals whether the USB path delivers frames evenly
// or in clumps.
static volatile uint32_t s_arr_last, s_arr_min = 0xFFFFFFFF, s_arr_max, s_arr_n;
static volatile uint64_t s_arr_sum;
static int64_t s_prev_submit;                 // previous JOB_FRAME submit time

// instrumentation: inter-tx-done gap (us) — the on-air cadence as seen by the
// wifi driver's completion callbacks.
static volatile uint32_t s_txd_last, s_txd_min = 0xFFFFFFFF, s_txd_max, s_txd_n;
static volatile uint64_t s_txd_sum;
static int64_t s_prev_txdone;                 // previous tx-done callback time

#define TXD_PAUSE_US 5000u   // a tx-done gap >= this is a "pause" event
// instrumentation: time spent spinning in the in-flight window gate (us).
static volatile uint32_t s_wait_last, s_wait_max;

// instrumentation: ring of the last TXD_PAUSE_RING significant tx-done pauses
// (gaps >= TXD_PAUSE_US, i.e. a real gap in on-air cadence, not the routine
// ~2ms inter-frame spacing). Oldest first.
#define TXD_PAUSE_RING 16
static uint32_t s_pause[ TXD_PAUSE_RING];
static uint32_t s_pause_n;
static uint32_t s_pause_idx;

static void lat_record(int64_t t_submit) {
    uint32_t lat = (uint32_t)(esp_timer_get_time() - t_submit);
    s_lat_last = lat;
    if (lat < s_lat_min) s_lat_min = lat;
    if (lat > s_lat_max) s_lat_max = lat;
    s_lat_sum += lat;
    s_lat_n++;
}

static void lat_reset(void) {
    s_lat_last = 0; s_lat_min = 0xFFFFFFFF; s_lat_max = 0; s_lat_sum = 0; s_lat_n = 0;
    s_arr_last = 0; s_arr_min = 0xFFFFFFFF; s_arr_max = 0; s_arr_sum = 0; s_arr_n = 0;
    s_prev_submit = 0;
    s_txd_last = 0; s_txd_min = 0xFFFFFFFF; s_txd_max = 0; s_txd_sum = 0; s_txd_n = 0;
    s_prev_txdone = 0;
    s_wait_last = 0; s_wait_max = 0;
    s_pause_n = 0; s_pause_idx = 0;
}

static void txdone_cb(const esp_80211_tx_info_t *info) {
    s_txdone_total++;
    if (info && info->tx_status != WIFI_SEND_SUCCESS) s_txfail_total++;
    int64_t now = esp_timer_get_time();
    if (s_prev_txdone) {
        int64_t gap = now - s_prev_txdone;
        if (gap < 0) gap = 0;
        uint32_t g = (uint32_t)gap;
        s_txd_last = g;
        if (g < s_txd_min) s_txd_min = g;
        if (g > s_txd_max) s_txd_max = g;
        s_txd_sum += g;
        s_txd_n++;
        if (g >= TXD_PAUSE_US) {
            s_pause[s_pause_idx] = g;
            s_pause_idx = (s_pause_idx + 1) % TXD_PAUSE_RING;
            if (s_pause_n < TXD_PAUSE_RING) s_pause_n++;
        }
    }
    s_prev_txdone = now;
}

// Send one frame once, keeping <= TX_INFLIGHT_WINDOW frames in flight and
// retrying transient NO_MEM instead of dropping. `sent_idx` is the running count
// of frames handed out this burst (for the in-flight gate).
static void send_one(const uint8_t *frame, uint16_t len, uint32_t sent_idx, uint32_t txdone0) {
    int64_t w0 = esp_timer_get_time();
    while ((uint32_t)(sent_idx - (s_txdone_total - txdone0)) >= TX_INFLIGHT_WINDOW) {
        if (esp_timer_get_time() - w0 > TX_STALL_GUARD_US) break;
        esp_rom_delay_us(20);
    }
    uint32_t waited = (uint32_t)(esp_timer_get_time() - w0);
    s_wait_last = waited;
    if (waited > s_wait_max) s_wait_max = waited;
    esp_err_t e = ESP_FAIL;
    for (int t = 0; t < TX_RETRY_MAX; t++) {
        e = radio_tx(frame, len);
        if (e == ESP_OK) break;
        esp_rom_delay_us(100);
    }
    if (e == ESP_OK) s_tx_total++; else s_tx_err++;
}

static void pump_task(void *arg) {
    (void)arg;
    static tx_job_t job;
    static uint8_t ka_frame[MAX_BEACON_LEN];
    uint16_t ka_len = 0, ka_interval = 0;
    int64_t ka_last = 0;
    uint32_t burst = 0;                       // frames sent since last quiescent point
    uint32_t txdone0 = 0;

    for (;;) {
        if (xQueueReceive(s_queue, &job, pdMS_TO_TICKS(20)) == pdTRUE) {
            if (job.kind == JOB_KEEPALIVE) {
                ka_interval = job.interval_ms;
                ka_len = job.len;
                if (ka_len) __builtin_memcpy(ka_frame, job.frame, ka_len);
                ka_last = esp_timer_get_time();
                continue;
            }
            // JOB_FRAME: latency from submit to dequeue/about-to-send
            if (s_prev_submit) {
                int64_t gap = job.t_submit - s_prev_submit;
                if (gap < 0) gap = 0;
                uint32_t g = (uint32_t)gap;
                s_arr_last = g;
                if (g < s_arr_min) s_arr_min = g;
                if (g > s_arr_max) s_arr_max = g;
                s_arr_sum += g;
                s_arr_n++;
            }
            s_prev_submit = job.t_submit;
            lat_record(job.t_submit);
            burst = 0;
            txdone0 = s_txdone_total;
            for (uint16_t r = 0; r < job.repeat; r++) {
                send_one(job.frame, job.len, burst, txdone0);
                burst++;
            }
            ka_last = esp_timer_get_time();   // real traffic counts as keepalive
            continue;
        }

        // idle: emit keepalive if due
        if (ka_interval && ka_len) {
            int64_t now = esp_timer_get_time();
            if (now - ka_last >= (int64_t)ka_interval * 1000) {
                txdone0 = s_txdone_total;
                send_one(ka_frame, ka_len, 0, txdone0);
                ka_last = now;
            }
        }
    }
}

void txpump_start(void) {
    s_queue = xQueueCreate(TX_QUEUE_DEPTH, sizeof(tx_job_t));
    configASSERT(s_queue != NULL);
    radio_register_txdone(txdone_cb);
    xTaskCreatePinnedToCore(pump_task, "txpump", 4096, NULL, 12, NULL, TX_PUMP_CORE);
}

bool txpump_submit(const uint8_t *frame, size_t len, uint16_t repeat) {
    if (len == 0 || len > MAX_BEACON_LEN) return false;
    tx_job_t job = {.kind = JOB_FRAME, .repeat = repeat ? repeat : 1, .len = (uint16_t)len,
                    .t_submit = esp_timer_get_time()};
    __builtin_memcpy(job.frame, frame, len);
    if (xQueueSend(s_queue, &job, 0) != pdTRUE) { s_dropped++; return false; }
    return true;
}

bool txpump_set_keepalive(const uint8_t *frame, size_t len, uint16_t interval_ms) {
    if (len > MAX_BEACON_LEN) return false;
    tx_job_t job = {.kind = JOB_KEEPALIVE, .interval_ms = interval_ms, .len = (uint16_t)len};
    if (len) __builtin_memcpy(job.frame, frame, len);
    return xQueueSend(s_queue, &job, pdMS_TO_TICKS(10)) == pdTRUE;
}

bool txpump_stop(void) {
    xQueueReset(s_queue);
    lat_reset();
    tx_job_t job = {.kind = JOB_KEEPALIVE, .interval_ms = 0, .len = 0};
    return xQueueSend(s_queue, &job, pdMS_TO_TICKS(10)) == pdTRUE;
}

void txpump_latency(uint32_t *last, uint32_t *min, uint32_t *max, uint32_t *avg) {
    if (last) *last = s_lat_last;
    if (min)  *min = s_lat_n ? s_lat_min : 0;
    if (max)  *max = s_lat_max;
    if (avg)  *avg = s_lat_n ? (uint32_t)(s_lat_sum / s_lat_n) : 0;
}

void txpump_stats(uint32_t *tx_total, uint32_t *tx_err, uint32_t *tx_fail,
                  uint32_t *dropped, uint16_t *qdepth) {
    if (tx_total) *tx_total = s_tx_total;
    if (tx_err)   *tx_err = s_tx_err;
    if (tx_fail)  *tx_fail = s_txfail_total;
    if (dropped)  *dropped = s_dropped;
    if (qdepth)   *qdepth = (uint16_t)uxQueueMessagesWaiting(s_queue);
}

void txpump_gaps(uint32_t *arr_last, uint32_t *arr_min, uint32_t *arr_max, uint32_t *arr_avg,
                 uint32_t *txd_last, uint32_t *txd_min, uint32_t *txd_max, uint32_t *txd_avg,
                 uint32_t *wait_last, uint32_t *wait_max) {
    if (arr_last)  *arr_last  = s_arr_last;
    if (arr_min)   *arr_min   = s_arr_n ? s_arr_min : 0;
    if (arr_max)   *arr_max   = s_arr_max;
    if (arr_avg)   *arr_avg   = s_arr_n ? (uint32_t)(s_arr_sum / s_arr_n) : 0;
    if (txd_last)  *txd_last  = s_txd_last;
    if (txd_min)   *txd_min   = s_txd_n ? s_txd_min : 0;
    if (txd_max)   *txd_max   = s_txd_max;
    if (txd_avg)   *txd_avg   = s_txd_n ? (uint32_t)(s_txd_sum / s_txd_n) : 0;
    if (wait_last) *wait_last = s_wait_last;
    if (wait_max)  *wait_max  = s_wait_max;
}

// Copy the pause ring, oldest first. `n` receives how many are populated
// (<= TXD_PAUSE_RING); the caller's buffer must hold TXD_PAUSE_RING u32s.
void txpump_pauses(uint32_t *out, uint32_t *n) {
    uint32_t cnt = s_pause_n;
    if (n) *n = cnt;
    uint32_t start = (s_pause_n < TXD_PAUSE_RING) ? 0
                     : s_pause_idx; // full ring: start at oldest (next slot)
    for (uint32_t i = 0; i < cnt && i < TXD_PAUSE_RING; i++) {
        out[i] = s_pause[(start + i) % TXD_PAUSE_RING];
    }
}
