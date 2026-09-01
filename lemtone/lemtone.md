# Lemtone° — a device-independent colorspace for RGBCW light

**Source of truth:** `lemtone.html` (canonical JavaScript implementation). This document
formalizes the algorithm extracted from it. Reference implementations: `lemtone.html` (JS,
canonical), `lemtone.py` (independent numpy port).

A **Lemtone target** is a device-independent triple — *chromaticity · brightness · fidelity*
— resolved to five per-channel duties (R/G/B/C/W), so the same target reads identically across
bulbs and brands. Brightness is guaranteed: a color too saturated to reach the requested level
desaturates toward white rather than going dim, and the drift is reported. Whites are colors on
the blackbody locus; room lighting is the same model at high fidelity.

---

## 1. Target and units

A target is `(p, B, f)` with

- `p = (x, y)` — CIE 1931 chromaticity (the requested color),
- `B` — brightness in **ref units**; one ref is the green channel's luminance ceiling,
  `ANCHOR = 0.40` (Y of the maxed G primary). Requested luminance `Yreq = B · ANCHOR`,
- `f ∈ [0, 1]` — **fidelity**: selects the metamer among every mix that hits the exact
  chromaticity and luminance. `f = 0` = least white (narrow spikes, vivid, low CRI);
  `f = 1` = most white (broadband, natural, high CRI).

Output: duties `d = (d_R, d_G, d_B, d_C, d_W) ∈ [0, 1]⁵`, plus derived metrics (XYZ, SPD, xy,
drift, CCT, rendering score) and a resolution `mode ∈ {hold, drift, clamp}`.

## 2. Spectral foundation

Wavelength grid: `L0 = 380` nm to `L1 = 730` nm, step `DL = 5` nm → **71 samples**.

Color matching functions: CIE 1931 2° CMFs via the Wyman analytic approximation — a sum of
*asymmetric* Gaussians `G(x; μ, s1, s2) = exp(−½((x−μ)/s)²)` with `s = s1` if `x < μ` else `s2`:

| | term | μ | s1 | s2 |
|---|---|---|---|---|
| x̄ | +1.056 | 599.8 | 37.9 | 31.0 |
| x̄ | +0.362 | 442.0 | 16.0 | 26.7 |
| x̄ | −0.065 | 501.1 | 20.4 | 26.2 |
| ȳ | +0.821 | 568.8 | 46.9 | 40.5 |
| ȳ | +0.286 | 530.9 | 16.3 | 31.1 |
| z̄ | +1.217 | 437.0 | 11.8 | 36.0 |
| z̄ | +0.681 | 459.0 | 26.0 | 13.8 |

SPD → XYZ is a rectangle sum scaled by the step:

```
X = DL · Σᵢ sᵢ·x̄ᵢ,  Y = DL · Σᵢ sᵢ·ȳᵢ,  Z = DL · Σᵢ sᵢ·z̄ᵢ
```

Chromaticity: `xy = (X/(X+Y+Z), Y/(X+Y+Z))`; degenerate (S ≤ 0) → `(0,0)`.

## 3. Channel response model

Each of the five channels has a modeled spectral power distribution (SPD) and a luminance
ceiling:

| ch | key | SPD model | bandwidth/intensity | maxLum (Y) |
|---|---|---|---|---|
| R | red | Gaussian μ=625 nm | σ=11 | 0.25 |
| G | green | Gaussian μ=525 nm | σ=15 | 0.40 |
| B | blue | Gaussian μ=460 nm | σ=12 | 0.12 |
| C | cool white | Planckian 6500 K, peak-normalized | — | 1.00 |
| W | warm white | Planckian 2700 K, peak-normalized | — | 1.00 |

Planck: `S(λ) = λ⁻⁵ / (exp(1.4388e7 / (λ·T)) − 1)` (λ in nm). Each raw spectrum is scaled by
`k = maxLum / Y(raw)` so the scaled channel's Y equals its maxLum exactly. `ANCHOR = G.maxLum = 0.40`.

## 4. Forward mapping and degrees of freedom

Output is linear in the duties:

```
XYZ = d_R·Pr + d_G·Pg + d_B·Pb + d_C·Pc + d_W·Pw        (Pr…Pw = channel XYZ at full duty)
```

Three equations in five unknowns → two free degrees of freedom. Lemtone parameterizes them as
`lam` (overall luminance scale) and `w` (white level). With chromaticity `p` expressed at unit
luminance, `u(p) = (x/y, 1, (1−x−y)/y)`:

