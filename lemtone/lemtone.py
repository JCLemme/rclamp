#!/usr/bin/env python3
"""Lemtone — device-independent colorspace for RGBCW light.

Independent reference implementation (numpy, vectorized) of the algorithm
formalized in lemtone.md and originally implemented in lemtone.html (JS).

A Lemtone target is (chromaticity p=(x,y), brightness B in ref units, fidelity f):
  - chromaticity: CIE 1931 xy, the requested color
  - brightness:   1 ref = ANCHOR = 0.40 Y (green channel's ceiling); Yreq = B*ANCHOR
  - fidelity:     metamer selector f in [0,1]; 0 = least white (vivid), 1 = most
                  white (broadband, natural)

Resolved output: five duties d_R..d_W in [0,1] plus metrics (XYZ, 71-sample SPD,
xy, drift, CCT, rendering score) and a resolution mode: hold | drift | clamp.

CLI:
  python3 lemtone.py --xy 0.38 0.38 --br 1.2 --fid 0.6     single target, JSON out
  python3 lemtone.py --vectors in.json --out out.json      batch (benchmark grid)
"""
from __future__ import annotations

import argparse
import json
import math
import sys

import numpy as np

# ---------------------------------------------------------------------------
# Spectral foundation (lemmtone.md §2)
# ---------------------------------------------------------------------------

L0, L1, DL = 380.0, 730.0, 5.0
N_SAMPLES = round((L1 - L0) / DL) + 1  # 71
LAM = np.arange(L0, L1 + 1e-9, DL)      # [380, 385, ..., 730]

# CIE 1931 CMFs, Wyman analytic asymmetric-Gaussian approximation.
# G(x; mu, s1, s2) = exp(-0.5*((x-mu)/s)^2), s = s1 if x<mu else s2.
_CMF = [
    # (coefficient, mu, s1, s2, channel)
    (1.056, 599.8, 37.9, 31.0, "x"),
    (0.362, 442.0, 16.0, 26.7, "x"),
    (-0.065, 501.1, 20.4, 26.2, "x"),
    (0.821, 568.8, 46.9, 40.5, "y"),
    (0.286, 530.9, 16.3, 31.1, "y"),
    (1.217, 437.0, 11.8, 36.0, "z"),
    (0.681, 459.0, 26.0, 13.8, "z"),
]


def _asym_gauss(x: np.ndarray, mu: float, s1: float, s2: float) -> np.ndarray:
    s = np.where(x < mu, s1, s2)
    return np.exp(-0.5 * ((x - mu) / s) ** 2)


_XBAR = np.zeros(N_SAMPLES)
_YBAR = np.zeros(N_SAMPLES)
_ZBAR = np.zeros(N_SAMPLES)
for _c, _mu, _s1, _s2, _ch in _CMF:
    _g = _c * _asym_gauss(LAM, _mu, _s1, _s2)
    if _ch == "x":
        _XBAR += _g
    elif _ch == "y":
        _YBAR += _g
    else:
        _ZBAR += _g

# ---------------------------------------------------------------------------
# Channel response model (lemmtone.md §3)
# ---------------------------------------------------------------------------

_C2 = 1.4388e7  # Planck constant c2, nm·K


def _planck_spd(t_kelvin: float) -> np.ndarray:
    """Planckian radiator SPD on the sample grid (unnormalized)."""
    return LAM**-5 / (np.exp(_C2 / (LAM * t_kelvin)) - 1.0)


def _gauss_spd(mu: float, sig: float) -> np.ndarray:
    return np.exp(-0.5 * ((LAM - mu) / sig) ** 2)


def _norm_peak(a: np.ndarray) -> np.ndarray:
    return a / a.max()


D65 = np.array([0.3127, 0.3290])  # white anchor (drift target)


class Channel:
    """One emitter: SPD model + luminance ceiling."""

    __slots__ = ("key", "raw", "spd", "xyz", "xy", "max_lum")

    def __init__(self, key: str, raw_spd: np.ndarray, max_lum: float):
        self.key = key
        self.raw = raw_spd
        self.max_lum = max_lum
        y_raw = float(np.dot(raw_spd, _YBAR) * DL)
        k = max_lum / y_raw
        self.spd = raw_spd * k                        # Y(self.spd) == max_lum
        self.xyz = spd_to_xyz(self.spd)
        self.xy = xy_of(self.xyz)


def spd_to_xyz(s: np.ndarray) -> np.ndarray:
    return DL * np.array(
        [float(np.dot(s, _XBAR)), float(np.dot(s, _YBAR)), float(np.dot(s, _ZBAR))]
    )


