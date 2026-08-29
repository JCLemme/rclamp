// radio.c — STA-unassociated raw injector (the pattern proven in rf-tx-probe).

#include "radio.h"

#include "esp_wifi.h"
#include "esp_event.h"

static uint8_t s_channel;
static uint8_t s_rate;

void radio_init(uint8_t channel, uint8_t rate_code) {
    // NVS is initialised in app_main (before settings load); assume it's ready.
    esp_event_loop_create_default();

    wifi_init_config_t cfg = WIFI_INIT_CONFIG_DEFAULT();
    esp_wifi_init(&cfg);
    esp_wifi_set_storage(WIFI_STORAGE_RAM);
    esp_wifi_set_mode(WIFI_MODE_STA);
    esp_wifi_start();
    esp_wifi_set_ps(WIFI_PS_NONE);

    radio_set_rate(rate_code);
    radio_set_channel(channel);
}

esp_err_t radio_set_channel(uint8_t channel) {
    if (channel < 1 || channel > 14) return ESP_ERR_INVALID_ARG;
    esp_err_t e = esp_wifi_set_channel(channel, WIFI_SECOND_CHAN_NONE);
    if (e == ESP_OK) s_channel = channel;
    return e;
}

esp_err_t radio_set_rate(uint8_t rate_code) {
    esp_err_t e = esp_wifi_config_80211_tx_rate(WIFI_IF_STA, (wifi_phy_rate_t)rate_code);
    if (e == ESP_OK) s_rate = rate_code;
    return e;
}

esp_err_t radio_set_bandwidth(uint8_t bw) {
    wifi_bandwidth_t b;
    if (bw == 1) b = WIFI_BW_HT20;
    else if (bw == 2) b = WIFI_BW_HT40;
    else return ESP_ERR_INVALID_ARG;
    return esp_wifi_set_bandwidth(WIFI_IF_STA, b);
}

esp_err_t radio_set_txpower(uint8_t quarter_dbm) {
    return esp_wifi_set_max_tx_power((int8_t)quarter_dbm);
}

esp_err_t radio_tx(const uint8_t *frame, size_t len) {
    return esp_wifi_80211_tx(WIFI_IF_STA, frame, (int)len, true);
}

uint8_t radio_channel(void) { return s_channel; }
uint8_t radio_rate(void) { return s_rate; }

bool radio_channel_settable(uint8_t channel) {
    uint8_t prev = s_channel;
    esp_err_t e = radio_set_channel(channel);
    if (e == ESP_OK && prev != 0) {
        radio_set_channel(prev);          // restore the serving channel after probing
    }
    return e == ESP_OK;
}

void radio_register_txdone(esp_wifi_80211_tx_done_cb_t cb) {
    esp_wifi_register_80211_tx_cb(cb);
}
