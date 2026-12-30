package pinnerlockfree

import (
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

// scanObj8 is pointer-containing so Go never packs multiple allocations into a
// tiny-allocator block. Size class 1 (8 bytes) fits 1,008 objects per 8 KiB
// span on 64-bit and 992 on 32-bit (after in-span heapBits); either layout
// spans 4 distinct 64-byte pinnerBits cache lines (256 object slots per line).
type scanObj8 struct {
	p *byte
}

// smallOp48 models internal/poll.operation (~48 bytes, ~170 objects per 8 KiB
// span -> 43 bytes of pinnerBits, all within one 64-byte cache line).
type smallOp48 struct {
	p *byte
	_ [40]byte
}

type isolatedOp8K struct {
	_ [8192]byte
}

// TestPinnerConcurrentSharedSpan stress-tests mixed single-pin (00 <-> 01),
// multipin (01 <-> 11), coalesced batch unpin, and concurrent GC sweep /
// refreshPinnerBits on objects packed into the same 32-bit pinnerBits word and
// the same 8 KiB mspan.
func TestPinnerConcurrentSharedSpan(t *testing.T) {
	iters := 20000
	if testing.Short() {
		iters = 2000
	}
	const nObjs = 64
	objs := make([]*smallOp48, nObjs)
	for i := range objs {
		objs[i] = new(smallOp48)
	}

	var wg sync.WaitGroup

	// 1) Distinct objects in the same pinnerBits word(s): lock-free 00 <-> 01.
	for i := 1; i <= 16; i++ {
		wg.Add(1)
		go func(o *smallOp48) {
			defer wg.Done()
			var p runtime.Pinner
			defer p.Unpin()
			for range iters {
				p.Pin(o)
				p.Unpin()
			}
		}(objs[i])
	}

	// 2) Same object hammered concurrently: 00 <-> 01 <-> 11 + specialPinCounter.
	sharedObj := objs[0]
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var p runtime.Pinner
			defer p.Unpin()
			for range iters / 2 {
				p.Pin(sharedObj)
				p.Pin(sharedObj)
				p.Unpin()
			}
		}()
	}

	// 3) Batch multi-object pin/unpin sharing words and mixing singly-pinned
	// and multipinned objects in one Pinner.Unpin call.
	for g := range 4 {
		wg.Add(1)
		go func(base int) {
			defer wg.Done()
			var p runtime.Pinner
			defer p.Unpin()
			for range iters / 2 {
				p.Pin(objs[base])
				p.Pin(objs[base+1])
				p.Pin(objs[base+2])
				p.Pin(sharedObj)
				p.Pin(objs[base+3])
				p.Unpin()
			}
		}(20 + g*4)
	}

	// 4) Throttled concurrent GC cycles to exercise sweep + refreshPinnerBits
	// without starving workers on GOMAXPROCS=1 or under -race.
	done := make(chan struct{})
	gcDone := make(chan struct{})
	go func() {
		defer close(gcDone)
		for {
			select {
			case <-done:
				return
			default:
				runtime.GC()
				time.Sleep(time.Millisecond)
			}
		}
	}()

	wg.Wait()
	close(done)
	<-gcDone
	runtime.GC()
}

// BenchmarkPinnerSameSpanDistinctCacheLines isolates span.speciallock contention
// from single-cache-line pinnerBits false sharing. All workers pin distinct
// 8-byte objects inside ONE 8 KiB mspan, distributed across the span's 4
// distinct 64-byte pinnerBits cache lines.
func BenchmarkPinnerSameSpanDistinctCacheLines(b *testing.B) {
	objs := make([]*scanObj8, 4096)
	for i := range objs {
		objs[i] = new(scanObj8)
	}

	bySpan := make(map[uintptr][]*scanObj8)
	for _, o := range objs {
		spanKey := uintptr(unsafe.Pointer(o)) >> 13
		bySpan[spanKey] = append(bySpan[spanKey], o)
	}

	var spanObjs []*scanObj8
	for _, list := range bySpan {
		if len(list) >= 832 {
			slices.SortFunc(list, func(a, b *scanObj8) int {
				pa, pb := uintptr(unsafe.Pointer(a)), uintptr(unsafe.Pointer(b))
				if pa < pb {
					return -1
				}
				if pa > pb {
					return 1
				}
				return 0
			})
			spanObjs = list
			break
		}
	}
	if len(spanObjs) < 832 {
		b.Skipf("could not find a single 8 KiB span with >= 832 8-byte objects (e.g. under -asan)")
	}

	// Partition into 4 buckets spaced by 256 object slots (= 64 bytes in pinnerBits).
	// Worker id gets bucket (id % 4), slot (id / 4): distinct objects and
	// round-robin across all 4 pinnerBits cache lines inside one mspan.
	maxSlots := min(256, len(spanObjs)-3*256)
	var next atomic.Uint64
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		id := int(next.Add(1) - 1)
		bucket := id % 4
		slot := (id / 4) % maxSlots
		o := spanObjs[bucket*256+slot]
		var p runtime.Pinner
		for pb.Next() {
			p.Pin(o)
			p.Unpin()
		}
	})
}

// BenchmarkPinnerSharedSpan48B models small pooled structs (like
// internal/poll.operation on Windows, ~48 bytes, ~170 objects per 8 KiB span).
// All workers pin distinct objects from ONE single 8 KiB span whose pinnerBits
// all sit in a single 64-byte cache line.
func BenchmarkPinnerSharedSpan48B(b *testing.B) {
	pool := make([]*smallOp48, 1024)
	for i := range pool {
		pool[i] = new(smallOp48)
	}
	bySpan := make(map[uintptr][]*smallOp48)
	for _, o := range pool {
		spanKey := uintptr(unsafe.Pointer(o)) >> 13
		bySpan[spanKey] = append(bySpan[spanKey], o)
	}
	var ops []*smallOp48
	for _, list := range bySpan {
		if len(list) >= 128 {
			ops = list
			break
		}
	}
	if len(ops) < 128 {
		b.Skipf("could not find a single 8 KiB span with >= 128 48-byte objects")
	}

	var next atomic.Uint64
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		idx := int(next.Add(1)-1) % len(ops)
		o := ops[idx]
		var p runtime.Pinner
		for pb.Next() {
			p.Pin(o)
			p.Unpin()
		}
	})
}

// BenchmarkPinnerIsolatedSpan8KB assigns each worker its own 8 KiB object
// (one object per span) whose 8-byte pinnerBits allocation is spaced >= 64
// bytes from other workers' pinnerBits allocations, isolating pure fast-path
// Pin+Unpin latency from both span.speciallock and pinnerBits false sharing.
func BenchmarkPinnerIsolatedSpan8KB(b *testing.B) {
	const stride = 8 // 8 * 8 bytes = 64 bytes per pinnerBits cache line
	n := max(64, runtime.GOMAXPROCS(0)*2)
	all := make([]*isolatedOp8K, n*stride)
	for i := range all {
		all[i] = new(isolatedOp8K)
	}

	// Pre-allocate pinnerBits sequentially in gcBitsArena so every stride'th
	// span's 8-byte pinnerBits lands on a distinct 64-byte cache line.
	var prime runtime.Pinner
	for _, o := range all {
		prime.Pin(o)
	}
	prime.Unpin()

	ops := make([]*isolatedOp8K, n)
	for i := range ops {
		ops[i] = all[i*stride]
	}

	var next atomic.Uint64
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		idx := int(next.Add(1)-1) % len(ops)
		o := ops[idx]
		var p runtime.Pinner
		for pb.Next() {
			p.Pin(o)
			p.Unpin()
		}
	})
}