def xy_of(xyz: np.ndarray | list) -> np.ndarray:
    s = xyz[0] + xyz[1] + xyz[2]
    return np.array([xyz[0] / s, xyz[1] / s]) if s > 0 else np.array([0.0, 0.0])


def make_default_channels():
    return [
        Channel("R", _gauss_spd(625.0, 11.0), 0.25),
        Channel("G", _gauss_spd(525.0, 15.0), 0.40),
        Channel("B", _gauss_spd(460.0, 12.0), 0.12),
        Channel("C", _norm_peak(_planck_spd(6500.0)), 1.00),
        Channel("W", _norm_peak(_planck_spd(2700.0)), 1.00),
    ]


ANCHOR = 0.40  # = G.max_lum; one brightness ref unit

# ---------------------------------------------------------------------------
# Colorimetry helpers (lemmtone.md §4, §7)
# ---------------------------------------------------------------------------


def cct_of(p: np.ndarray) -> float:
    """McCamy's approximation: CCT in K from xy."""
    n = (p[0] - 0.3320) / (0.1858 - p[1])
    return 449.0 * n**3 + 3525.0 * n**2 + 6823.3 * n + 5520.33


def _bary(p: np.ndarray, tri: np.ndarray) -> np.ndarray:
    (x1, y1), (x2, y2), (x3, y3) = tri
    det = (y2 - y3) * (x1 - x3) + (x3 - x2) * (y1 - y3)
    a = ((y2 - y3) * (p[0] - x3) + (x3 - x2) * (p[1] - y3)) / det
    b = ((y3 - y1) * (p[0] - x3) + (x1 - x3) * (p[1] - y3)) / det
    return np.array([a, b, 1.0 - a - b])


def clamp_to_gamut(p: np.ndarray, tri: np.ndarray) -> np.ndarray:
    bc = _bary(p, tri)
    if (bc >= 0).all():
        return np.asarray(p, dtype=float)
    bc = np.maximum(bc, 0.0)
    bc = bc / bc.sum()
    return bc[0] * tri[0] + bc[1] * tri[1] + bc[2] * tri[2]


def gamut_edge_at(theta: float, tri: np.ndarray, white: np.ndarray) -> np.ndarray:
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


# ---------------------------------------------------------------------------
# Lemtone space (lemmtone.md §4–§5)
# ---------------------------------------------------------------------------


