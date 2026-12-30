# Lock-Free Single-Pin Fast Path for Go's `runtime.Pinner`: Root-Cause Analysis and Verification

> **Scope**: Independent root-cause analysis of `span.speciallock` contention in `runtime.Pinner` (`src/runtime/pinner.go`) on `golang/go` `master` (baseline commit `7e6bb52768a80e5a21fb3d2f7ec7d33cd06131a5`, `go1.28-devel`), together with a cross-platform lock-free `00 <-> 01` CAS fast-path patch ([`runtime_pinner_lockfree.patch`](./runtime_pinner_lockfree.patch)), formal concurrency proof, and interleaved benchmark verification.

---

## 1. Cause-and-Effect Chain: How the Contention Emerged

### 1.1 Starting Observation

While profiling concurrent overlapped TCP and UDP workloads on Windows x86_64, CPU profiles showed an unexpected bottleneck: instead of spending CPU primarily in Winsock / IOCP syscalls or application framing, a large fraction of CPU samples landed inside `runtime.lock2` and `runtime.semasleep` called from `runtime.setPinned` and `runtime.unpinObjects` under `internal/poll.(*FD).execIO`.

### 1.2 Release History (Go 1.26 -> Go 1.27 -> Go 1.28 `master`)

Tracing the call path across Go releases shows exactly how this became a hot-path bottleneck:

1. **Go 1.26 (`go1.26.12`)**:
   - `internal/poll/fd_windows.go` already pinned the pooled `operation` struct (`operationPool`, 48 bytes) during overlapped I/O, while caller `[]byte` buffers and `wsaRsa` structs were not yet pinned.
