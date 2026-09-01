#!/usr/bin/env python3
"""Lemtone: device-independent colorspace for multi-primary lights.

Independent numpy port of the model in lemtone.md, canonically implemented in
lemtone.html (JS). Target = (CIE xy, brightness in ref units where 1 ref =
ANCHOR = 0.40 Y, fidelity f in [0,1]). Per-bulb profile: measured XYZ/SPD of
each emitter; resolution inverts the 3x3 primary matrix along a feasible white
interval, honor brightness (desaturate toward white, reported as drift), and
fail dark on wrong hue (hue-aware threshold HT in u'v'). Output: duties +
metrics (XYZ, SPD, xy, achievedY, requestedY, drift, Robertson CCT, natural
rendering score) + mode: hold | drift | clamp | mono | dark.

CLI:
  python3 lemtone.py --bulb Aurora --xy 0.38 0.38 --br 1.2 --fid 0.6
  python3 lemtone.py --vectors in.json --out out.json
"""
from __future__ import annotations

import argparse
import json
import math
import sys

import numpy as np

L0, L1, DL = 380.0, 730.0, 5.0
N_SAMPLES = round((L1 - L0) / DL) + 1  # 71
LAM = np.arange(L0, L1 + 1e-9, DL)

# CIE 1931 CMFs, Wyman analytic asymmetric-Gaussian approximation
# (coefficient, mu, s1, s2, channel); G(x) uses s1 when x<mu else s2.
_CMF = [
    (1.056, 599.8, 37.9, 31.0, "x"),
    (0.362, 442.0, 16.0, 26.7, "x"),
    (-0.065, 501.1, 20.4, 26.2, "x"),
    (0.821, 568.8, 46.9, 40.5, "y"),
    (0.286, 530.9, 16.3, 31.1, "y"),
    (1.217, 437.0, 11.8, 36.0, "z"),
    (0.681, 459.0, 26.0, 13.8, "z"),
]


def _asym_gauss(x, mu, s1, s2):
    s = np.where(x < mu, s1, s2)
    return np.exp(-0.5 * ((x - mu) / s) ** 2)
_XBAR = np.zeros(N_SAMPLES)
_YBAR = np.zeros(N_SAMPLES)
_ZBAR = np.zeros(N_SAMPLES)
for _coef, _mu, _s1, _s2, _ch in _CMF:
    _g = _coef * _asym_gauss(LAM, _mu, _s1, _s2)
    if _ch == "x":
        _XBAR += _g
    elif _ch == "y":
        _YBAR += _g
    else:
        _ZBAR += _g

_C2 = 1.4388e7  # Planck c2 in nm.K


def _planck_spd(t_kelvin):
    return LAM**-5 / (np.exp(_C2 / (LAM * t_kelvin)) - 1.0)


def _gauss_spd(mu, sig):
    return np.exp(-0.5 * ((LAM - mu) / sig) ** 2)


def _gel_spd(base_cct, center, sig, floor):
    return _planck_spd(base_cct) * (np.exp(-0.5 * ((LAM - center) / sig) ** 2) + floor)


def spd_to_xyz(s):
    return DL * np.array(
        [float(np.dot(s, _XBAR)), float(np.dot(s, _YBAR)), float(np.dot(s, _ZBAR))]
    )


def xy_of(xyz):
    s = xyz[0] + xyz[1] + xyz[2]
    return np.array([xyz[0] / s, xyz[1] / s]) if s > 0 else np.array([0.0, 0.0])


WHITE = np.array([0.3127, 0.3290])  # D65 anchor (drift target, hue ray origin)
ANCHOR = 0.40                       # one brightness ref unit

HT = 0.040   # fail-dark threshold in u'v'
FREE = 0.05  # free under-saturation allowance in u'v'
NEAR = 0.01  # near-neutral guard on the target hue ray length


def uvp(p):
    d = -2.0 * p[0] + 12.0 * p[1] + 3.0
    return 4.0 * p[0] / d, 9.0 * p[1] / d


