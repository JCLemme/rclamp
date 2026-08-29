idf_component_register(
    SRCS
        "app_main.c"
        "framing.c"
        "radio.c"
        "beacon.c"
        "txpump.c"
        "hostlink.c"
        "hostlink_io.c"
        "settings.c"
        "measure.c"
    INCLUDE_DIRS "."
    REQUIRES esp_wifi nvs_flash esp_timer esp_event driver
)