**White axis.** C and W define a line in xy; `β(p)` is the clamped projection of `p` onto the
C–W segment:

```
β = clamp01( (p − C) · (W − C) / |W − C|² )
```

The effective white vector at `β` is `weff(β) = (1−β)·Pc + β·Pw`, realized by duties
`d_C = w(1−β)`, `d_W = w·β`.

**RGB residual.** Let `A = [Pr Pg Pb]⁻¹` (3×3 inverse of the RGB XYZ matrix). The RGB duties
that hit `p` at scale `lam` minus the white's contribution:

```
c1 = A · u(p)            RGB duties at zero white (unit scale)
c2 = A · weff(β)         RGB correction per unit white level
r = lam·c1ᵣ − w·c2ᵣ      (same for g, b)
```

**Feasibility.** A mix `(lam, w)` is valid iff all five duties lie in `[0, 1]`. For a fixed
`p`, each channel contributes linear bounds in `lam` and `w`; intersecting them plus `0 ≤ w ≤ 1`
(through `c = w(1−β)`, `wCh = w·β` being capped at 1) gives the feasible region.

## 5. Solver

Precompute per target `prep(p) = {β, c1, c2}`.

**`feasibleWe(p, Yreq)`** — scan `w = 0..1` in **300 steps**; at each, test `dutiesFor` at
`lam = Yreq`; collect the discrete feasible set → interval `[w_lo, w_hi]` (or none).

**`hitAt(p, Yreq, f)`** — `w = w_lo + f·(w_hi − w_lo)`; return duties (fallback `w_lo`).

**`maxLumAt(p)`** — luminance ceiling at chromaticity `p`: scan `w = 0..1` in **60 steps**;
per step the maximal feasible `lam` is `hi = minᵢ upperBoundᵢ(w)` with lower bounds
`lo = maxᵢ lowerBoundᵢ(w)` (per channel: `lam ∈ [w·c2ᵢ/c1ᵢ, (1 + w·c2ᵢ)/c1ᵢ]`, sign-flipped when
`c1ᵢ < 0`, unconstrained when `|c1ᵢ| < 1e-9`); feasible iff `hi ≥ lo` and `hi > 0`. Best overall
`hi` → `{Y: hi, duties}`.

**`solve(target, Yreq, f)`** — decision tree:

1. `hitAt(target, Yreq, f)` valid → **`hold`**: exact color, exact brightness.
2. Else walk **70 steps** from `target` toward D65 white `W₀ = (0.3127, 0.3290)` on a straight
   xy segment (`pₛ = target + (W₀ − target)·s/70`); first `hitAt(pₛ, Yreq, f)` that resolves →
   **`drift`**: brightness held, hue desaturated toward white by the reported Δ. Along the walk,
   track the best `maxLumAt(pₛ)` found.
3. Nothing feasible → **`clamp`**: emit the best maxLum duties found (brightness ceiling, hue
   nearest reachable).

**`finalize(d, Yreq, mode, target)`** — reconstruct XYZ and the 71-sample output SPD
(`spd = Σ dᵢ·spdᵢ`); metrics:

- `achievedY = XYZ[1]`, `requestedY = Yreq`,
- `drift` = Euclidean xy distance between output chromaticity and the *requested* target,
- `cct` = McCamy: `n = (x − 0.3320)/(0.1858 − y)`;
  `CCT = 449n³ + 3525n² + 6823.3n + 5520.33 [K]`,
- `rendering` = spectral fidelity vs. an ideal blackbody of the same CCT:
  `ref = normArea(Planck(clamp01(cct, 1800, 9000)))`, `s = normArea(spd)` (area-normalized);
  `err = RMSE(ref, s)` over all 71 samples;
  `score = clamp01(100·(1 − 9·err))`.

## 6. Lemtone code string

Human/API serialization of a target (not of the resolved duties):

- `{CCT}K · B{b} · F{f}` for near-white: `sat < 0.05`,
- `H{ddd} S{ss} · B{b} · F{f}` otherwise — `H` = hue angle in degrees
  (`atan2(y − 0.3290, x − 0.3127)`, 0–360), `S` = saturation = ratio of the target's distance
  from D65 to the distance of the gamut edge at that hue angle (≤ 100%), `b` = brightness ref
  (one decimal), `f` = fidelity percent.

Examples: `2700K · B2.0 · F100`, `H120 S080 · B1.5 · F050`.

## 7. Gamut handling