def duv(a, b):
    A = uvp(a)
    B = uvp(b)
    return math.hypot(A[0] - B[0], A[1] - B[1])


def dist(a, b):
    return math.hypot(a[0] - b[0], a[1] - b[1])
# Robertson (1968) isotemperature table: rows [mired, u, v, slope], 0..600 mired.
# Same as the canonical JS `ROBERTSON` in lemtone.html.
_ROBERTSON = [
    [0, 0.18006, 0.26352, -0.24341], [10, 0.18066, 0.26589, -0.25479],
    [20, 0.18133, 0.26846, -0.26876], [30, 0.18208, 0.27119, -0.28539],
    [40, 0.18293, 0.27407, -0.30470], [50, 0.18388, 0.27709, -0.32675],
    [60, 0.18494, 0.28021, -0.35156], [70, 0.18611, 0.28342, -0.37915],
    [80, 0.18740, 0.28668, -0.40955], [90, 0.18880, 0.28997, -0.44278],
    [100, 0.19032, 0.29326, -0.47888], [125, 0.19462, 0.30141, -0.58204],
    [150, 0.19962, 0.30921, -0.70471], [175, 0.20525, 0.31647, -0.84901],
    [200, 0.21142, 0.32312, -1.01820], [225, 0.21807, 0.32909, -1.21680],
    [250, 0.22511, 0.33439, -1.45120], [275, 0.23247, 0.33904, -1.72980],
    [300, 0.24010, 0.34308, -2.06370], [325, 0.24792, 0.34655, -2.46810],
    [350, 0.25591, 0.34951, -2.96410], [375, 0.26400, 0.35200, -3.58140],
    [400, 0.27218, 0.35407, -4.36330], [425, 0.28039, 0.35577, -5.37620],
    [450, 0.28863, 0.35714, -6.72620], [475, 0.29685, 0.35823, -8.59550],
    [500, 0.30505, 0.35907, -11.3240], [525, 0.31320, 0.35968, -15.6280],
    [550, 0.32129, 0.36011, -23.3250], [575, 0.32931, 0.36038, -40.7700],
    [600, 0.33724, 0.36051, -116.450],
]


def cct_of(p):
    """Robertson CCT in Kelvin from CIE 1931 xy (exact canonical JS algorithm)."""
    x, y = p[0], p[1]
    den = -2.0 * x + 12.0 * y + 3.0
    u = 4.0 * x / den
    v = 6.0 * y / den
    last_dt = 0.0
    for i in range(1, 31):
        r = _ROBERTSON[i]
        n = math.sqrt(1.0 + r[3] * r[3])
        du = 1.0 / n
        dv = r[3] / n
        dt = -(u - r[1]) * dv + (v - r[2]) * du
        if dt <= 0.0 or i == 30:
            if dt > 0.0:
                dt = 0.0
            dt = -dt
            f = 0.0 if i == 1 else dt / (last_dt + dt)
            return 1e6 / (_ROBERTSON[i - 1][0] * f + r[0] * (1.0 - f))
        last_dt = dt
    return float("nan")


def _norm_area(a):
    s = float(a.sum()) or 1.0
    return a / s


def _render_score(spd, xy):
    """100*(1 - 9*RMSE) vs the area-normalized blackbody of the same CCT."""
    cct = cct_of(xy)
    cct = 4000.0 if not math.isfinite(cct) else cct
    cct = min(9000.0, max(1800.0, cct))
    ref = _norm_area(_planck_spd(cct))
    s = _norm_area(spd)
    err2 = 0.0
    for i in range(N_SAMPLES):
        err2 += (s[i] - ref[i]) ** 2
    err = math.sqrt(err2 / N_SAMPLES)
    return max(0.0, min(100.0, 100.0 * (1.0 - err * 9.0)))
