// measure.h — stand-alone channel-probe mode entry point (ARC_MEASURE_MODE=1).

#ifndef BASE_MEASURE_H
#define BASE_MEASURE_H

#ifdef __cplusplus
extern "C" {
#endif

// Start the measurement task. Called from app_main only when
// ARC_MEASURE_MODE is enabled; otherwise unused.
void measure_start(void);

#ifdef __cplusplus
}
#endif

#endif // BASE_MEASURE_H