The RGB triangle (vertices = R/G/B chromaticities) is the colorful gamut; `clampToGamut(p)`
projects a point onto it via barycentric coordinates (negative weights → 0, renormalized).
`gamutEdgeAt(θ)` casts a ray from D65 at angle θ and intersects the triangle. UI input is
clamped; the solver additionally handles the *luminance* ceiling via drift/clamp (§5).

## 8. Notes on interpretation

- Fidelity has nothing to choose at fully saturated targets: any white shifts the chromaticity
  and would require out-of-range RGB duties, so `[w_lo, w_hi]` collapses to a point. Its
  influence grows as the target moves toward white.
- `maxLumAt` samples 60 white levels rather than finding the exact optimum; `feasibleWe`
  samples 300. These resolutions are part of the canonical algorithm and are replicated in the
  port for output equivalence (the achieved luminance/interval may underestimate the
  continuous optimum by at most one sample step).
- The drift walk steps in equal fractions of the *xy distance* to D65 (`t = s/70`); when
  `target == W₀` the step degenerates and the port reuses `target` directly (canonical JS would
  produce NaN; unreachable in practice because white at any feasible `Yreq` resolves at step 0).

## 9. Implementations

| file | role | language |
|---|---|---|
| `lemtone.html` | canonical, interactive | JavaScript |
| `lemtone.py` | independent reference port (vectorized, numpy) | Python |

`lemtone.py` is a clean-room structural interpretation of this spec: same physical model,
same solver decisions and sweep resolutions, vectorized over the white-level grid and spectral
samples. CLI: `python3 lemtone.py --xy 0.38 0.38 --br 1.2 --fid 0.6` prints the resolved
result as JSON (all five duties plus metrics); `--vectors in.json --out out.json` batch mode
for benchmarking.

## 10. Performance — the cost of manipulating targets

Lemtone targets are meant to be **manipulated at runtime**: shaders sweep hue across the
gamut, desaturate toward white, interpolate chromaticity, build hue wheels, and so on. That
means targets get created, mutated, and re-resolved continuously, so the compute cost of the
colorspace's own operations is a design property of the abstraction, not an implementation
afterthought. Two costs matter: **resolving** a target to duties, and computing the
**derived metrics** (CCT, rendering, Δuv).

Cost model (single CPU thread, reference interpreter; the absolute times are indicative of
this machine — the *ratios* are the design signal):

| operation | ~cost | note |
|---|---|---|
| resolve `(xy, B, f) → duties` | ~33 µs | dominated by the fixed-resolution sweeps: `feasibleWe` (300 white-steps), `maxLumAt` (60), and up to 70 `hitAt` re-solves in the drift walk |
| CCT — McCamy | ~0.1 µs | effectively free; singular at `y ≈ 0.1858` |
| CCT — precomputed locus (table / polyline) | ~1–4 µs | Robertson or a dense `u′v′` nearest-locus evaluation |
| CCT — *direct* locus minimization | ~400 µs | **~12× a full resolve**; recomputes the Planckian per call |
| Δuv | ~free | falls out of any locus-based CCT |

Design consequences (why the spec cares):

- **There is no closed-form inverse.** Resolving a target always pays the sweep costs;
  nothing shortens them. When manipulating a small set of targets (e.g. holding a hue wheel),
  resolve each `(xy, B, f)` once and cache the duties — only re-resolve when the target
  actually changes.
- **Resolution is independent of the derived metrics.** The duty solve never calls CCT, so
  keeping CCT off the manipulation path costs nothing in the resolve.
- **Locus CCT must be precomputed, never minimized per call.** The *definition* — the nearest
  point on the model's blackbody locus in CIE 1976 `u′v′` (§5) — is exact but expensive to
  evaluate directly (~400 µs ≈ 12× a resolve). Implementations SHOULD materialize the model's
  locus once and evaluate CCT against it in the µs class. A precomputed locus is an
  **optimization of the definition, not a different definition**: the spec pins what CCT is
  and how closely an implementation must match it (on-locus, within fractional mired), never a
  particular table.
- **The locus is a property of the color matching functions alone** — not of a target, and not
  of the channel set. One global precompute per CMF model is shared by every manipulation.
- **Δuv is the honest companion.** For saturated colors, "temperature of the nearest
  blackbody" is numerically well-defined but far from any real blackbody; report Δuv alongside
  so the number carries its own credibility (§8). It adds negligible cost on top of a
  locus-based CCT.
