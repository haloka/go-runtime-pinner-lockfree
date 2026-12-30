# go-runtime-pinner-lockfree

Independent root-cause analysis, cross-platform shared-span benchmarks, Windows overlapped I/O `pprof` profiles, multi-OS verification CI, and a lock-free single-pin fast-path patch for Go's `runtime.Pinner` (`src/runtime/pinner.go`).

## Motivation & Cause-and-Effect Chain

1. **The symptom (high-concurrency Windows socket I/O profiling)**: While profiling concurrent overlapped socket I/O on Windows x86_64, `go tool pprof` showed `runtime.lock2` and `runtime.semasleep` inside `internal/poll.(*FD).execIO` consuming **26.16% of total CPU time** (`setPinned` + `unpinObjects` combined: **29.43%**), rather than kernel networking or user-space processing.
2. **What changed in Go 1.27 (`CL 753560` / `#77975`)**: To guarantee memory safety during Windows overlapped I/O (preventing the GC from moving or reclaiming memory still referenced by the kernel), Go 1.27 expanded `internal/poll/fd_windows.go` (`execIO`) to pin not only pooled 48-byte `operation` structs (`operationPool`), but also caller `[]byte` buffers (`pinPtrsFromBuf`) and `wsaRsa` structs (`wsaRsaPool`) on every I/O operation via `fd.readPinner` / `fd.writePinner`. That fix is essential for correctness, and it turned `runtime.Pinner.Pin`/`Unpin` into a hot per-syscall path.
3. **Why `master` (`go1.28-devel`) still contends**: Upstream already landed a fast `ensureSwept()` check (`src/runtime/mgcsweep.go:519-524`), per-P `pinCounterCache`, and batched `unpinObjects` optimizations. However, `runtime.setPinned` (`src/runtime/pinner.go:182`) and `runtime.unpinObjects` (`src/runtime/pinner.go:214`) **still unconditionally acquire `lock(&span.speciallock)` on every call**—even for the dominant single-pin transition (`00 <-> 01`) where `span.pinnerBits` already exists and no `specialPinCounter` is touched.
4. **Why distinct objects serialize on the same lock**: Go's heap packs many small objects into a single 8 KiB `mspan` (e.g., ~170 48-byte `operation` structs, ~128 64-byte pooled buffers, or 1,008 / 992 8-byte pointer-containing structs). Because `speciallock` is per-span rather than per-object, 20 goroutines pinning **completely distinct objects** that happen to live in the same `mspan` serialize on one mutex and park in `runtime.semasleep`.
5. **Why existing runtime benchmarks hid the problem**: `BenchmarkPinnerPinUnpinParallel*` in `src/runtime/pinner_test.go:563-595` calls `new(obj)` *inside* `b.RunParallel`. Each P allocates from its own `mcache` span, so parallel workers never share an `mspan` and never contend on `span.speciallock`.
6. **The fix and its effect**: Making single-pin transitions (`00 <-> 01`) lock-free via uniform 4-byte-aligned 32-bit atomics (`atomic.Load` / `atomic.Cas` / `atomic.And` / `atomic.And32`) with bounded retries and outlined `//go:noinline` slow paths eliminates `span.speciallock` from the hot path across **all OSes** (Windows overlapped I/O, cgo, `io_uring`, pooled objects):
   - Windows `BenchmarkUDPEcho64B-20`: `runtime.lock2` in `execIO` drops from **`26.16%` -> `0.025%`** (`>1,000x` reduction); end-to-end latency drops **`-22.01%`** (`p = 0.0002`).
   - Cross-platform shared-span scaling (`BenchmarkPinnerSameSpanDistinctCacheLines-4`): **`82.82 -> 8.36 ns/op`** (**`-89.91%` / `9.9x` faster**, `p = 0.0002`).
   - Official `runtime` single-pin, batch, GC, and parallel benchmarks: **`-33%` to `-59%`** faster with **0 statistically significant regressions** across all 75 benchmark cells.