class Lemtone:
    """One device: five channels + the assignment/solver machinery."""

    def __init__(self, channels=None):
        self.ch = channels if channels is not None else make_default_channels()
        self.anchor = self.ch[1].max_lum  # green ceiling = 1 ref
        tri = np.array([c.xy for c in self.ch[:3]])
        self.gamut_tri = tri
        self.abc_xyz = np.column_stack([c.xyz for c in self.ch[:3]])  # 3x3
        self.abc_inv = np.linalg.inv(self.abc_xyz)
        self.white_xyz = self.ch[4].xyz
        self.cool_xyz = self.ch[3].xyz
        self.cool_xy = self.ch[3].xy
        self.warm_xy = self.ch[4].xy
        self._wdelta = self.warm_xy - self.cool_xy
        self._wdelta2 = float(self._wdelta @ self._wdelta)

    # -- per-target preparation -------------------------------------------

    def _beta_for(self, p: np.ndarray) -> float:
        """Clamped projection of p onto the cool->warm xy segment."""
        t = float(((p - self.cool_xy) @ self._wdelta) / self._wdelta2)
        return min(1.0, max(0.0, t))

    def _prep(self, p: np.ndarray) -> dict:
        beta = self._beta_for(p)
        u = np.array([p[0] / p[1], 1.0, (1.0 - p[0] - p[1]) / p[1]])
        weff = (1.0 - beta) * self.cool_xyz + beta * self.white_xyz
        return {"beta": beta, "c1": self.abc_inv @ u, "c2": self.abc_inv @ weff}

    # -- duty resolution ----------------------------------------------------

    @staticmethod
    def _cl(v):
        return min(1.0, max(0.0, v))

    def _duties_for(self, p, lam, we, pr) -> dict | None:
        c1, c2, beta = pr["c1"], pr["c2"], pr["beta"]
        r = lam * c1[0] - we * c2[0]
        g = lam * c1[1] - we * c2[1]
        b = lam * c1[2] - we * c2[2]
        c = we * (1.0 - beta)
        w = we * beta
        e = 1e-6
        vals = (r, g, b, c, w)
        if any(v < -e or v > 1.0 + e for v in vals):
            return None
        return {"r": self._cl(r), "g": self._cl(g), "b": self._cl(b),
                "c": self._cl(c), "w": self._cl(w)}

    def _duties_for_grid(self, p, lam, we_grid, pr) -> np.ndarray:
        """Vectorized over the white-level grid; per-row (r,g,b,c,w)."""
        c1, c2, beta = pr["c1"], pr["c2"], pr["beta"]
        rgb = lam * c1[None, :] - we_grid[:, None] * c2[None, :]  # (G,3)
        c = we_grid * (1.0 - beta)
        w = we_grid * beta
        grid = np.column_stack([rgb, c, w])                        # (G,5)
        e = 1e-6
        valid = ((grid >= -e) & (grid <= 1.0 + e)).all(axis=1)
        out = np.clip(grid, 0.0, 1.0)
        out[~valid] = np.nan
        return out

    # -- primitive queries --------------------------------------------------

    def feasible_we(self, p: np.ndarray, yreq: float) -> tuple | None:
        """White-level interval [w_lo, w_hi] feasible at exactly Yreq for p.

        300-step scan of w in [0,1] (canonical resolution).
        """
        pr = self._prep(p)
        we = np.linspace(0.0, 1.0, 301)
        rows = self._duties_for_grid(p, yreq, we, pr)
        valid = ~np.isnan(rows[:, 0])
        idx = np.flatnonzero(valid)
        if idx.size == 0:
            return None
        return (float(we[idx[0]]), float(we[idx[-1]]), pr)

    def hit_at(self, p: np.ndarray, yreq: float, white_frac: float) -> dict | None:
        fw = self.feasible_we(p, yreq)
        if fw is None:
            return None
        lo, hi, pr = fw
        we = lo + white_frac * (hi - lo)
        d = self._duties_for(p, yreq, we, pr)
        return d if d is not None else self._duties_for(p, yreq, lo, pr)

    def max_lum_at(self, p: np.ndarray) -> dict:
        """Max feasible luminance at chromaticity p; 60-step white scan.

        Per white level, per RGB channel i with A=c1[i], off=w*c2[i]:
          lam must satisfy 0 <= lam*A - off <= 1  ->  lam in [off/A, (1+off)/A]
        (bounds swap when A<0; channel unconstrained in lam when |A|<1e-9,
         feasible in w iff -off in [-1e-6, 1+1e-6]).
        """
        pr = self._prep(p)
        c1, c2 = pr["c1"], pr["c2"]
        we = np.linspace(0.0, 1.0, 61)
        off = we[:, None] * c2[None, :]  # (G,3)
        with np.errstate(divide="ignore", invalid="ignore"):
            a = off / c1[None, :]
            b = (1.0 + off) / c1[None, :]
        lo_c = np.minimum(a, b)
        hi_c = np.maximum(a, b)
        # near-zero c1: no lam bound; feasible iff -off within tolerance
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
        valid = (hi >= lo) & (hi > 0) & np.isfinite(hi)
        if not valid.any():
            return {"Y": 0.0, "duties": {"r": 0.0, "g": 0.0, "b": 0.0,
                                         "c": 0.0, "w": 0.0}}
        i = int(np.argmax(np.where(valid, hi, -np.inf)))
        lam = float(hi[i])
        d = self._duties_for(p, lam, float(we[i]), pr)
        return {"Y": lam, "duties": d}

    # -- solve ----------------------------------------------------------------

    def solve(self, target: np.ndarray, yreq: float, f: float,
              white: np.ndarray = D65) -> dict:
        """Resolve a target to duties.

        hold  -> exact chromaticity at exact brightness
        drift -> brightness held; hue desaturated toward white (70-step walk)
        clamp -> nothing feasible; brightest reachable mix on the walk
        """
        d = self.hit_at(target, yreq, f)
        if d is not None:
            return self.finalize(d, yreq, "hold", target)
        dist = float(np.hypot(white[0] - target[0], white[1] - target[1]))
        steps = 70
        mt = self.max_lum_at(target)
        bright = {"Y": mt["Y"], "duties": mt["duties"]}
        for s in range(1, steps + 1):
            t = s / steps if dist > 0 else 0.0  # canonical: fraction of xy distance
            p = target + (white - target) * t
            d2 = self.hit_at(p, yreq, f)
            if d2 is not None:
                return self.finalize(d2, yreq, "drift", target)
            ml = self.max_lum_at(p)
            if ml["Y"] > bright["Y"]:
                bright = {"Y": ml["Y"], "duties": ml["duties"]}
        return self.finalize(bright["duties"], yreq, "clamp", target)

    # -- finalize + metrics ----------------------------------------------------

    def finalize(self, duties: dict, yreq: float, mode: str,
                 target: np.ndarray) -> dict:
        xyz = np.zeros(3)
        spd = np.zeros(N_SAMPLES)
        dut = [duties["r"], duties["g"], duties["b"], duties["c"], duties["w"]]
        for di, ch in zip(dut, self.ch):
            xyz += di * ch.xyz
            spd += di * ch.spd
        xy = xy_of(xyz)
        return {
            "duties": duties,
            "XYZ": xyz.tolist(),
            "spd": spd.tolist(),
            "xy": xy.tolist(),
            "achievedY": float(xyz[1]),
            "requestedY": yreq,
            "mode": mode,
            "drift": float(np.hypot(xy[0] - target[0], xy[1] - target[1])),
            "cct": cct_of(xy),
            "rendering": self.render_score(spd, xy),
        }

    def render_score(self, spd: np.ndarray, xy: np.ndarray) -> float:
        """100*(1 - 9*RMSE) vs area-normalized blackbody at the same CCT."""
        cct = cct_of(xy)
        cct = 4000.0 if not math.isfinite(cct) else cct
        cct = min(9000.0, max(1800.0, cct))
        ref = _norm_peak_area(_planck_spd(cct))
        s = _norm_peak_area(spd)
        err = float(np.sqrt(np.mean((s - ref) ** 2)))
        return max(0.0, min(100.0, 100.0 * (1.0 - err * 9.0)))

    # -- serialization ----------------------------------------------------------

    def lemtone_code(self, t: np.ndarray, br_ref: float, f: float,
                     white: np.ndarray = D65) -> str:
        """Compact target serialization (lemmtone.md §6). JS-compatible rounding."""
        dx, dy = t[0] - white[0], t[1] - white[1]
        sat_dist = math.hypot(dx, dy)
        edge = gamut_edge_at(math.atan2(dy, dx), self.gamut_tri, white)
        edge_dist = math.hypot(edge[0] - white[0], edge[1] - white[1])
        sat = min(1.0, sat_dist / edge_dist) if edge_dist > 1e-6 else 0.0
        b = format_1dp(br_ref)
        ff = str(js_round(f * 100))
        if sat < 0.05:
            k = js_round(cct_of(t) / 50) * 50
            return f"{k}K · B{b} · F{ff}"
        deg = js_round(math.atan2(dy, dx) * 180.0 / math.pi)
        if deg < 0:
            deg += 360
        return f"H{deg:03d} S{js_round(sat * 100):02d} · B{b} · F{ff}"


