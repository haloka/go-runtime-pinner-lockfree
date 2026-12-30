#!/usr/bin/env python3
"""Run strictly interleaved AB/BA benchmarks on pre-compiled Go test binaries
and report medians, percentage deltas, and two-sided Mann-Whitney U p-values.
"""

from __future__ import annotations

import argparse
import itertools
import math
import pathlib
import re
import statistics
import subprocess
import sys

BENCH_RE = re.compile(r"^(Benchmark\S+)\s+\d+\s+([0-9.]+)\s+ns/op")


def exact_mw_pvalue_no_ties(u: int, n1: int, n2: int) -> float:
    """Exact two-sided Mann-Whitney U p-value via DP when there are no ties."""
    max_u = n1 * n2
    # Standard recurrence: W(n1, n2, u) = W(n1-1, n2, u-n2) + W(n1, n2-1, u)
    prev = [[0] * (max_u + 1) for _ in range(n2 + 1)]
    for j in range(n2 + 1):
        prev[j][0] = 1
    for i in range(1, n1 + 1):
        cur = [[0] * (max_u + 1) for _ in range(n2 + 1)]
        cur[0][0] = 1
        for j in range(1, n2 + 1):
            lim = i * j
            for s in range(lim + 1):
                val = cur[j - 1][s]
                if s >= j:
                    val += prev[j][s - j]
                cur[j][s] = val
        prev = cur
    total = math.comb(n1 + n2, n1)
    tail = sum(prev[n2][s] for s in range(u + 1))
    return min(1.0, 2.0 * tail / total)


def exact_midrank_permutation_pvalue(ranks: list[float], n1: int, obs_r1: float) -> float:
    """Exact two-sided permutation p-value over midranks for small samples with ties."""
    n = len(ranks)
    mean_r1 = n1 * (n + 1) / 2.0
    obs_dev = abs(obs_r1 - mean_r1) - 1e-12
    extreme = 0
    total = 0
    for comb in itertools.combinations(ranks, n1):
        total += 1
        if abs(sum(comb) - mean_r1) >= obs_dev:
            extreme += 1
    return min(1.0, extreme / total) if total else 1.0


def mw_pvalue(xs: list[float], ys: list[float]) -> float:
    n1, n2 = len(xs), len(ys)
    if n1 == 0 or n2 == 0:
        return 1.0
    combined = sorted([(v, 0) for v in xs] + [(v, 1) for v in ys], key=lambda t: t[0])
    ranks = [0.0] * len(combined)
    tie_term = 0.0
    has_ties = False
    i = 0
    while i < len(combined):
        j = i
        while j + 1 < len(combined) and combined[j + 1][0] == combined[i][0]:
            j += 1
        t = j - i + 1
        if t > 1:
            has_ties = True
            tie_term += t * t * t - t
        avg_r = (i + j) / 2.0 + 1.0
        for k in range(i, j + 1):
            ranks[k] = avg_r
        i = j + 1
    r1 = sum(ranks[k] for k in range(len(combined)) if combined[k][1] == 0)
    u1 = r1 - n1 * (n1 + 1) / 2.0
    u = min(u1, n1 * n2 - u1)
    if not has_ties and n1 * n2 <= 400:
        return exact_mw_pvalue_no_ties(int(round(u)), n1, n2)
    if has_ties and n1 + n2 <= 16:
        return exact_midrank_permutation_pvalue(ranks, n1, r1)
    n = n1 + n2
    var = (n1 * n2 / 12.0) * ((n + 1.0) - (tie_term / (n * (n - 1.0)) if n > 1 else 0.0))
    if var <= 0:
        return 1.0
    mu = n1 * n2 / 2.0
    z = max(0.0, abs(u - mu) - 0.5) / math.sqrt(var)
    return max(0.0, min(1.0, math.erfc(z / math.sqrt(2.0))))


def parse_samples(chunks: list[str]) -> dict[str, list[float]]:
    res: dict[str, list[float]] = {}
    for chunk in chunks:
        for line in chunk.splitlines():
            m = BENCH_RE.match(line)
            if m:
                res.setdefault(m.group(1), []).append(float(m.group(2)))
    return res