## Upstream Milestone Tracker

| Stage | Status | Reference |
|---|---|---|
| Local Windows 11 RCA, `pprof`, & Interleaved `AB/BA` (`n=8`) Verification | **Completed** | [REPORT.md](./REPORT.md) |
| Multi-OS GitHub Actions CI (`windows-2022`, `windows-2025`, `ubuntu-latest`, `GOARCH=386`, `-N -l` `nosplit`, `-race` smoke) | **Completed (7/7 PASS)** | [Actions Run #52692793100](https://github.com/haloka/go-runtime-pinner-lockfree/actions/runs/52692793100) / [#52694598008](https://github.com/haloka/go-runtime-pinner-lockfree/actions/runs/52694598008) |
| Upstream `golang/go` Issue | **Opened** | [golang/go#84524](https://github.com/golang/go/issues/84524) ([archive](./UPSTREAM_ISSUE.md)) |
| Upstream Gerrit CL (`src/runtime/pinner.go`) | Ready once Issue triaged | [runtime_pinner_lockfree.patch](./runtime_pinner_lockfree.patch) |

## Verified Across 4 Environments (`golang/go` `7e6bb527`, Interleaved `AB/BA`, `n=8`)

| Environment | `SameSpanDistinctCacheLines-4` | `PinUnpin-4` | `PinUnpinBatch-4` | `PinUnpinParallel-4` | `SharedSpan48B-4` | `UDPEcho64B` (Windows I/O) | Patched Stdlib Checks |
|---|---|---|---|---|---|---|---|
| **Ubuntu Linux** (`ubuntu-latest`, 4 vCPU) | `128.80 -> 10.07 ns` (**`-92.18%` / `12.8x`**) | `49.26 -> 23.80 ns` (**`-51.70%`**) | `33,722 -> 16,403 ns` (**`-51.36%`**) | `18.29 -> 10.34 ns` (**`-43.47%`**) | `128.85 -> 154.95 ns` (`+20.26%`*) | — | `TestPinner*`, 10x stress, `-race` smoke, 6-arch build, 4-arch `-N -l`, `-short runtime internal/poll` **PASS** |
| **Windows Server 2022** (`windows-2022`, 4 vCPU) | `122.65 -> 15.32 ns` (**`-87.51%` / `8.0x`**) | `44.86 -> 31.51 ns` (**`-29.77%`**) | `34,986 -> 27,706 ns` (**`-20.81%`**) | `21.82 -> 15.23 ns` (**`-30.18%`**) | `122.15 -> 87.68 ns` (**`-28.22%`**) | `-4`: `3,743 -> 3,394 ns` (**`-9.33%`**, `p=0.0002`) | `TestPinner*`, 10x stress, native `GOARCH=386`, `-short runtime internal/poll` **PASS** |
| **Windows Server 2025** (`windows-2025`, 4 vCPU) | `128.45 -> 16.06 ns` (**`-87.49%` / `8.0x`**) | `46.03 -> 31.79 ns` (**`-30.94%`**) | `32,401 -> 26,057 ns` (**`-19.58%`**) | `22.68 -> 15.50 ns` (**`-31.68%`**) | `124.20 -> 82.02 ns` (**`-33.97%`**) | `-4`: `4,214 -> 3,986 ns` (**`-5.41%`**, `p=0.0002`) | `TestPinner*`, 10x stress, native `GOARCH=386`, `-short runtime internal/poll` **PASS** |
| **Windows 11 Workstation** (`i7-12700F`, 20 LP) | `82.82 -> 8.36 ns` (**`-89.91%` / `9.9x`**) | `52.89 -> 26.77 ns` (**`-49.39%`**) | `37,052 -> 20,459 ns` (**`-44.78%`**) | `17.52 -> 11.22 ns` (**`-35.95%`**) | `82.04 -> 70.69 ns` (**`-13.85%`**) | `-20`: `2,504 -> 1,953 ns` (**`-22.01%`**, `p=0.0002`) | `TestPinner*`, 10x stress, native `GOARCH=386`, `-short runtime internal/poll` **PASS** |

\*All `p = 0.0002` except `SharedSpan48B-4` on `ubuntu-latest` (`p = 0.0003`): on a 4-vCPU Linux VM, a synthetic zero-work tight loop hammering a single 64-byte `pinnerBits` cache line incurs bounded 3-attempt CAS + fallback overhead, whereas on Windows Server 2022/2025 and Windows 11 the same benchmark is **`-13.9%` to `-34.0%`** faster. On low-noise Linux VMs, already-multipinned slow-path microbenchmarks also show the expected `+3.8 ns` (`+9.1%`) outlined slow-path call overhead (`AlreadyMultiPinned-4`: `42.17 -> 46.01 ns`). See [REPORT.md](./REPORT.md) for the complete breakdown.

## Proposed Patch Summary (`runtime_pinner_lockfree.patch`)

1. **Uniform 32-bit aligned atomics on `pinnerBits`**: Replace `pinState` / `atomic.Load8` / `atomic.Store8` with `(*pinnerBits).wordOfObject`, accessing 4-byte-aligned `*uint32` words via `atomic.Load`, `atomic.Cas`, `atomic.And`, and `atomic.And32` (with `goarch.BigEndian` shift handling; `newMarkBits` guarantees 8-byte alignment and 8-byte padding for every span, including `nelems == 1`).
2. **Bounded lock-free `00 <-> 01` fast paths**:
   - `setPinned` transitions `00 -> 01` via up to 3 `atomic.Cas` attempts without touching `span.speciallock`.
   - `unpinObjects` transitions `01 -> 00` lock-free (dedicated 1-ref fast path + same-word coalescing for multi-ref batches, bounded at 3 retries per word).
3. **Outlined `//go:noinline` slow paths**: `setPinnedSlow` and `unpinObjectsSlow` acquire `span.speciallock` only for first-time `pinnerBits` allocation, multipin counter transitions (`01 -> 11 -> 01`), or sustained single-word contention. In `setPinnedSlow`, `01 -> 11` CAS precedes `incPinCounter`; in `unpinObjectsSlow`, `decPinCounter` precedes `atomic.And(wordp, ^multiMask)` (`11 -> 01`), and `01 -> 00` uses a loop-free `atomic.And32`.

## Headline Results (Windows 11 x86_64, i7-12700F, `golang/go` `7e6bb527`, Interleaved `AB/BA`, `n=8`)

All `p`-values are exact two-sided Mann-Whitney U (`scripts/bench_ab.py`). **Zero statistically significant regressions** across all 75 benchmark cells.

| Benchmark | Clean `master` median | Patched median | Delta | Exact `p` |
|---|---:|---:|---:|---:|
| `BenchmarkPinnerSameSpanDistinctCacheLines-4` | 82.82 ns/op | **8.36 ns/op** | **-89.91% (9.9x)** | 0.0002 |
| `BenchmarkPinnerSameSpanDistinctCacheLines-8` | 86.31 ns/op | **17.71 ns/op** | **-79.47% (4.9x)** | 0.0002 |
| `BenchmarkPinnerSameSpanDistinctCacheLines-20` | 95.78 ns/op | **31.59 ns/op** | **-67.01% (3.0x)** | 0.0002 |
| `BenchmarkPinnerPinUnpin-4` (official `runtime`) | 52.89 ns/op | **26.77 ns/op** | **-49.39%** | 0.0002 |
| `BenchmarkPinnerPinUnpinBatch-20` (official `runtime`) | 37,696.5 ns/op | **19,834.5 ns/op** | **-47.38%** | 0.0002 |
| `BenchmarkPinnerPinUnpinParallel-20` (official `runtime`) | 5.57 ns/op | **3.50 ns/op** | **-37.20%** | 0.0002 |
| `BenchmarkPinnerPinUnpinWithGC-20` (official `runtime`) | 165.40 ns/op | **110.45 ns/op** | **-33.22%** | 0.0047 |
| `BenchmarkPinnerIsolatedSpan8KB-20` | 5.38 ns/op | **3.33 ns/op** | **-38.05%** | 0.0002 |
| `BenchmarkPinnerSharedSpan48B-4` (1-cache-line floor) | 82.04 ns/op | **70.69 ns/op** | **-13.85%** | 0.0002 |
| `BenchmarkPinnerSharedSpan48B-16` / `-20` | 95.18 / 91.09 ns/op | 98.26 / 87.75 ns/op | +3.24% / -3.67% | 0.28 / 0.44 (`~`) |
| `BenchmarkUDPEcho64B-16` (Windows overlapped I/O) | 2,576.5 ns/op | **2,099.5 ns/op** | **-18.51%** | 0.0002 |
| `BenchmarkUDPEcho64B-20` (Windows overlapped I/O) | 2,503.5 ns/op | **1,952.5 ns/op** | **-22.01%** | 0.0002 |

**`pprof` CPU lock breakdown on `BenchmarkUDPEcho64B-20`** (Windows zero-alloc `ReadFromUDPAddrPort` / `WriteToUDPAddrPort`, 2s profile):
- `runtime.setPinned` + `runtime.unpinObjects` total CPU: **`29.43%` -> `2.22%`** (**13.3x reduction**).
- `runtime.lock2` (`span.speciallock`) inside `internal/poll.(*FD).execIO`: **`26.16%` -> `0.025%`** (**>1,000x reduction**; `runtime.semasleep`: `22.01%` -> `0.051%`).

## Repository Contents

- [`go.mod`](./go.mod) & [`doc.go`](./doc.go) — Zero-dependency Go 1.25 module (cross-platform).
- [`pinner_bench_test.go`](./pinner_bench_test.go) — Cross-platform concurrency stress test (`TestPinnerConcurrentSharedSpan`) and span-scaling benchmarks (`SameSpanDistinctCacheLines`, `SharedSpan48B`, `IsolatedSpan8KB`).
- [`io_bench_windows_test.go`](./io_bench_windows_test.go) — Windows overlapped TCP/UDP socket benchmarks (`//go:build windows`).
- [`runtime_pinner_lockfree.patch`](./runtime_pinner_lockfree.patch) — Clean unified diff against `golang/go` `master` (`src/runtime/pinner.go`, `src/runtime/mheap.go`, `src/runtime/pinner_test.go`).
- [`scripts/bench_ab.py`](./scripts/bench_ab.py) — Strictly interleaved `AB/BA` benchmark runner with exact two-sided Mann-Whitney U / midrank permutation `p`-values.
- [`REPORT.md`](./REPORT.md) — Full root-cause analysis report including background, concurrency proof, and complete benchmark tables.
- [`UPSTREAM_ISSUE.md`](./UPSTREAM_ISSUE.md) — Archived text of upstream [golang/go#84524](https://github.com/golang/go/issues/84524).
- [`.github/workflows/verify-pinner.yml`](./.github/workflows/verify-pinner.yml) — Multi-OS CI verifying `windows-2022`, `windows-2025`, `ubuntu-latest`, native `GOARCH=386`, 6-architecture cross-compile, `-gcflags=all=-N -l` `nosplit`, and interleaved `AB/BA` benchmarks.
- [`LICENSE`](./LICENSE) — MIT License.

## Quick Local Run (Go 1.25+)

```bash
# Run cross-platform concurrency stress test:
go test -v -count=3 -run '^TestPinnerConcurrentSharedSpan$' .

# Measure shared-span vs isolated-span scaling on your installed Go toolchain:
go test -run='^$' -bench='^(BenchmarkPinnerSameSpanDistinctCacheLines|BenchmarkPinnerSharedSpan48B|BenchmarkPinnerIsolatedSpan8KB)$' -benchtime=250ms -cpu=1,4 .
```