def _bary(p, tri):
    (x1, y1), (x2, y2), (x3, y3) = tri
    det = (y2 - y3) * (x1 - x3) + (x3 - x2) * (y1 - y3)
    a = ((y2 - y3) * (p[0] - x3) + (x3 - x2) * (p[1] - y3)) / det
    b = ((y3 - y1) * (p[0] - x3) + (x1 - x3) * (p[1] - y3)) / det
    return a, b, 1.0 - a - b


def clamp_tri(p, tri):
    """Project p onto the triangle; identity when p is inside."""
    a, c = _bary(p, tri)[0], _bary(p, tri)[1]
    d = 1.0 - a - c
    if a >= 0.0 and c >= 0.0 and d >= 0.0:
        return np.array(p, dtype=float)
    bc = np.array([max(0.0, a), max(0.0, c), max(0.0, d)], dtype=float)
    s = bc[0] + bc[1] + bc[2]
    bc = bc / s
    return np.array([bc[0] * tri[0][0] + bc[1] * tri[1][0] + bc[2] * tri[2][0],
                     bc[0] * tri[0][1] + bc[1] * tri[1][1] + bc[2] * tri[2][1]])


def gamut_edge_at(theta, tri, white=WHITE):
    """Gamut edge point at angle theta (radians) around the white anchor."""
    dx, dy = math.cos(theta), math.sin(theta)
    best, best_t = None, None
    for i in range(3):
        a, b = tri[i], tri[(i + 1) % 3]
        ex, ey = b[0] - a[0], b[1] - a[1]
        det = dx * (-ey) - (-ex) * dy
        if abs(det) < 1e-12:
            continue
        rx, ry = a[0] - white[0], a[1] - white[1]
        t = (rx * (-ey) - (-ex) * ry) / det
        u = (dx * ry - dy * rx) / det
        if t > 1e-6 and -1e-6 <= u <= 1 + 1e-6:
            if best is None or t < best_t:
                best = white + t * np.array([dx, dy])
                best_t = t
    return np.array(best) if best is not None else white.copy()


def _inv3(m):
    """3x3 inverse with the exact canonical JS arithmetic."""
    a, b, c = m[0]
    d, e, f = m[1]
    g, h, i = m[2]
    A = e * i - f * h
    B = -(d * i - f * g)
    C = d * h - e * g
    det = a * A + b * B + c * C
    D = -(b * i - c * h)
    E = a * i - c * g
    F = -(a * h - b * g)
    G = b * f - c * e
    H = -(a * f - c * d)
    I = a * e - b * d
    return np.array([[A / det, D / det, G / det],
                     [B / det, E / det, H / det],
                     [C / det, F / det, I / det]])


def _mul3(m, v):
    return (m[0, 0] * v[0] + m[0, 1] * v[1] + m[0, 2] * v[2],
            m[1, 0] * v[0] + m[1, 1] * v[1] + m[1, 2] * v[2],
            m[2, 0] * v[0] + m[2, 1] * v[1] + m[2, 2] * v[2])
class Channel:
    """One emitter: SPD scaled so its Y equals max_lum, plus its XYZ and xy."""

    __slots__ = ("key", "spd", "xyz", "xy", "max_lum", "label")

    def __init__(self, key, raw_spd, max_lum, label):
        self.key = key
        self.max_lum = max_lum
        self.label = label
        y_raw = float(np.dot(raw_spd, _YBAR) * DL)
        k = max_lum / y_raw
        self.spd = raw_spd * k
        self.xyz = spd_to_xyz(self.spd)
        self.xy = xy_of(self.xyz)


