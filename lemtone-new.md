# Lemtone

A device-independent color space for multi-primary lights (RGB, RGBW, RGBCW, single-emitter dimmers, gelled sources). A **Lemtone** is an intent; each bulb resolves the same intent to its own channels, so a code looks identical across brands and degrades gracefully on limited hardware.

## The target

A Lemtone is three values:

| field | meaning |
|---|---|
| **chromaticity** | CIE xy (the color). CCT or hue/sat are conveniences; whites are xy on the blackbody locus. |
| **brightness** | Luminance in reference units. `1.0` = a reference anchor (the brightest a pure color reaches); values **>1** are legal for the extra output of white channels (scene-referred, scRGB-style). |
| **fidelity** | The spectrum used to realize the color: `0` = narrow-band (vivid, low CRI), `1` = broadband (natural, high CRI). |

## Resolution (target → channels)

Each bulb has a **profile**: the measured `XYZ` (and SPD) of every channel. Output is `Σ dᵢ·XYZᵢ` — 3 tristimulus equations, N channels, so `N−3` spare degrees of freedom.

- **Fidelity** consumes one DOF. Fixing a white-level scalar `w`, the R/G/B duties that still hit the exact target come from inverting the 3×3 primary matrix. Feasible `w` runs over `[w_min, w_max]` (where no duty leaves 0–1); fidelity picks `w = w_min + f·(w_max − w_min)`. Two settings give the *same* xy — metamers, different spectra. Fidelity only has room on unsaturated colors (at a gamut vertex `w_min = w_max`).
- **Brightness** is honored. If a saturated color is requested brighter than that hue can physically glow, the output **desaturates toward white** to keep the level (deep red → brighter pink), and the drift is reported. It never silently dims.

Whites are just colors on the blackbody locus; room lighting is the same model at high fidelity. Fewer channels shrink the reachable set but never change the target format.

## Device degradation — hue-aware fail-dark

A bulb that cannot reach the requested color renders its best attempt **unless the attempt would be a wrong color**, in which case it goes **dark** rather than pollute a scene. The rule: *under-saturation is (mostly) free; a wrong hue is not.*

Work in CIE 1976 **u′v′**. Let `p` be the bulb's nearest reachable chromaticity, `W` the white point, `T` the target.

```
hueGap(T, p):
  dir  = T − W ;  len = |dir|                      # target hue ray + chroma
  if len < 0.01:            return duv(T, p)        # near-neutral target: judge by full distance
  along = (p−W)·dir/len                             # reach toward the target's hue
  perp  = |(p−W) ⟂ dir/len|                         # hue error (sideways off the ray)
  if along < 0:             return duv(T, p)        # opposite tint (warm-for-cool) = full miss
  radial = max(0, (len − along) − FREE)             # excess washout, past a free allowance
  return hypot(perp, radial)
```

**Decision:** `hueGap(T, p) > HT` → **dark**. Otherwise render best-effort (honor brightness; drift toward white only for lumens, which stays in-hue).

Geometrically, the "render" zone is a thin capsule along the white→target ray: `±HT` wide, extending inward toward white by ~`FREE` (under-saturation is cheap), cut off at the white point and on the opposite tint. So a bulb straining at its own gamut edge in the right hue renders (out of spec on depth); a bulb reaching for a color it has no business making — including a pale white standing in for a saturated color — goes dark.

**Constants:** `HT = 0.040` (fail-dark threshold, u′v′), `FREE = 0.05` (free under-saturation), near-neutral guard `len < 0.01`.

## Reporting

Every resolution returns the achieved brightness and the actual output chromaticity, so a caller always knows how far a bulb fell from the request (or that it went dark) — capability-awareness is the caller's, faithful reporting is the model's.

## Precedents

Multiprimary metameric decomposition (the solve) · GCR / white-component replacement (fidelity) · CIE xyY device-independent target with per-device gamut, à la Philips Hue (architecture) · scRGB scene-referred extended range (brightness >1) · CCT via Robertson 1968.
