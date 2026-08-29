// radio.h — Wi-Fi bring-up and raw-frame transmit for the base station.

#ifndef BASE_RADIO_H
#define BASE_RADIO_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include "esp_err.h"
#include "esp_wifi.h"

// Bring the radio up: STA mode, started but never associated, power-save off,
// parked on `channel`, injecting at `rate_code` (a wifi_phy_rate_t value).
void radio_init(uint8_t channel, uint8_t rate_code);

esp_err_t radio_set_channel(uint8_t channel);       // 1..14
bool radio_channel_settable(uint8_t channel);      // probe: set + restore; true if in country range
esp_err_t radio_set_rate(uint8_t rate_code);        // wifi_phy_rate_t
esp_err_t radio_set_bandwidth(uint8_t bw);          // 1 = HT20, 2 = HT40
esp_err_t radio_set_txpower(uint8_t quarter_dbm);   // 8..84

// Transmit one whole 802.11 frame (no FCS). Thread-safe wrapper over
// esp_wifi_80211_tx with en_sys_seq = true.
esp_err_t radio_tx(const uint8_t *frame, size_t len);

// Current config (for status reports).
uint8_t radio_channel(void);
uint8_t radio_rate(void);

// Register the 80211 tx-done callback (the pump uses it to gate in-flight count).
void radio_register_txdone(esp_wifi_80211_tx_done_cb_t cb);

#endif  // BASE_RADIO_H