class Bulb:
    """A light type: per-emitter profile + capabilities + the solver."""

    def __init__(self, name, klass, defs, caps):
        self.name = name
        self.klass = klass
        self.caps = caps
        self.ch = {}  # key -> Channel, insertion-ordered (canonical duty order)
        for key, d in defs.items():
            raw = self._raw_spd(d)
            label = ("%sK+gel" % d["gel"]["base_cct"] if "gel" in d
                     else "%sK" % d["cct"] if "cct" in d
                     else "%dnm" % d["wl"])
            self.ch[key] = Channel(key, raw, d["maxLum"], label)
        self.chan = list(self.ch.keys())
        self.rgb = bool(caps.get("rgb", False))
        self.white_mode = caps.get("white")  # "cw" | "w" | None
        self.mono = caps.get("mono")         # channel key for mono bulbs
        if self.rgb:
            xyz = np.column_stack([self.ch[k].xyz for k in ("R", "G", "B")])
            self.ainv = _inv3(xyz)
            self.tri = np.array([self.ch["R"].xy, self.ch["G"].xy, self.ch["B"].xy])
            self.cxy = self.ch["C"].xy if "C" in self.ch else None
            self.wxy = self.ch["W"].xy if "W" in self.ch else None

    @staticmethod
    def _raw_spd(d):
        if "gel" in d:
            return _gel_spd(d["gel"]["base_cct"], d["gel"]["center"],
                            d["gel"]["sig"], d["gel"]["floor"])
        if "cct" in d:
            return _planck_spd(d["cct"])
        return _gauss_spd(d["wl"], d.get("sig", 12.0))

    # -- per-target preparation -------------------------------------------

    def _beta_proj(self, p):
        """Clamped projection of p onto the cool->warm xy segment."""
        dx = self.wxy[0] - self.cxy[0]
        dy = self.wxy[1] - self.cxy[1]
        t = ((p[0] - self.cxy[0]) * dx + (p[1] - self.cxy[1]) * dy) / (dx * dx + dy * dy)
        return min(1.0, max(0.0, t))

    def _prep_dev(self, p):
        u = (p[0] / p[1], 1.0, ((1.0 - p[0]) - p[1]) / p[1])
        beta, weff, has_w = 0.0, np.zeros(3), False
        if self.white_mode == "cw":
            beta = self._beta_proj(p)
            weff = np.array([(1.0 - beta) * self.ch["C"].xyz[0] + beta * self.ch["W"].xyz[0],
                             (1.0 - beta) * self.ch["C"].xyz[1] + beta * self.ch["W"].xyz[1],
                             (1.0 - beta) * self.ch["C"].xyz[2] + beta * self.ch["W"].xyz[2]])
            has_w = True
        elif self.white_mode == "w":
            beta = 1.0
            weff = np.array([self.ch["W"].xyz[0], self.ch["W"].xyz[1], self.ch["W"].xyz[2]])
            has_w = True
        c1 = _mul3(self.ainv, u)
        c2 = _mul3(self.ainv, weff) if has_w else (0.0, 0.0, 0.0)
        return {"beta": beta, "has_w": has_w, "c1": c1, "c2": c2}
