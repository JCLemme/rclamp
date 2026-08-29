// settings.h — persistent (NVS-backed) base-station settings.
//
// Holds a memorized identity (a name the host uses to recognise this specific
// base across reboots / USB re-enumeration) plus the last-applied radio config,
// so the base comes back configured without the host re-applying everything.

#ifndef BASE_SETTINGS_H
#define BASE_SETTINGS_H

#include <stdint.h>

#define SETTINGS_NAME_MAX 32   // includes the null terminator

typedef struct {
    char    name[SETTINGS_NAME_MAX]; // "" if never provisioned
    uint8_t channel;
    uint8_t rate;
    uint8_t txpower;                 // 0 = leave at hardware default
} settings_t;

// Load persisted settings; fields absent from NVS fall back to the defaults.
// NVS must already be initialised.
void settings_load(settings_t *out, uint8_t def_channel, uint8_t def_rate);

void settings_set_name(const char *name);
void settings_set_channel(uint8_t channel);
void settings_set_rate(uint8_t rate);
void settings_set_txpower(uint8_t txpower);

#endif  // BASE_SETTINGS_H
