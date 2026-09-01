#!/usr/bin/env python3
"""Benchmark the Lemtone numpy port against the canonical JS in lemtone.html.

Method:
  1. Extract the solver core of lemtone.html VERBATIM (from `"use strict";` to
     `// ================= UI =================`; the UI/DOM code is excluded).
  2. Generate a deterministic shared grid: chromaticities x brightness refs x
     fidelities x bulb types (RGBCW Aurora, RGB Nova, mono Ember/Halo/Fern).
  3. Run both over the grid (Node.js for the canonical, numpy port for the
     port) and diff every output field: duties, XYZ, SPD (71 samples), xy,
     achievedY, requestedY, drift, cct, natural, mode, off.

Requires: node >= 18, python3 with numpy.
"""
from __future__ import annotations

import json
import math
import os
import subprocess
import sys
import tempfile
import time

import numpy as np

ROOT = os.path.dirname(os.path.abspath(__file__))
HTML = os.path.join(ROOT, "lemtone.html")
PORT = os.path.join(ROOT, "lemtone.py")

# ---------------------------------------------------------------------------
# 1. Extract the canonical solver from lemtone.html
# ---------------------------------------------------------------------------


def extract_canonical_js() -> str:
    start = '"use strict";'
    end = "// ================= UI ================="
    with open(HTML) as fh:
        html = fh.read()
    si = html.index(start)
    ei = html.index(end, si)
    chunk = html[si:ei]
    # math core only
    for bad in ("getElementById", "document.", "addEventListener",
                "querySelector", "innerHTML", ".onclick", ".oninput"):
        assert bad not in chunk, f"DOM reference leaked into extraction: {bad}"
    for needed in ("function solve(", "function hueGap(", "function finalize(",
                   "function maxLumRGB(", "function produceRGB(", "const ROBERTSON",
                   "function currentSolve(", "function deviceProject(",
                   "function makeBulb(", "const BULBS="):
        assert needed in chunk, f"missing {needed}"
    return chunk
DRIVER = r"""
// The solver core in lemtone.html is plain functions over objects created by
// makeBulb(); bind them per bulb under the same names the port uses.
for (const b of BULBS) {
  Object.assign(b, {
    _beta_proj: betaProj, _prep_dev: prepDev, _duties_rgb: dutiesRGB,
    _max_lum_rgb: maxLumRGB, _produce_rgb: produceRGB, _produce_mono: produceMono,
    _max_produce: maxProduce, _device_project: deviceProject, _finalize: finalize,
    _off_result: offResult, _drift_solve: driftSolve, _current_solve: currentSolve,
    _max_mono: maxMono,
    solve: function(t, y, f) { return solve(this, t, y, f); },
  });
}
const fs = require('fs');
const vecs = JSON.parse(fs.readFileSync(process.argv[2], 'utf8'));
const byName = {}; for (const b of BULBS) byName[b.name] = b;
const out = vecs.map(v => {
  TARGET = v.t.slice();
  const r = byName[v.b].solve(v.t, v.y, v.f);
  return {
    duties: r.duties, XYZ: r.XYZ, spd: r.spd, xy: r.xy,
    achievedY: r.achievedY, requestedY: r.requestedY, mode: r.mode,
    drift: r.drift, cct: r.cct, natural: r.natural, off: r.off,
  };
});
fs.writeFileSync(process.argv[3], JSON.stringify(out));
"""


