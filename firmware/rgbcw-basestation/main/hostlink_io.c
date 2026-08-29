// hostlink_io.c — UART / native-USB byte transport (selected in config.h).

#include "hostlink_io.h"

#include "freertos/FreeRTOS.h"
#include "config.h"

#if HOSTLINK_TRANSPORT == HOSTLINK_UART
// ---------------------------------------------------------------- UART bridge
#include "driver/uart.h"

void hostlink_io_init(void) {
    uart_config_t uc = {
        .baud_rate = HOST_UART_BAUD,
        .data_bits = UART_DATA_8_BITS,
        .parity    = UART_PARITY_DISABLE,
        .stop_bits = UART_STOP_BITS_1,
        .flow_ctrl = UART_HW_FLOWCTRL_DISABLE,
        .source_clk = UART_SCLK_DEFAULT,
    };
    uart_param_config(HOST_UART, &uc);
    uart_set_pin(HOST_UART, HOST_UART_TX_PIN, HOST_UART_RX_PIN,
                 UART_PIN_NO_CHANGE, UART_PIN_NO_CHANGE);
    uart_driver_install(HOST_UART, 4096, 0, 0, NULL, 0);
}

int hostlink_io_read(uint8_t *buf, size_t maxlen) {
    int n = uart_read_bytes(HOST_UART, buf, 1, portMAX_DELAY);
    if (n <= 0) return 0;
    size_t avail = 0;
    uart_get_buffered_data_len(HOST_UART, &avail);
    if (avail > 0) {
        size_t want = avail < maxlen - 1 ? avail : maxlen - 1;
        int m = uart_read_bytes(HOST_UART, buf + 1, want, 0);
        if (m > 0) n += m;
    }
    return n;
}

void hostlink_io_write(const uint8_t *buf, size_t len) {
    uart_write_bytes(HOST_UART, (const char *)buf, len);
}

#elif HOSTLINK_TRANSPORT == HOSTLINK_USJ
// -------------------------------------------------- native USB (USB-Serial-JTAG)
// No bridge chip, no external PHY. Requires CONFIG_ESP_CONSOLE_NONE (so the
// console doesn't also own the peripheral). Flash over the UART/bridge port.
#include "driver/usb_serial_jtag.h"

void hostlink_io_init(void) {
    usb_serial_jtag_driver_config_t cfg = USB_SERIAL_JTAG_DRIVER_CONFIG_DEFAULT();
    cfg.rx_buffer_size = 1024;
    cfg.tx_buffer_size = 1024;
    usb_serial_jtag_driver_install(&cfg);
}

int hostlink_io_read(uint8_t *buf, size_t maxlen) {
    int n = usb_serial_jtag_read_bytes(buf, 1, portMAX_DELAY);
    if (n <= 0) return 0;
    int m = usb_serial_jtag_read_bytes(buf + 1, maxlen - 1, 0);  // drain, no wait
    if (m > 0) n += m;
    return n;
}

void hostlink_io_write(const uint8_t *buf, size_t len) {
    usb_serial_jtag_write_bytes(buf, len, portMAX_DELAY);
}

#else
#error "HOSTLINK_TRANSPORT: HOSTLINK_TINYUSB not implemented yet"
#endif