# -- duty resolution ---------------------------------------------------

    @staticmethod
    def _cl(v):
        return min(1.0, max(0.0, v))

    def _duties_rgb(self, lam, we, pp):
        """Duties at (lam, we); None when any duty leaves [-e, 1+e]."""
        r = lam * pp["c1"][0] - we * pp["c2"][0]
        g = lam * pp["c1"][1] - we * pp["c2"][1]
        b = lam * pp["c1"][2] - we * pp["c2"][2]
        cw = pp["has_w"] and self.white_mode == "cw"
        c = we * (1.0 - pp["beta"]) if cw else 0.0
        w = we * pp["beta"] if cw else (we if pp["has_w"] else 0.0)
        e = 1e-6
        if (r < -e or g < -e or b < -e or r > 1.0 + e or g > 1.0 + e
                or b > 1.0 + e or c > 1.0 + e or w > 1.0 + e):
            return None
        d = {"R": self._cl(r), "G": self._cl(g), "B": self._cl(b)}
        if "C" in self.ch:
            d["C"] = self._cl(c)
        if "W" in self.ch:
            d["W"] = self._cl(w)
        return d

    def _duties_rgb_grid(self, lam, we_grid, pp):
        """Vectorized over the white-level grid; per-row (R,G,B,C,W)."""
        c1 = np.asarray(pp["c1"])
        c2 = np.asarray(pp["c2"])
        beta = pp["beta"]
        rgb = lam * c1[None, :] - we_grid[:, None] * c2[None, :]  # (G,3)
        cw = pp["has_w"] and self.white_mode == "cw"
        c = we_grid * (1.0 - beta) if cw else np.zeros_like(we_grid)
        w = we_grid * beta if cw else (we_grid if pp["has_w"] else np.zeros_like(we_grid))
        grid = np.column_stack([rgb, c, w])                        # (G,5)
        e = 1e-6
        valid = ((grid >= -e) & (grid <= 1.0 + e)).all(axis=1)
        out = np.clip(grid, 0.0, 1.0)
        out[~valid] = np.nan
        return out

    def _produce_rgb(self, p, lam, f):
        """Fidelity-selected duties hitting (p, lam) exactly, if feasible.

        White-level interval [w_lo, w_hi] via a 200-step scan of w in [0,1]
        (canonical resolution); w = w_lo + f*(w_hi - w_lo).
        """
        pp = self._prep_dev(p)
        if not pp["has_w"]:
            return self._duties_rgb(lam, 0.0, pp)
        we = np.arange(201) / 200.0
        rows = self._duties_rgb_grid(lam, we, pp)
        idx = np.flatnonzero(~np.isnan(rows[:, 0]))
        if idx.size == 0:
            return None
        lo = float(we[idx[0]])
        hi = float(we[idx[-1]])
        we_sel = lo + f * (hi - lo)
        d = self._duties_rgb(lam, we_sel, pp)
        return d if d is not None else self._duties_rgb(lam, lo, pp)

    def _max_lum_rgb(self, p):
        """Luminance ceiling at chromaticity p; 60-step white scan.

        Per white level, per RGB channel i with A=c1[i], off=w*c2[i]:
          lam must satisfy 0 <= lam*A - off <= 1  ->  lam in [off/A, (1+off)/A]
        (bounds swap when A<0; channel unconstrained in lam when |A|<1e-9,
         feasible in w iff -off in [-1e-6, 1+1e-6]).
        """
        pp = self._prep_dev(p)
        c1 = np.asarray(pp["c1"])
        c2 = np.asarray(pp["c2"])
        we_cap = 1.0 if pp["has_w"] else 0.0
        we = (we_cap * np.arange(61)) / 60.0
        off = we[:, None] * c2[None, :]
        with np.errstate(divide="ignore", invalid="ignore"):
            a = off / c1[None, :]
            bnd = (1.0 + off) / c1[None, :]
        lo_c = np.minimum(a, bnd)
        hi_c = np.maximum(a, bnd)
        az = np.abs(c1) < 1e-9
        if az.any():
            ok_w = (-off >= -1e-6) & (-off <= 1.0 + 1e-6)
            lo_c[:, az] = -np.inf
            hi_c[:, az] = np.inf
            full_valid = ok_w.all(axis=1)
            lo_c[~full_valid] = np.nan
            hi_c[~full_valid] = np.nan
        lo = np.nanmax(lo_c, axis=1)
        hi = np.nanmin(hi_c, axis=1)
        valid = (hi >= lo) & (hi > 0.0) & np.isfinite(hi)
        if not valid.any():
            return {"Y": 0.0, "duties": {}}
        # highest feasible lam; ties -> first in grid order (canonical JS)
        order = np.argsort(-np.where(valid, hi, -np.inf), kind="stable")
        for k in order:
            if not valid[k]:
                break
            lam = float(hi[k])
            d = self._duties_rgb(lam, float(we[k]), pp)
            if d is not None:
                return {"Y": lam, "duties": d}
        return {"Y": 0.0, "duties": {}}