2. **Go 1.27 (`go1.27.4`, CL 753560 / [golang/go#77975](https://github.com/golang/go/issues/77975))**:
   - CL 753560 (*`internal/poll: pin all objects needed during overlapped I/O`*) closed a genuine memory-safety gap by extending `src/internal/poll/fd_windows.go:278-295` so every `execIO` pins all Go objects referenced by the Windows kernel across the overlapped syscall via `fd.readPinner` / `fd.writePinner`:
     - pooled 48-byte `operation` structs (`operationPool`, ~170 objects packed per 8 KiB `mspan`),
     - caller `[]byte` buffers (`pinPtrsFromBuf`, where pooled 64 B–512 B buffers also densely pack into 8 KiB spans), and
     - pooled ~132-byte `wsaRsa` structs (`wsaRsaPool`) on UDP and Accept paths.
   - This change is strictly required for GC safety, and it multiplied the frequency of `Pinner.Pin`/`Pinner.Unpin` on every overlapped socket read/write (pushing an initial `BenchmarkUDPEcho64B-20` measurement from `1,905 ns/op` on Go 1.26.12 to `2,172 ns/op` on Go 1.27.4, `+14.0%`).
3. **Go 1.28 `master` (`7e6bb527`)**:
   - Upstream already landed valuable improvements, including the fast-path `ensureSwept()` check (`src/runtime/mgcsweep.go:519-524`), per-P `pinCounterCache`, and batched `unpinObjects` (`src/runtime/pinner.go`).
   - **However, the core synchronization bottleneck remains**: `setPinned` (`src/runtime/pinner.go:182`) and `unpinObjects` (`src/runtime/pinner.go:214`) still unconditionally acquire `lock(&span.speciallock)` on every single `Pin` and `Unpin` call, even when `span.pinnerBits` already exists and the object is simply toggling between unpinned (`00`) and singly pinned (`01`) with no `specialPinCounter` involved.

### 1.3 Why Distinct Objects Contend on `span.speciallock`

Go's memory allocator packs small objects of the same size class tightly into 8 KiB `mspan` pages:
- 48-byte `operation` structs (`operationPool`): ~170 objects share **one** `mspan` and **one** `span.speciallock`.
- 64-byte pooled I/O buffers: ~128 objects share **one** `mspan` and **one** `span.speciallock`.
- 8-byte pointer-containing structs: 1,008 objects (64-bit) or 992 objects (32-bit) share **one** `mspan` and **one** `span.speciallock` even though their `pinnerBits` span 4 completely separate 64-byte CPU cache lines.

Because `speciallock` guards the entire `mspan`, concurrent goroutines pinning **completely disjoint objects** that happen to reside in the same `mspan` serialize on a single mutex and rapidly escalate into `runtime.semasleep` OS-thread parking.

### 1.4 Why Existing Upstream Benchmarks Masked the Issue

In `src/runtime/pinner_test.go:563-595`:

```go
func BenchmarkPinnerPinUnpinParallel(b *testing.B) {
	b.RunParallel(func(pb *testing.PB) {
		p := new(obj) // Allocated inside RunParallel -> per-P mcache span
		for pb.Next() {
			var pinner runtime.Pinner
			pinner.Pin(p)
			pinner.Unpin()
		}
	})
}
```

Because each parallel worker allocates `new(obj)` *inside* `b.RunParallel`, every P draws from its own P-local `mcache` span. Workers therefore pin objects on separate spans with zero `span.speciallock` contention. In production workloads—Windows overlapped I/O (`operationPool` / `wsaRsaPool` / pooled buffers), cgo handle/struct pools, and `io_uring` request rings—objects allocated during warm-up or returned through `sync.Pool` routinely share spans across goroutines and Ps.

### 1.5 Real Windows Overlapped Socket I/O `pprof` Evidence

CPU profiling (`2s` capture) of zero-allocation `ReadFromUDPAddrPort` / `WriteToUDPAddrPort` loopback echo (`BenchmarkUDPEcho64B-20`) on clean `golang/go` `master` (`7e6bb527`) vs. patched `master`:

| Metric (`BenchmarkUDPEcho64B-20`, 2s CPU profile) | Clean `master` (`7e6bb527`) | Patched | Change |
|---|---:|---:|---:|
| End-to-end latency (during profile run) | `2,167 ns/op` | **`1,663 ns/op`** | **`-23.3%`** |
| `setPinned` + `unpinObjects` total CPU share | **`29.43%`** (`11.50s / 39.07s`) | **`2.22%`** (`1.75s / 78.91s`) | **`13.3x` reduction** |
| `runtime.lock2` (`span.speciallock`) in `internal/poll.(*FD).execIO` | **`26.16%`** (`10.22s / 39.07s`) | **`0.025%`** (`0.02s / 78.91s`) | **`>1,000x` reduction** |
| `runtime.semasleep` (mutex parking) CPU share | **`22.01%`** (`8.60s / 39.07s`) | **`0.051%`** (`0.04s / 78.91s`) | **`431x` reduction** |

Even on `master` (with the fast `ensureSwept()` check already present), over a quarter (`26.16%`) of total CPU time in concurrent Windows UDP overlapped I/O goes to `span.speciallock` contention and `semasleep` parking. With the lock-free single-pin fast path, that lock contention effectively disappears (`0.025%`).

---

## 2. Design and Concurrency Correctness Proof

### 2.1 Patch Architecture (`runtime_pinner_lockfree.patch`)

For any span whose `pinnerBits` bitmap has been allocated, each object occupies a 2-bit state `(multiBit, pinBit)`:
- `00`: unpinned, pin count = 0, no `specialPinCounter`.
- `01`: singly pinned, pin count = 1, no `specialPinCounter`.
- `11`: multi-pinned, pin count = `1 + specialPinCounter.counter` (`>= 2`).
- `10`: **unreachable** (structural invariant).

Key design elements:
1. **Uniform 4-byte-aligned 32-bit atomics on `pinnerBits`**:
   - `mspan.newPinnerBits()` allocates via `newMarkBits(uintptr(s.nelems) * 2)` (`src/runtime/mheap.go:2914`). `newArenaMayUnlock()` and `tryAlloc()` guarantee that every `pinnerBits` allocation is **8-byte aligned**, **padded to a multiple of 8 bytes**, and **zero-initialized** (including `nelems == 1` large spans, which receive 8 bytes).
   - A `//go:nosplit` helper `(*pinnerBits).wordOfObject(n uintptr) (wordp *uint32, pinMask, multiMask uint32)` computes the aligned `*uint32` word and bit masks using `goarch.BigEndian` byte shifts (`(3 - subByte) * 8` on big-endian; `subByte * 8` on little-endian). Because `bitIdx = 2*n` is always even, the 2-bit pair never crosses a byte boundary.
   - Replacing `pinState` / `ofObject` (`atomic.Load8` / `atomic.Store8`) with `wordOfObject` ensures all concurrent accesses (`isPinned`, `setPinned`, `setPinnedSlow`, `unpinObjects`, `unpinObjectsSlow`) use uniform 32-bit aligned atomics (`atomic.Load`, `atomic.Cas`, `atomic.And`, `atomic.And32`), eliminating mixed-width atomic hazards on every architecture.
2. **Bounded lock-free `00 <-> 01` fast paths**:
   - `setPinned`: after `acquirem()` and `span.ensureSwept()`, if `span.getPinnerBits() != nil`, attempts `00 -> 01` lock-free via `atomic.Cas(wordp, old, old|pinMask)` up to **3 attempts** on unrelated sibling-bit collisions in the same 32-bit word. On multipin (`old&(pinMask|multiMask) != 0`) or sustained contention, falls back to `//go:noinline setPinnedSlow`.
   - `unpinObjects`: provides a dedicated loop-free path for `len(refs) == 1` (up to 3 CAS attempts for `01 -> 00`). For `len(refs) > 1`, checks `refs[n]` before coalescing (so multipinned batches such as tiny blocks or repeated pins jump immediately to `unpinObjectsSlow`), coalesces distinct `01` objects within the same 32-bit word into one `clearMask` CAS (up to 3 retries per word), and falls back to `//go:noinline unpinObjectsSlow` for any remaining items.
3. **Outlined `//go:noinline` slow paths**:
   - Outlining keeps the fast-path stack frames minimal and avoids `runtime.newstack` growth on hot paths.
   - `setPinnedSlow` acquires `span.speciallock`, performs double-checked `newPinnerBits` allocation if needed, and then executes `00 -> 01` CAS or transitions `01 -> 11` via CAS **before** calling `span.incPinCounter(offset)`.
   - `unpinObjectsSlow` acquires `span.speciallock`:
     - For `11`, calls `span.decPinCounter(offset)` and, when the counter reaches 0, clears `multiMask` (`11 -> 01`) via **`atomic.And(wordp, ^multiMask)`** so concurrent fast-path updates to sibling objects in `wordp` are never lost.
     - For `01`, clears `pinMask` (`01 -> 00`) in one loop-free **`atomic.And32(wordp, ^pinMask)`** RMW (no spinning on unrelated fast-path traffic under `speciallock`), throwing `"runtime.Pinner: object already unpinned"` if the prior value already had `pinMask == 0`.

### 2.2 State-Transition & Linearizability Matrix

| Transition | Code Path | Holds `speciallock`? | Concurrency Proof |
|---|---|---:|---|
| `00 -> 01` | `setPinned` fast path or `setPinnedSlow` | Optional | `atomic.Cas` checks both bits are `00`. A losing caller either retries or reloads under `speciallock` and transitions `01 -> 11`. |
| `01 -> 11` | `setPinnedSlow` only | **Yes** | **`01 -> 11` CAS precedes `incPinCounter`**. If a concurrent lock-free `unpin` wins `01 -> 00`, the CAS fails and `setPinnedSlow` reloads `00` and does `00 -> 01`. Once `01 -> 11` succeeds, all lock-free paths reject `11` and wait on `speciallock` until `incPinCounter` completes. |
| `11 -> 11` | `setPinnedSlow` / `unpinObjectsSlow` only | **Yes** | Lock-free paths never touch an object whose `multiMask` is set; all counter mutations serialize under `speciallock`. |
| `11 -> 01` | `unpinObjectsSlow` only | **Yes** | **`decPinCounter` removes the counter before `atomic.And(wordp, ^multiMask)`**. While `multiMask` is set and `speciallock` is held, no other path can mutate this object's 2 bits; `atomic.And` preserves sibling-object fast-path updates in `wordp`. If the remaining pin holder concurrently fast-unpins `01 -> 00` immediately after `atomic.And`, `span.specials` is already clean (`C == 0`). |
| `01 -> 00` | `unpinObjects` fast / coalesced / `unpinObjectsSlow` | Optional | Fast-path CAS requires `old&(pinMask|multiMask) == pinMask` (never clears `11`). Slow path holds `speciallock` (blocking `01 -> 11` promotion) and clears `pinMask` via loop-free `atomic.And32`. |
| `10` | **Unreachable** | — | `multiMask` is only set via CAS from `01`, and `pinMask` is never cleared while `multiMask` is set. |

### 2.3 GC Sweep, Weak Memory Ordering, and Cross-Architecture Safety

1. **Exclusion with `mspan.sweep` / `refreshPinnerBits`**:
   - Both `setPinned` and `unpinObjects` hold `mp := acquirem()` (`mp.locks > 0`) from `span.ensureSwept()` through the final `pinnerBits` access. Because `mp.locks > 0` blocks STW (where `mheap_.sweepgen` advances by 2), a new sweep generation cannot start before `releasem(mp)`.
   - Within the current sweep generation, `mspan.sweep` executes `refreshPinnerBits()` strictly before `atomic.Store(&s.sweepgen, sweepgen)` (`src/runtime/mgcsweep.go:780`, Release/SeqCst), which synchronizes-with `atomic.Load(&s.sweepgen)` (Acquire/SeqCst) in `ensureSwept()`.
2. **Synchronization with lock-free `isPinned`**:
   - `isPinned` is `//go:nosplit` (cannot be preempted across STW / `nextMarkBitArenaEpoch`) and reads `span.getPinnerBits()` via `atomic.Loadp` (Acquire), pairing with `atomicstorep` (Release) in `setPinnerBits`. Across `01 <-> 11` transitions, `pinMask` remains set continuously.
3. **Weak memory architectures (ARM64 / PPC64 / RISC-V / Loong64 / MIPS / s390x)**:
   - Verified across `src/internal/runtime/atomic/*.{s,go}` and compiler SSA lowerings: `Load`, `Cas`, `And`, and `And32` carry Acquire-Release / SeqCst ordering on all supported Go architectures (e.g., `LDARW`/`LDCLRALW` on `arm64`, `LWSYNC`+`LWAR`/`STWCCC`+`LWSYNC` on `ppc64x`, `AMOANDW.aqrl` on `riscv64`, `AMANDDBW` on `loong64`, `LAN` on `s390x`).
4. **32-bit, big-endian, and `nosplit` verification**:
   - Cross-compiled `runtime` test binaries cleanly for `linux/{amd64,arm64,s390x,386,mips,ppc64}` (covering LE64, BE64, LE32, BE32).
   - Verified `nosplit` stack budgets with inlining disabled (`-gcflags="all=-N -l"`) on `linux/{amd64,arm64,s390x,386}`.
   - Executed the full `TestPinner*` suite (26/26 PASS, including `TestPinnerWordBoundaries` and `TestPinnerConcurrentSharedSpan`) and `BenchmarkPinnerPinUnpinSameSpanDistinctCacheLines` (`33.51 ns/op`) natively on 32-bit `GOARCH=386` (Windows WoW64).

---

## 3. Local Benchmark Results (Interleaved `AB/BA`, `n=8`, Exact Mann-Whitney U)

**Hardware & Baseline**: Windows 11 x86_64, Intel Core i7-12700F (20 logical CPUs), comparing clean `golang/go` `master` (`7e6bb527`) against the same commit with [`runtime_pinner_lockfree.patch`](./runtime_pinner_lockfree.patch). Test binaries were pre-compiled and executed in strictly alternating `AB, BA, AB, BA, ...` order across 8 rounds via [`scripts/bench_ab.py`](./scripts/bench_ab.py).

### 3.1 Official `runtime` Pinner Benchmarks (54 cells: 0 statistically significant regressions)

| Benchmark | Clean `master` (ns/op) | Patched (ns/op) | Delta | Exact `p` | Sig |
|---|---:|---:|---:|---:|:---:|
| `BenchmarkPinnerPinUnpin` (`-1` / `-4` / `-20`) | 50.05 / 52.89 / 56.28 | **27.58 / 26.77 / 29.65** | **-44.90% / -49.39% / -47.32%** | 0.0011 / 0.0002 / 0.0006 | **SIG** |
| `BenchmarkPinnerPinUnpinBatch` (`-1` / `-4` / `-20`) | 45,916 / 37,052 / 37,697 | **28,258 / 20,459 / 19,835** | **-38.46% / -44.78% / -47.38%** | 0.0003 / 0.0002 / 0.0002 | **SIG** |
| `BenchmarkPinnerPinUnpinWithGC` (`-1` / `-4` / `-20`) | 113.35 / 140.60 / 165.40 | **75.25 / 92.00 / 110.45** | **-33.61% / -34.57% / -33.22%** | 0.0002 / 0.0281 / 0.0047 | **SIG** |
| `BenchmarkPinnerPinUnpinTiny` (`-1` / `-4` / `-20`) | 58.91 / 63.93 / 70.28 | **37.24 / 35.12 / 29.05** | **-36.78% / -45.06% / -58.66%** | 0.0281 / 0.0003 / 0.0006 | **SIG** |
| `BenchmarkPinnerPinUnpinParallel` (`-1` / `-4` / `-20`) | 62.18 / 17.52 / 5.57 | **37.72 / 11.22 / 3.50** | **-39.33% / -35.95% / -37.20%** | 0.0019 / 0.0019 / 0.0002 | **SIG** |
| `BenchmarkPinnerPinUnpinParallelTiny` (`-1` / `-4` / `-20`) | 62.77 / 17.88 / 5.82 | **34.52 / 10.47 / 3.46** | **-45.01% / -41.43% / -40.52%** | 0.0076 / 0.0003 / 0.0002 | **SIG** |
| `BenchmarkPinnerPinUnpinDouble` (`-1` / `-4` / `-20`) | 132.10 / 129.60 / 142.15 | 94.90 / 87.20 / 91.72 | -28.16% / -32.71% / -35.48% | 0.1304 / 0.0830 / 0.0830 | `~` |
| `BenchmarkPinnerPinUnpinMultiple/3-20` | 150.70 | **119.90** | **-20.44%** | 0.0499 | **SIG** |
| `Multiple/{10,100}`, `BatchDouble`, `BatchTiny`, `AlreadyMultiPinned`, `ParallelDouble` | — | Statistically neutral | — | `0.10 - 1.00` | `~` |
| `BenchmarkPinnerIsPinned*` (all 12 cells) | 0.52 - 5.89 | 0.50 - 5.72 | Statistically neutral | `0.28 - 1.00` | `~` |

### 3.2 Shared-Span & Distinct-Cache-Line Scaling (`pinner_bench_test.go`)

| Benchmark | Clean `master` (ns/op) | Patched (ns/op) | Delta | Exact `p` | Sig |
|---|---:|---:|---:|---:|:---:|
| `BenchmarkPinnerSameSpanDistinctCacheLines` (`P=1`) | 47.68 | **24.70** | **-48.20%** | 0.0002 | **SIG** |
| `BenchmarkPinnerSameSpanDistinctCacheLines-4` | 82.82 | **8.36** | **-89.91% (9.9x)** | 0.0002 | **SIG** |
| `BenchmarkPinnerSameSpanDistinctCacheLines-8` | 86.31 | **17.71** | **-79.47% (4.9x)** | 0.0002 | **SIG** |
| `BenchmarkPinnerSameSpanDistinctCacheLines-16` | 92.34 | **31.12** | **-66.30% (3.0x)** | 0.0002 | **SIG** |
| `BenchmarkPinnerSameSpanDistinctCacheLines-20` | 95.78 | **31.59** | **-67.01% (3.0x)** | 0.0002 | **SIG** |
| `BenchmarkPinnerIsolatedSpan8KB` (`P=1`) | 43.75 | **25.38** | **-42.00%** | 0.0002 | **SIG** |
| `BenchmarkPinnerIsolatedSpan8KB-4` | 13.25 | **7.30** | **-44.90%** | 0.0002 | **SIG** |
| `BenchmarkPinnerIsolatedSpan8KB-16` | 5.95 | **3.58** | **-39.87%** | 0.0002 | **SIG** |
| `BenchmarkPinnerIsolatedSpan8KB-20` | 5.38 | **3.33** | **-38.05%** | 0.0002 | **SIG** |
| `BenchmarkPinnerSharedSpan48B` (`P=1`) | 46.61 | **26.02** | **-44.17%** | 0.0002 | **SIG** |
| `BenchmarkPinnerSharedSpan48B-4` | 82.04 | **70.69** | **-13.85%** | 0.0002 | **SIG** |
| `BenchmarkPinnerSharedSpan48B-8` | 93.02 | 86.97 | -6.50% | 0.5737 | `~` |
| `BenchmarkPinnerSharedSpan48B-16` | 95.18 | 98.26 | +3.24% | 0.2786 | `~` |
| `BenchmarkPinnerSharedSpan48B-20` | 91.09 | 87.75 | -3.67% | 0.4418 | `~` |

### 3.3 Real Windows Overlapped Socket I/O (`io_bench_windows_test.go`)

| Benchmark | Clean `master` (ns/op) | Patched (ns/op) | Delta | Exact `p` | Sig |
|---|---:|---:|---:|---:|:---:|
| `BenchmarkUDPEcho64B-4` | 4,979.0 | 4,761.0 | -4.38% | 0.4876 | `~` |
| `BenchmarkUDPEcho64B-8` | 3,419.5 | 3,069.0 | -10.25% | 0.1049 | `~` |
| `BenchmarkUDPEcho64B-16` | 2,576.5 | **2,099.5** | **-18.51%** | 0.0002 | **SIG** |
| `BenchmarkUDPEcho64B-20` | 2,503.5 | **1,952.5** | **-22.01%** | 0.0002 | **SIG** |
| `BenchmarkTCPEcho64BShared-4` / `-16` / `-20` | 9,470 / 4,357 / 4,079 | 9,250 / 4,361 / 4,036 | -2.32% / +0.09% / -1.04% | 0.37 / 0.80 / 0.59 | `~` |

### 3.4 Multi-OS GitHub Actions CI Verification ([Run #52692793100](https://github.com/haloka/go-runtime-pinner-lockfree/actions/runs/52692793100), 7/7 PASS)

All three hosted OS runners (`ubuntu-latest`, `windows-2022`, `windows-2025`, 4 vCPUs each) built the exact same pinned `golang/go` `master` commit (`7e6bb52768a80e5a21fb3d2f7ec7d33cd06131a5`), verified all patched `TestPinner*` / 10x stress / `GOARCH=386` / `-race` caller smoke / 6-arch cross-compile / `-gcflags=all=-N -l` `nosplit` / `go test -short runtime internal/poll` checks, and ran interleaved `AB/BA` (`n=8`) benchmarks:

| Benchmark | `ubuntu-latest` (4 vCPU) | `windows-2022` (4 vCPU) | `windows-2025` (4 vCPU) |
|---|---|---|---|
| `BenchmarkPinnerSameSpanDistinctCacheLines-4` | `128.80 -> 10.07 ns` (**`-92.18%`**, `p=0.0002`) | `122.65 -> 15.32 ns` (**`-87.51%`**, `p=0.0002`) | `128.45 -> 16.06 ns` (**`-87.49%`**, `p=0.0002`) |
| `BenchmarkPinnerPinUnpin-4` | `49.26 -> 23.80 ns` (**`-51.70%`**, `p=0.0002`) | `44.86 -> 31.51 ns` (**`-29.77%`**, `p=0.0002`) | `46.03 -> 31.79 ns` (**`-30.94%`**, `p=0.0002`) |
| `BenchmarkPinnerPinUnpinBatch-4` | `33,722 -> 16,403 ns` (**`-51.36%`**, `p=0.0002`) | `34,986 -> 27,706 ns` (**`-20.81%`**, `p=0.0002`) | `32,401 -> 26,057 ns` (**`-19.58%`**, `p=0.0002`) |
| `BenchmarkPinnerPinUnpinWithGC-4` | `152.25 -> 83.88 ns` (**`-44.90%`**, `p=0.0002`) | `209.10 -> 147.65 ns` (**`-29.39%`**, `p=0.0068`) | `208.45 -> 146.25 ns` (**`-29.84%`**, `p=0.0207`) |
| `BenchmarkPinnerPinUnpinParallel-4` | `18.29 -> 10.34 ns` (**`-43.47%`**, `p=0.0002`) | `21.82 -> 15.23 ns` (**`-30.18%`**, `p=0.0002`) | `22.68 -> 15.50 ns` (**`-31.68%`**, `p=0.0002`) |
| `BenchmarkPinnerIsolatedSpan8KB-4` | `18.13 -> 10.20 ns` (**`-43.78%`**, `p=0.0002`) | `21.84 -> 15.34 ns` (**`-29.75%`**, `p=0.0002`) | `22.80 -> 15.68 ns` (**`-31.19%`**, `p=0.0002`) |
| `BenchmarkPinnerSharedSpan48B-4` | `128.85 -> 154.95 ns` (`+20.26%`, `p=0.0003`) | `122.15 -> 87.68 ns` (**`-28.22%`**, `p=0.0002`) | `124.20 -> 82.02 ns` (**`-33.97%`**, `p=0.0002`) |
| `BenchmarkUDPEcho64B-4` (Windows I/O) | — | `3,742.5 -> 3,393.5 ns` (**`-9.33%`**, `p=0.0002`) | `4,213.5 -> 3,985.5 ns` (**`-5.41%`**, `p=0.0002`) |

On the low-noise `ubuntu-latest` VM, rare slow-path microbenchmarks also measure cleanly: `BenchmarkPinnerPinUnpinAlreadyMultiPinned-4` is `42.17 -> 46.01 ns` (`+3.84 ns` / `+9.11%`, `p=0.0002`), `BenchmarkPinnerPinUnpinMultiple/100-4` is `2,975 -> 3,121 ns` (`+4.91%`, `p=0.0002`), and `BenchmarkPinnerPinUnpinBatchTiny-4` is `61,234 -> 65,632 ns` (`+7.18%`, `p=0.0002`), while `BenchmarkPinnerPinUnpinDouble` (`-6.06%`), `Multiple/3-4` (`-4.87%`), `BatchDouble-4` (`-1.47%`), and `IsPinnedOnUnpinnedParallel` (`-14.95%`) all improve.

---

## 4. Physical Limits and Engineering Trade-Offs

1. **Single-cache-line tight-loop floor (`BenchmarkPinnerSharedSpan48B-16/20`)**:
   - An 8 KiB span holds ~170 48-byte objects whose `pinnerBits` total only 43 bytes—fitting entirely inside **one 64-byte CPU cache line**.
   - Under a synthetic zero-work tight loop with 16–20 cores hammering that single cache line, hardware cache-coherency transfer latency sets a hard floor (~85–95 ns/op).
   - **Why bounded 3-attempt CAS retry matters**: An unbounded `for { atomic.Cas }` retry loop suffered a MESI CAS storm on `SharedSpan48B-16` (`+34%`, `105.5 ns/op`) and could extend preemption-disabled (`acquirem()`) duration under extreme contention. Capping fast-path retries at **3 attempts** before falling back to `span.speciallock` (using Go's adaptive spinbit parking in `lock_spinbit.go`) eliminates the `SharedSpan48B-16` regression (`+3.2% / -3.7%`, `p > 0.27`), bounds `acquirem()` duration, and preserves full gains on `SharedSpan48B-4` (`-13.85%`), `SameSpanDistinctCacheLines-8` (`-79.47%`), and `UDPEcho64B-20` (`-22.01%`).
2. **Real I/O vs. synthetic tight loops**:
   - Real overlapped socket I/O and cgo calls perform kernel or C work between `Pin` and `Unpin`, so 20 cores do not continuously saturate one 64-byte line back-to-back. Almost every `Pin`/`Unpin` succeeds lock-free within 1–3 CAS attempts, cutting `runtime.semasleep` from `22.01%` to `0.051%`.
   - For loopback TCP echo (`TCPEcho64BShared`), kernel TCP framing and IOCP completion dominate `~95%+` of wall time, so end-to-end latency changes are small (`-1%` to `-2.3%`). For UDP echo (`UDPEcho64B`), each round-trip executes 4 overlapped I/O operations (8 `Pin` + 4 `Unpin`) over a lighter kernel path, yielding **`-18.5%` to `-22.0%`** end-to-end latency reduction at 16–20 cores.
