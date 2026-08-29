// app_main.c — base-station wiring.
//
// The base station takes LightUpdatePackets from the host over USB and announces
// them as raw 802.11 beacons (vendor IE, OUI 52 43 68) that the bulbs pick up in
// promiscuous mode. Radio config (channel / PHY rate / bandwidth / power) is set
// live from the host, persisted to NVS, and reloaded on boot — along with the
// memorized identity the host uses to recognise this base.

#include "nvs_flash.h"

#include "config.h"
#include "wire.h"
#include "radio.h"
#include "txpump.h"
#include "hostlink.h"
#include "hostlink_io.h"
#include "settings.h"
#include "measure.h"

void app_main(void) {
#if ARC_MEASURE_MODE
    // Diagnostic channel-probe image: radio + measure console, nothing else.
    esp_err_t e = nvs_flash_init();
    if (e == ESP_ERR_NVS_NO_FREE_PAGES || e == ESP_ERR_NVS_NEW_VERSION_FOUND) {
        nvs_flash_erase();
        nvs_flash_init();
    }
    hostlink_io_init();                       // bring up the USB console
    radio_init(DEFAULT_CHANNEL, DEFAULT_RATE_CODE);
    measure_start();
    return;
#else
    // NVS first — identity + persisted radio settings live here.
    esp_err_t e = nvs_flash_init();
    if (e == ESP_ERR_NVS_NO_FREE_PAGES || e == ESP_ERR_NVS_NEW_VERSION_FOUND) {
        nvs_flash_erase();
        nvs_flash_init();
    }

    settings_t s;
    settings_load(&s, DEFAULT_CHANNEL, DEFAULT_RATE_CODE);

    radio_init(s.channel, s.rate);
    if (s.txpower) {
        radio_set_txpower(s.txpower);
    }
    txpump_start();
    hostlink_start(s.name);
#endif
}