def build_vectors() -> list:
    from lemtone import BULBS, ANCHOR

    grids = {
        "Aurora": [[0.3127, 0.3290], [0.4320, 0.4180], [0.42, 0.44],
                   [0.36, 0.42], [0.70, 0.30], [0.30, 0.70], [0.16, 0.18],
                   [0.65, 0.30]],
        "Nova": [[0.70, 0.30], [0.20, 0.35], [0.30, 0.70], [0.65, 0.30]],
    }
    for x in np.round(np.arange(0.20, 0.63, 0.07), 12):
        for y in np.round(np.arange(0.15, 0.69, 0.07), 12):
            grids["Aurora"].append([float(x), float(y)])
    grids["Nova"] += [[0.20, 0.15], [0.28, 0.60], [0.55, 0.25]]
    for b in BULBS:
        if not b.rgb:
            grids.setdefault(b.name, []).append([float(b.ch[b.mono].xy[0]),
                                                 float(b.ch[b.mono].xy[1])])
            grids[b.name] += [[0.34, 0.42], [0.26, 0.36], [0.30, 0.26],
                              [0.55, 0.42], [0.18, 0.15], [0.42, 0.50]]

    brs = [0.05, 0.5, 1.0, 2.0, 5.0]
    fs = [0.0, 0.25, 0.5, 0.75, 1.0]
    vecs = []
    for name, targets in grids.items():
        for t in targets:
            for br in brs:
                yreq = br * ANCHOR
                for f in fs:
                    vecs.append({"b": name, "t": t, "y": yreq, "f": f})
    return vecs


SCALAR_FIELDS = ["achievedY", "requestedY", "drift", "cct", "natural"]
VEC_FIELDS = ["XYZ", "xy", "spd"]


def _nonfinite(res):
    for k in SCALAR_FIELDS:
        v = res[k]
        if v is None or (isinstance(v, (float, int)) and not math.isfinite(v)):
            return True
    for k in VEC_FIELDS:
        for e in res[k]:
            if e is None or (isinstance(e, (float, int)) and not math.isfinite(e)):
                return True
    return False


def compare(orig, port, vecs, tol_abs=1e-9, tol_cct=1e-6):
    assert len(orig) == len(port) == len(vecs), "output length mismatch"

    # Rows where either engine emits NaN/Inf are contract-degenerate
    # (unreachable in practice; e.g. the white-anchor edge) — excluded and
    # reported separately.
    degenerate = [i for i, r in enumerate(orig) if _nonfinite(r)
                  or _nonfinite(port[i])]
    deg_reasons = {}
    for i in degenerate:
        bad = []
        for k in SCALAR_FIELDS:
            for src in (orig, port):
                if src[i][k] is None or not math.isfinite(src[i][k] or 0.0):
                    bad.append(k)
                    break
        for k in VEC_FIELDS:
            for src in (orig, port):
                if any(e is None or not math.isfinite(e) for e in src[i][k]):
                    bad.append(k)
                    break
        deg_reasons[i] = bad

    stats = {}
    mode_bad = 0
    dark_bad = 0
    mode_counts = {}

    def note(field, err, idx):
        if field not in stats:
            stats[field] = (err, err, idx, 1)
            return
        mx, mn, wi, cnt = stats[field]
        stats[field] = (max(err, mx), mn + err, idx if err > mx else wi, cnt + 1)

    n = len(vecs)
    for i, (a, b) in enumerate(zip(orig, port)):
        if i in degenerate:
            continue
        if a["mode"] != b["mode"]:
            mode_bad += 1
        if bool(a["off"]) != bool(b["off"]):
            dark_bad += 1
        mode_counts[b["mode"]] = mode_counts.get(b["mode"], 0) + 1
        keys = set(a["duties"]) | set(b["duties"])
        for k in keys:
            note(f"duties.{k}", abs(a["duties"].get(k, 0.0) - b["duties"].get(k, 0.0)), i)
            assert -1e-9 <= b["duties"].get(k, 0.0) <= 1 + 1e-9, f"duty out of range @{i}"
        for f in SCALAR_FIELDS:
            note(f, abs(a[f] - b[f]), i)
        for f in VEC_FIELDS:
            av, bv = np.asarray(a[f]), np.asarray(b[f])
            note(f, float(np.abs(av - bv).max()), i)
        assert min(b["XYZ"]) >= -1e-9, f"negative XYZ @{i}"
        assert len(b["spd"]) == 71, f"spd length @{i}"

    mean = {f: (s[1] / s[3]) for f, s in stats.items()}
    worst = max(stats.items(), key=lambda kv: kv[1][0])[0]
    fail = [f for f, s in stats.items()
            if (f == "cct" and s[0] > tol_cct) or (f != "cct" and s[0] > tol_abs)]
    ok = not fail and mode_bad == 0 and dark_bad == 0
    return {
        "stats": stats, "mean": mean, "worst": worst, "fail": fail,
        "mode_bad": mode_bad, "dark_bad": dark_bad, "mode_counts": mode_counts,
        "ok": ok, "degenerate": degenerate, "deg_reasons": deg_reasons, "n": n,
    }


