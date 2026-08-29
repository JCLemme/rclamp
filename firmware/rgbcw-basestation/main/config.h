// config.h — base-station tunables.

#ifndef BASE_CONFIG_H
#define BASE_CONFIG_H

#include "driver/uart.h"

// ---- host link transport ----------------------------------------------------
// The protocol (COBS+CRC framing) is transport-agnostic; only the byte I/O in
// hostlink_io.c changes. Select one:
//   HOSTLINK_UART — dev-board USB-UART bridge on UART0 (needs a bridge chip)
//   HOSTLINK_USJ  — the S3's built-in native USB (USB-Serial-JTAG), no bridge
//   HOSTLINK_TINYUSB — native USB-OTG CDC via TinyUSB (lowest latency; TODO)
#define HOSTLINK_UART     0
#define HOSTLINK_USJ      1
#define HOSTLINK_TINYUSB  2
#ifndef HOSTLINK_TRANSPORT
#define HOSTLINK_TRANSPORT HOSTLINK_USJ
#endif

// UART transport settings (only used when HOSTLINK_TRANSPORT == HOSTLINK_UART).
#define HOST_UART        UART_NUM_0
#define HOST_UART_BAUD   921600
#define HOST_UART_TX_PIN 43        // S3 default U0TXD
#define HOST_UART_RX_PIN 44        // S3 default U0RXD

// ---- radio defaults (host can override at runtime) --------------------------
// Channel must match the bulb's WIFI_CHANNEL. The shipped bulb default is 1.
#define DEFAULT_CHANNEL   1
// 0x0B = WIFI_PHY_RATE_6M — best all-round rate from the bench probe:
// ~1133 pps ceiling at ~0.3% loss, most robust OFDM rate. Use 0x03 (11M) for
// near-zero loss when the rate stays under ~700 pps.
#define DEFAULT_RATE_CODE 0x0B

// Source address / BSSID of our beacons (addr2/addr3). Arbitrary but stable.
#define BASE_BSSID { VENDOR_OUI_0, VENDOR_OUI_1, VENDOR_OUI_2, 0x00, 0x00, 0x01 }

// ---- TX pump ----------------------------------------------------------------
#define TX_QUEUE_DEPTH      16     // shallow-ish: buffering adds latency; drops = backpressure
#define TX_INFLIGHT_WINDOW  4      // frames allowed in flight (pipelined, no queue overflow)
#define TX_STALL_GUARD_US   5000   // give up waiting on a tx-done after this
#define TX_RETRY_MAX        8      // retries on transient ESP_ERR_WIFI_NO_MEM
#define TX_PUMP_CORE        1      // pin the pump off the wifi/host core (core 0)

// ---- stand-alone channel-probe mode ----------------------------------------
// 1 = diagnostic image: measure.c owns the radio + USB console (raw "BEGIN"),
// NO hostlink/txpump/lights. Used for channel-survey runs; 0 = production.
#define ARC_MEASURE_MODE 0

#endif  // BASE_CONFIG_H