# -- mono bulbs and solve ---------------------------------------------------

    def _produce_mono(self, lam):
        k = self.mono
        kk = min(1.0, lam / self.ch[k].max_lum)
        return {"duties": {k: kk}, "Y": kk * self.ch[k].max_lum}

    def _max_mono(self):
        k = self.mono
        return {"Y": self.ch[k].max_lum, "duties": {k: 1.0}}

    def _max_produce(self, p):
        return self._max_lum_rgb(p) if self.rgb else self._max_mono()

    def _device_project(self, target):
        """Nearest reachable chromaticity + its distance from the target."""
        if self.rgb:
            p = clamp_tri(target, self.tri)
            return p, dist(p, target)
        xy = self.ch[self.mono].xy
        return np.array(xy), dist(xy, target)

    def _off_result(self, target, cap):
        return {"duties": {}, "XYZ": [0.0, 0.0, 0.0],
                "spd": np.zeros(N_SAMPLES).tolist(),
                "xy": np.array(target).tolist(),
                "achievedY": 0.0, "requestedY": 0.0,
                "drift": float(cap), "cct": float("nan"),
                "natural": 0.0, "off": True, "mode": "dark"}

    def _finalize(self, duties, target, lreq, mode, ach_y=None):
        xyz = np.zeros(3)
        spd = np.zeros(N_SAMPLES)
        for key in self.chan:
            dv = duties.get(key, 0.0)
            if not dv:
                continue
            ch = self.ch[key]
            xyz += dv * ch.xyz
            spd += dv * ch.spd
        s = xyz[0] + xyz[1] + xyz[2]
        xy = np.array([xyz[0] / s, xyz[1] / s]) if s > 0 else np.array(target, dtype=float)
        return {
            "duties": dict(duties),
            "XYZ": xyz.tolist(),
            "spd": spd.tolist(),
            "xy": xy.tolist(),
            "achievedY": float(xyz[1]) if ach_y is None else float(ach_y),
            "requestedY": float(lreq),
            "drift": float(dist(xy, target)),
            "cct": cct_of(xy),
            "natural": _render_score(spd, xy),
            "off": False,
            "mode": mode,
        }

    def _drift_solve(self, p0, target, lreq, f, dbud):
        dist_w = dist(p0, WHITE)
        steps = 70
        m0 = self._max_produce(p0)
        best = {"Y": m0["Y"], "duties": m0["duties"]}
        d0 = self._produce_rgb(p0, lreq, f)
        if d0 is not None and lreq <= m0["Y"] + 1e-9:
            return self._finalize(d0, target, lreq, "hold")
        for s in range(1, steps + 1):
            dd = (dist_w * s) / steps
            t = dd / dist_w if dist_w != 0.0 else 0.0
            p = (p0[0] + (WHITE[0] - p0[0]) * t, p0[1] + (WHITE[1] - p0[1]) * t)
            if dist(p, target) > dbud + 1e-9:
                break
            ml = self._max_produce(p)
            if ml["Y"] >= lreq - 1e-9:
                d = self._produce_rgb(p, lreq, f)
                if d is not None:
                    return self._finalize(d, target, lreq, "drift")
            if ml["Y"] > best["Y"]:
                best = {"Y": ml["Y"], "duties": ml["duties"]}
        return self._finalize(best["duties"], target, lreq, "clamp", best["Y"])

    def _current_solve(self, target, lreq, f):
        p, cap = self._device_project(target)
        if self.rgb:
            return self._drift_solve(p, target, lreq, f, float("inf"))
        m = self._produce_mono(lreq)
        return self._finalize(m["duties"], target, lreq, "mono", m["Y"])

    def solve(self, target, lreq, f):
        """Resolve a Lemtone target; hue-aware fail-dark gates the attempt."""
        p, cap = self._device_project(target)
        if hue_gap(target, p) > HT:
            return self._off_result(target, cap)
        return self._current_solve(target, lreq, f)