def _norm_peak_area(a: np.ndarray) -> np.ndarray:
    s = float(a.sum()) or 1.0
    return a / s


def js_round(x: float) -> int:
    """JS Math.round: half away from zero."""
    return math.floor(x + 0.5) if x >= 0 else math.ceil(x - 0.5)


def format_1dp(x: float) -> str:
    """JS Number.toFixed(1) semantics (round half away from zero)."""
    scaled = math.floor(x * 10 + 0.5) if x >= 0 else math.ceil(x * 10 - 0.5)
    return f"{scaled // 10}.{scaled % 10}"


# ---------------------------------------------------------------------------
# CLI
# ---------------------------------------------------------------------------

DEFAULT = Lemtone()


def _serialize(res: dict) -> dict:
    out = dict(res)
    out["duties"] = {k: float(v) for k, v in res["duties"].items()}
    return out


def main(argv):
    ap = argparse.ArgumentParser(description="Lemtone colorspace solver")
    ap.add_argument("--xy", nargs=2, type=float, metavar=("X", "Y"))
    ap.add_argument("--br", type=float, help="brightness in ref units")
    ap.add_argument("--fid", type=float, default=1.0, help="fidelity 0..1")
    ap.add_argument("--vectors", help="batch: JSON list of {t:[x,y],y,f}")
    ap.add_argument("--out", help="batch: output JSON path")
    args = ap.parse_args(argv)

    if args.vectors is not None:
        with open(args.vectors) as fh:
            vecs = json.load(fh)
        out = []
        for v in vecs:
            res = DEFAULT.solve(np.array(v["t"], dtype=float), float(v["y"]),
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
    res = DEFAULT.solve(np.array(args.xy), args.br * ANCHOR, args.fid)
    print(json.dumps(_serialize(res), indent=2))


if __name__ == "__main__":
    main(sys.argv[1:])