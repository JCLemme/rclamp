// hostlink.h — framed binary command protocol over the wired host link.

#ifndef BASE_HOSTLINK_H
#define BASE_HOSTLINK_H

// Install the transport, spawn the RX/dispatch task. Call after radio + txpump
// start. `name` is the memorized identity loaded from NVS (reported in PONG).
void hostlink_start(const char *name);

#endif  // BASE_HOSTLINK_H