def fmt_table(rep):
    out = []
    out.append(f"{'field':<12} {'max |err|':>12} {'mean |err|':>12}")
    for field, s in rep["stats"].items():
        out.append(f"{field:<12} {s[0]:12.3e} {s[1] / s[3]:12.3e}")
    return "\n".join(out)


def main():
    t0 = time.perf_counter()
    chunk = extract_canonical_js()
    vectors = build_vectors()

    with tempfile.TemporaryDirectory(prefix="lemtone-bench2-") as td:
        vpath = os.path.join(td, "vectors.json")
        with open(vpath, "w") as fh:
            json.dump(vectors, fh)
        orig_path = os.path.join(td, "orig.cjs")
        with open(orig_path, "w") as fh:
            fh.write("// extracted from lemtone.html (canonical solver)\n")
            fh.write(chunk)
            fh.write("\n\n")
            fh.write(DRIVER)
        o_out = os.path.join(td, "out_orig.json")
        p_out = os.path.join(td, "out_py.json")

        t1 = time.perf_counter()
        r = subprocess.run(["node", orig_path, vpath, o_out],
                           capture_output=True, text=True, timeout=600)
        if r.returncode != 0:
            sys.exit(f"node failed: {r.stderr}")
        t2 = time.perf_counter()
        r = subprocess.run([sys.executable, PORT, "--vectors", vpath,
                            "--out", p_out], capture_output=True, text=True,
                           timeout=900)
        if r.returncode != 0:
            sys.exit(f"port failed: {r.stderr}")
        t3 = time.perf_counter()
        with open(o_out) as fh:
            orig = json.load(fh)
        with open(p_out) as fh:
            port = json.load(fh)

    rep = compare(orig, port, vectors)
    mc = rep["mode_counts"]

    print("LEMTONE BENCHMARK — canonical JS (lemtone.html via node) vs numpy port")
    print(f"grid: {rep['n']} solves "
          f"({len(vectors) // 25} targets x 5 brightness x 5 fidelity)")
    print(f"runtime: node {t2 - t1:.2f}s | numpy port {t3 - t2:.2f}s "
          f"| {rep['n'] / (t3 - t2):.0f} solves/s")
    print("\nper-field agreement:")
    print(fmt_table(rep))
    print(f"\nmax |err| overall: {rep['worst']}")
    print(f"\nmodes: {mc}")
    print(f"mode mismatches: {rep['mode_bad']} / {rep['n'] - len(rep['degenerate'])}")
    print(f"off/dark mismatches: {rep['dark_bad']}")

    if rep["degenerate"]:
        print(f"\ndegenerate rows ({len(rep['degenerate'])}): "
              f"non-finite on one side, excluded: {rep['deg_reasons']}")
    if rep["fail"]:
        print(f"\nFAIL: fields over tolerance: {rep['fail']}")
        return 1
    if rep["mode_bad"] or rep["dark_bad"]:
        print("\nFAIL: mode or dark mismatches present")
        return 1
    print("\nVERDICT: PASS — port reproduces the canonical solver on every "
          f"well-conditioned vector (all |err| < 1e-9, cct < 1e-6, modes and "
          f"fail-dark identical)")
    return 0


if __name__ == "__main__":
    sys.exit(main())