def hue_gap(target, p):
    """u'v' gap between a target and a reachable chromaticity (spec fail-dark).

    Sideways hue error is full-weight; under-saturation is free up to FREE;
    opposite tint and near-neutral targets fall back to the full distance.
    """
    T = uvp(target)
    Wp = uvp(WHITE)
    P = uvp(p)
    d0 = T[0] - Wp[0]
    d1 = T[1] - Wp[1]
    length = math.hypot(d0, d1)
    if length < NEAR:
        return duv(target, p)
    dn0, dn1 = d0 / length, d1 / length
    r0, r1 = P[0] - Wp[0], P[1] - Wp[1]
    along = r0 * dn0 + r1 * dn1
    perp = r0 * (-dn1) + r1 * dn0
    if along < 0.0:
        return duv(target, p)
    radial = max(0.0, (length - along) - FREE)
    return math.hypot(perp, radial)


# Reference fleet -----------------------------------------------------------

BULBS = [
    Bulb("Aurora", "RGBCW",
         {"R": {"wl": 625.0, "maxLum": 0.25},
          "G": {"wl": 525.0, "maxLum": 0.40},
          "B": {"wl": 460.0, "maxLum": 0.12},
          "C": {"cct": 6500.0, "maxLum": 1.0},
          "W": {"cct": 2700.0, "maxLum": 1.0}},
         {"rgb": True, "white": "cw"}),
    Bulb("Nova", "RGB",
         {"R": {"wl": 635.0, "sig": 12.0, "maxLum": 0.22},
          "G": {"wl": 530.0, "sig": 12.0, "maxLum": 0.42},
          "B": {"wl": 467.0, "sig": 12.0, "maxLum": 0.14}},
         {"rgb": True, "white": None}),
    Bulb("Ember", "2700K dimmer",
         {"W": {"cct": 2700.0, "maxLum": 0.90}},
         {"rgb": False, "mono": "W"}),
    Bulb("Halo", "4000K dimmer",
         {"M": {"cct": 4000.0, "maxLum": 0.95}},
         {"rgb": False, "mono": "M"}),
    Bulb("Fern", "gel-green incand.",
         {"GEL": {"gel": {"base_cct": 2900.0, "center": 535.0, "sig": 38.0,
                           "floor": 0.02},
                   "maxLum": 0.30}},
         {"rgb": False, "mono": "GEL"}),
]

BY_NAME = {b.name: b for b in BULBS}
DEFAULT = BULBS[0]


def _serialize(res):
    out = dict(res)
    out["duties"] = {k: float(v) for k, v in res["duties"].items()}
    return out


def main(argv):
    ap = argparse.ArgumentParser(description="Lemtone colorspace solver")
    ap.add_argument("--bulb", choices=sorted(BY_NAME), default="Aurora")
    ap.add_argument("--xy", nargs=2, type=float, metavar=("X", "Y"))
    ap.add_argument("--br", type=float, help="brightness in ref units")
    ap.add_argument("--fid", type=float, default=1.0, help="fidelity 0..1")
    ap.add_argument("--vectors", help="batch: JSON list of {b,t:[x,y],y,f}")
    ap.add_argument("--out", help="batch: output JSON path")
    args = ap.parse_args(argv)

    if args.vectors is not None:
        with open(args.vectors) as fh:
            vecs = json.load(fh)
        out = []
        for v in vecs:
            b = BY_NAME[v["b"]]
            res = b.solve(np.array(v["t"], dtype=float), float(v["y"]),
                          float(v["f"]))
            out.append(_serialize(res))
        if args.out:
            with open(args.out, "w") as fh:
                json.dump(out, fh)
        else:
            print(json.dumps(out))
        return

    if args.xy is None or args.br is None:
        ap.error("need --xy and --br (plus --fid) for a single target")
    res = BY_NAME[args.bulb].solve(np.array(args.xy), args.br * ANCHOR, args.fid)
    print(json.dumps(_serialize(res), indent=2, allow_nan=True))


if __name__ == "__main__":
    main(sys.argv[1:])
