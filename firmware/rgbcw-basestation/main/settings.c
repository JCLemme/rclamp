// settings.c — NVS-backed persistent settings (see settings.h).

#include "settings.h"

#include <string.h>

#include "nvs.h"

#define NS "stelle"

void settings_load(settings_t *o, uint8_t def_channel, uint8_t def_rate) {
    memset(o, 0, sizeof(*o));
    o->channel = def_channel;
    o->rate = def_rate;
    o->txpower = 0;

    nvs_handle_t h;
    if (nvs_open(NS, NVS_READONLY, &h) != ESP_OK) {
        return; // namespace absent (never provisioned) — keep defaults
    }
    size_t len = SETTINGS_NAME_MAX;
    nvs_get_str(h, "name", o->name, &len);
    nvs_get_u8(h, "chan", &o->channel);
    nvs_get_u8(h, "rate", &o->rate);
    nvs_get_u8(h, "txp", &o->txpower);
    nvs_close(h);
}

static void put_u8(const char *key, uint8_t v) {
    nvs_handle_t h;
    if (nvs_open(NS, NVS_READWRITE, &h) != ESP_OK) {
        return;
    }
    nvs_set_u8(h, key, v);
    nvs_commit(h);
    nvs_close(h);
}

void settings_set_name(const char *name) {
    char buf[SETTINGS_NAME_MAX];
    strncpy(buf, name, SETTINGS_NAME_MAX - 1);
    buf[SETTINGS_NAME_MAX - 1] = '\0';
    nvs_handle_t h;
    if (nvs_open(NS, NVS_READWRITE, &h) != ESP_OK) {
        return;
    }
    nvs_set_str(h, "name", buf);
    nvs_commit(h);
    nvs_close(h);
}

void settings_set_channel(uint8_t c) { put_u8("chan", c); }
void settings_set_rate(uint8_t r)    { put_u8("rate", r); }
void settings_set_txpower(uint8_t p) { put_u8("txp", p); }
