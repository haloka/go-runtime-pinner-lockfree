# Upstream `golang/go` Issue Draft

> **Status**: Opened as [golang/go#84524](https://github.com/golang/go/issues/84524).
> - Do **not** paste raw patches into the Issue body; link the companion repro/benchmark repository and submit the patch via Gerrit CL once maintainers confirm direction.

---

## Title

`runtime: Pinner.Pin/Unpin unconditionally acquire span.speciallock, causing contention on shared spans (e.g. Windows overlapped I/O)`

---

## Body

### Go version

```text
go version go1.27.4 windows/amd64
(also verified on master 7e6bb52768a80e5a21fb3d2f7ec7d33cd06131a5 / go1.28-devel)
```

### Background & What Happened

While profiling high-concurrency overlapped TCP/UDP I/O on Windows, `go tool pprof` showed `runtime.lock2` and `runtime.semasleep` under `internal/poll.(*FD).execIO` consuming **26.16% of total CPU time** (`runtime.setPinned` + `runtime.unpinObjects` combined: **29.43%**).

Tracing the cause:
1. In Go 1.27, CL 753560 (#77975) extended `internal/poll/fd_windows.go` (`execIO`) to pin all Go objects passed to overlapped Winsock calls—pooled 48-byte `operation` structs (`operationPool`), caller `[]byte` buffers (`pinPtrsFromBuf`), and pooled `wsaRsa` structs (`wsaRsaPool`)—via `fd.readPinner` / `fd.writePinner`. That change is essential for GC memory safety, and it made `Pinner.Pin`/`Pinner.Unpin` a hot per-syscall path.
2. On `master` (`7e6bb527`), `src/runtime/mgcsweep.go` already has the fast-path `ensureSwept()` check and `src/runtime/pinner.go` already has `pinCounterCache` and batched `unpinObjects`. **However, `setPinned` (`src/runtime/pinner.go:182`) and `unpinObjects` (`src/runtime/pinner.go:214`) still unconditionally acquire `lock(&span.speciallock)` on every call**, even for the dominant single-pin transition (`00 <-> 01`) where `span.pinnerBits` already exists and no `specialPinCounter` is touched.
3. Because Go's allocator packs many small objects into a single 8 KiB `mspan` (~170 48-byte `operation` structs, ~128 64-byte buffers, or 1,008 / 992 8-byte pointer-containing objects), concurrent goroutines pinning **completely distinct objects** that happen to share an `mspan` serialize on one `span.speciallock`.
4. Existing upstream parallel benchmarks (`BenchmarkPinnerPinUnpinParallel*` in `src/runtime/pinner_test.go:563-595`) allocate `new(obj)` *inside* `b.RunParallel`, placing each P's object on its own P-local `mcache` span and hiding shared-span `span.speciallock` contention.

Minimal cross-platform reproducer (allocates pointer-containing 8-byte objects so they occupy one 8 KiB span across 4 distinct 64-byte `pinnerBits` cache lines, isolating `span.speciallock` contention from `pinnerBits` false sharing):

```go
package pinnerrepro

import (
	"cmp"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"unsafe"
)

func BenchmarkPinnerSameSpanDistinctCacheLines(b *testing.B) {
	type scanObj8 struct{ p *byte }
	objs := make([]*scanObj8, 4096)
	for i := range objs {
		objs[i] = new(scanObj8)
	}
	bySpan := make(map[uintptr][]*scanObj8)
	for _, o := range objs {
		bySpan[uintptr(unsafe.Pointer(o))>>13] = append(bySpan[uintptr(unsafe.Pointer(o))>>13], o)
	}
	var spanObjs []*scanObj8
	for _, list := range bySpan {
		if len(list) >= 832 {
			slices.SortFunc(list, func(a, b *scanObj8) int {
				return cmp.Compare(uintptr(unsafe.Pointer(a)), uintptr(unsafe.Pointer(b)))
			})
			spanObjs = list
			break
		}
	}
	if len(spanObjs) < 832 {
		b.Skip("no single span with >= 832 8-byte objects")
	}
	maxSlots := min(256, len(spanObjs)-3*256)
	var next atomic.Uint64
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		id := int(next.Add(1) - 1)
		o := spanObjs[(id%4)*256+(id/4)%maxSlots]
		var p runtime.Pinner
		for pb.Next() {
			p.Pin(o)
			p.Unpin()
		}
	})
}
```

Run with `go test -run=^$ -bench=BenchmarkPinnerSameSpanDistinctCacheLines -cpu=1,4 .`.

Full cross-platform reproducer, Windows overlapped TCP/UDP benchmarks, `pprof` profiles, and multi-OS CI results: https://github.com/haloka/go-runtime-pinner-lockfree

### What did you see happen?

1. **Shared-span scaling collapses** on clean `master` (`7e6bb527`, Windows 11 amd64, i7-12700F):
   - `BenchmarkPinnerSameSpanDistinctCacheLines` (`P=1`): `47.68 ns/op`
   - `BenchmarkPinnerSameSpanDistinctCacheLines-4` (`P=4`): **`82.82 ns/op`** (negative scaling despite 4 distinct `pinnerBits` cache lines)
   - `BenchmarkPinnerSameSpanDistinctCacheLines-20` (`P=20`): **`95.78 ns/op`**
   - Same collapse reproduces on Linux (`ubuntu-latest`, 4 vCPU): `46.87 ns/op` (`P=1`) -> **`128.80 ns/op`** (`P=4`).
2. **Real Windows overlapped UDP echo (`BenchmarkUDPEcho64B-20`, pre-opened per-worker UDP socket pairs using `ReadFromUDPAddrPort`/`WriteToUDPAddrPort`)**:
   - `go tool pprof -top -focus='setPinned|unpinObjects'` shows **`29.43%` of total CPU** (`11.50s / 39.07s`) spent in `setPinned` + `unpinObjects`.
   - `go tool pprof -top -focus='runtime\.lock'` shows **`26.16%` of total CPU** (`10.22s / 39.07s`) spent in `runtime.lock2` (`span.speciallock`) under `internal/poll.(*FD).execIO` (`22.01%` in `runtime.semasleep`).

### Proposed approach

Add a lock-free 32-bit atomic fast path for single-pin `00 <-> 01` transitions in `src/runtime/pinner.go`, benefiting all OSes and all `runtime.Pinner` users:

- `newPinnerBits()` allocates via `newMarkBits(uintptr(s.nelems) * 2)`, which is guaranteed 8-byte aligned and 8-byte padded for every span (including `nelems == 1`).
- Replace `pinState` / `atomic.Load8` / `atomic.Store8` with uniform 4-byte-aligned 32-bit atomics (`atomic.Load`, `atomic.Cas`, `atomic.And`, `atomic.And32`) via a `//go:nosplit` helper `wordOfObject` (handling `goarch.BigEndian` byte shifts; 2-bit pairs never cross a byte boundary). This also eliminates mixed-width atomic accesses in `isPinned`.
- Under `acquirem()` + `span.ensureSwept()` (which already excludes concurrent `mspan.sweep` / `refreshPinnerBits`), attempt `00 -> 01` in `setPinned` and `01 -> 00` in `unpinObjects` (including same-word batch coalescing) lock-free with a bounded retry limit (3 attempts), falling back to `//go:noinline` `setPinnedSlow` / `unpinObjectsSlow` under `span.speciallock` for `pinnerBits` creation, multipin counters (`01 -> 11 -> 01`), or sustained single-word contention.
- In `setPinnedSlow`, CAS `01 -> 11` *before* `incPinCounter`; in `unpinObjectsSlow`, call `decPinCounter` *before* `atomic.And(wordp, ^multiMask)` (`11 -> 01`), and use loop-free `atomic.And32(wordp, ^pinMask)` for `01 -> 00`.

### Prototype verification (`golang/go` `master` `7e6bb527`, interleaved `AB/BA`, `n=8`, exact two-sided Mann-Whitney U)

Zero statistically significant regressions across all 54 official `runtime` `BenchmarkPinner*` cells and all 21 shared-span / Windows I/O cells:

| Benchmark | Clean `master` | Patched | Delta | Exact `p` |
|---|---:|---:|---:|---:|
| `BenchmarkPinnerSameSpanDistinctCacheLines-4` | 82.82 ns/op | 8.36 ns/op | **-89.91%** | 0.0002 |
| `BenchmarkPinnerSameSpanDistinctCacheLines-8` | 86.31 ns/op | 17.71 ns/op | **-79.47%** | 0.0002 |
| `BenchmarkPinnerSameSpanDistinctCacheLines-20` | 95.78 ns/op | 31.59 ns/op | **-67.01%** | 0.0002 |
| `BenchmarkPinnerPinUnpin-4` | 52.89 ns/op | 26.77 ns/op | **-49.39%** | 0.0002 |
| `BenchmarkPinnerPinUnpinBatch-20` | 37,696 ns/op | 19,835 ns/op | **-47.38%** | 0.0002 |
| `BenchmarkPinnerPinUnpinParallel-20` | 5.57 ns/op | 3.50 ns/op | **-37.20%** | 0.0002 |
| `BenchmarkPinnerPinUnpinWithGC-20` | 165.40 ns/op | 110.45 ns/op | **-33.22%** | 0.0047 |
| `BenchmarkPinnerIsolatedSpan8KB-20` | 5.38 ns/op | 3.33 ns/op | **-38.05%** | 0.0002 |
| `BenchmarkPinnerSharedSpan48B-4` (single 64B cache line) | 82.04 ns/op | 70.69 ns/op | **-13.85%** | 0.0002 |
| `BenchmarkPinnerSharedSpan48B-16` / `-20` | 95.18 / 91.09 | 98.26 / 87.75 | +3.24% / -3.67% | 0.28 / 0.44 (`~`) |
| `BenchmarkUDPEcho64B-16` (Windows overlapped I/O) | 2,576.5 ns/op | 2,099.5 ns/op | **-18.51%** | 0.0002 |
| `BenchmarkUDPEcho64B-20` (Windows overlapped I/O) | 2,503.5 ns/op | 1,952.5 ns/op | **-22.01%** | 0.0002 |

On `BenchmarkUDPEcho64B-20`, `pprof` CPU time in `setPinned`+`unpinObjects` drops from **`29.43%` to `2.22%`**, and `runtime.lock2` inside `internal/poll.(*FD).execIO` drops from **`26.16%` to `0.025%`**.

Multi-OS CI verification on `golang/go` `7e6bb527` ([Actions Run #52692793100](https://github.com/haloka/go-runtime-pinner-lockfree/actions/runs/52692793100), 7/7 PASS, interleaved `AB/BA`, `n=8`):
- **`ubuntu-latest` (4 vCPU)**: `SameSpanDistinctCacheLines-4` **`-92.18%`** (`128.80 -> 10.07 ns`), `PinUnpin-4` **`-51.70%`**, `PinUnpinBatch-4` **`-51.36%`**, `PinUnpinParallel-4` **`-43.47%`** (all `p=0.0002`); rare already-multipinned slow path `AlreadyMultiPinned-4` is `+3.84 ns` (`42.17 -> 46.01 ns`, `+9.11%`).
- **`windows-2022` (4 vCPU)**: `SameSpanDistinctCacheLines-4` **`-87.51%`** (`122.65 -> 15.32 ns`), `PinUnpin-4` **`-29.77%`**, `SharedSpan48B-4` **`-28.22%`**, `UDPEcho64B-4` **`-9.33%`** (all `p=0.0002`).
- **`windows-2025` (4 vCPU)**: `SameSpanDistinctCacheLines-4` **`-87.49%`** (`128.45 -> 16.06 ns`), `PinUnpin-4` **`-30.94%`**, `SharedSpan48B-4` **`-33.97%`**, `UDPEcho64B-4` **`-5.41%`** (all `p=0.0002`).

Note on `BenchmarkPinnerSharedSpan48B`: for 48-byte objects packed ~170 per 8 KiB span, all objects' `pinnerBits` fit inside a single 64-byte cache line (43 bytes), so a synthetic zero-work tight loop hits the single-cache-line hardware floor (`+20.3%` on a 4-vCPU Linux VM, `-13.9%` to `-34.0%` faster on Windows 11 / Server 2022 / Server 2025, neutral at 16–20 cores). Capping fast-path CAS retries at 3 avoids unbounded MESI spin storms and keeps `acquirem()` latency strictly bounded while winning heavily on distinct cache lines and real I/O.

Tests verified: `go test -short runtime internal/poll`, full `TestPinner*` (including new `TestPinnerWordBoundaries` and `TestPinnerConcurrentSharedSpan`), native `GOARCH=386` execution, cross-compilation for `linux/{amd64,arm64,s390x,386,mips,ppc64}`, and `-gcflags=all=-N -l` `nosplit` checks across `amd64/arm64/s390x/386`.

Happy to send a Gerrit CL if this direction looks good to the runtime team.

### How did you discover this issue?

Discovered while benchmarking and CPU-profiling (`go tool pprof`) high-concurrency TCP/UDP and HTTP/1.1 workloads on Windows after upgrading to Go 1.27.4. The CPU profile showed unexpectedly high `runtime.lock2` / `runtime.semasleep` time inside `internal/poll.(*FD).execIO` -> `runtime.setPinned` / `runtime.unpinObjects`. Inspecting `internal/poll/fd_windows.go` and `runtime/pinner.go` on `master` confirmed that `span.speciallock` is still taken unconditionally on every single-pin/unpin call, which I then isolated into the minimal cross-platform shared-span benchmark above and verified across Linux and Windows Server runners.