def run_once(binary: str, bench: str, cpus: str, benchtime: str, timeout: str, cwd: str | None) -> str:
    cmd = [
        binary,
        "-test.run=^$",
        f"-test.bench={bench}",
        f"-test.benchtime={benchtime}",
        f"-test.timeout={timeout}",
    ]
    if cpus:
        cmd.append(f"-test.cpu={cpus}")
    try:
        return subprocess.check_output(cmd, cwd=cwd, stderr=subprocess.STDOUT, text=True)
    except subprocess.CalledProcessError as e:
        print(f"ERROR: benchmark command failed ({e.returncode}): {' '.join(cmd)}", file=sys.stderr)
        if e.output:
            print(e.output, file=sys.stderr)
        raise


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--title", required=True)
    ap.add_argument("--base-bin", required=True)
    ap.add_argument("--patch-bin", required=True)
    ap.add_argument("--bench", required=True)
    ap.add_argument("--cpu", default="")
    ap.add_argument("--benchtime", default="250ms")
    ap.add_argument("--timeout", default="5m")
    ap.add_argument("--count", type=int, default=6)
    ap.add_argument("--cwd", default=None)
    ap.add_argument("--save-dir", default=None)
    ap.add_argument("--save-prefix", default="ab")
    ap.add_argument("--markdown-out", default=None)
    args = ap.parse_args()

    if args.count < 2:
        print(f"ERROR: --count must be >= 2 (got {args.count})", file=sys.stderr)
        return 1

    base_bin = str(pathlib.Path(args.base_bin).resolve())
    patch_bin = str(pathlib.Path(args.patch_bin).resolve())

    base_chunks: list[str] = []
    patch_chunks: list[str] = []

    # Alternate AB / BA order across rounds to cancel linear thermal drift.
    for i in range(args.count):
        order = (
            [("base", base_bin, base_chunks), ("patch", patch_bin, patch_chunks)]
            if i % 2 == 0
            else [("patch", patch_bin, patch_chunks), ("base", base_bin, base_chunks)]
        )
        for _, exe, store in order:
            store.append(run_once(exe, args.bench, args.cpu, args.benchtime, args.timeout, args.cwd))

    if args.save_dir:
        sd = pathlib.Path(args.save_dir)
        sd.mkdir(parents=True, exist_ok=True)
        (sd / f"{args.save_prefix}_base.txt").write_text("\n".join(base_chunks), encoding="utf-8", newline="\n")
        (sd / f"{args.save_prefix}_patch.txt").write_text("\n".join(patch_chunks), encoding="utf-8", newline="\n")

    a = parse_samples(base_chunks)
    b = parse_samples(patch_chunks)

    if not a or a.keys() != b.keys() or any(len(a[k]) != args.count or len(b[k]) != args.count for k in a):
        print(
            f"ERROR: benchmark sample mismatch: base={ {k: len(v) for k, v in a.items()} } "
            f"patch={ {k: len(v) for k, v in b.items()} }",
            file=sys.stderr,
        )
        return 1

    md_lines = [
        f"### {args.title} (interleaved AB/BA, n={args.count})",
        "",
        "| Benchmark | Base median (ns/op) | Patched median (ns/op) | Delta | p-value | Sig |",
        "|---|---:|---:|---:|---:|:---:|",
    ]

    print(f"=== {args.title} (interleaved AB/BA, n={args.count}) ===")
    compared = 0
    for k in a:
        ma = statistics.median(a[k])
        mb = statistics.median(b[k])
        delta = ((mb - ma) / ma * 100.0) if ma > 0.0 else 0.0
        p = mw_pvalue(a[k], b[k])
        sig = "SIG" if p < 0.05 else "~"
        print(f"{k:54s} base={ma:9.2f}  patch={mb:9.2f}  delta={delta:+6.2f}%  p={p:.4f} [{sig}]")
        md_lines.append(f"| `{k}` | {ma:.2f} | {mb:.2f} | **{delta:+.2f}%** | {p:.4f} | {sig} |")
        compared += 1

    if compared == 0:
        print("ERROR: zero benchmarks compared", file=sys.stderr)
        return 1

    md_lines.append("")
    if args.markdown_out:
        with open(args.markdown_out, "a", encoding="utf-8", newline="\n") as f:
            f.write("\n".join(md_lines) + "\n")
    return 0


if __name__ == "__main__":
    sys.exit(main())
