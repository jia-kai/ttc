package capture

import (
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
)

func TestPooledPairAndActiveRingLRU(t *testing.T) {
	p := NewPool(24)
	out, errOut := p.NewBuffer(8), p.NewBuffer(4)
	out.Write([]byte("out"))
	errOut.Write([]byte("err"))
	var evictions int
	var entry *Entry
	entry = p.Retain(out, errOut, 4, func() {
		evictions++
		if used, _ := p.Stats(); used != 16 || entry.Touch() {
			t.Errorf("callback before eviction and write completed, used=%d", used)
		}
	})
	if used, _ := p.Stats(); used != 16 || p.allocated.Len() != 1 || entry == nil {
		t.Fatalf("pair: %d bytes, %d items, entry=%v", used, p.allocated.Len(), entry)
	}
	a, b, c := p.NewBuffer(8), p.NewBuffer(8), p.NewBuffer(8)
	a.Write([]byte("a"))
	if !entry.Touch() {
		t.Fatal("resident entry not promoted")
	}
	b.Write([]byte("b"))
	if a.Equals("a") || !entry.Touch() || evictions != 0 {
		t.Fatal("active ring should have been evicted first")
	}
	b.Touch()
	out.Touch() // No longer an individual ring.
	c.Write([]byte("c"))
	if entry.Touch() || evictions != 1 || !b.Equals("b") || !c.Equals("c") {
		t.Fatal("pair not evicted together")
	}
	if !out.Equals("out") || !errOut.Equals("err") {
		t.Fatal("eviction destroyed an admitted reader's output")
	}
	p.Clear()
	if evictions != 1 {
		t.Fatal("eviction callback repeated")
	}
}

func TestRetainRejectsOversizeAndFullyLostOutput(t *testing.T) {
	p := NewPool(16)
	unexpected := func() { t.Error("rejected entry got an eviction callback") }
	for _, charge := range []int{9, math.MaxInt} {
		out := p.NewBuffer(8)
		out.Write([]byte("a"))
		if e := p.Retain(out, nil, charge, unexpected); e != nil || e.Touch() {
			t.Fatal("accepted oversized pair")
		}
		if used, _ := p.Stats(); used != 0 || !out.Equals("a") {
			t.Fatalf("rejection failed to detach ring: %d", used)
		}
	}
	out, errOut := p.NewBuffer(8), p.NewBuffer(8)
	out.Write([]byte("out"))
	errOut.Write([]byte("err"))
	p.NewBuffer(8).Write([]byte("x"))
	p.NewBuffer(8).Write([]byte("y"))
	if p.Retain(out, p.NewBuffer(8), 1, unexpected) != nil || p.Retain(nil, errOut, 1, unexpected) != nil {
		t.Fatal("retained fully lost output")
	}
	if used, _ := p.Stats(); used != 16 {
		t.Fatalf("rejection disturbed other entries: %d", used)
	}
	p.Clear()
}

func TestRetainPartialAndEmptyPairs(t *testing.T) {
	p := NewPool(16)
	var evicted []string
	callback := func(name string) func() {
		return func() {
			p.Stats() // Must be callable from Retain and Clear callbacks.
			evicted = append(evicted, name)
		}
	}
	out, errOut := p.NewBuffer(8), p.NewBuffer(4)
	out.Write([]byte("out"))
	errOut.Write([]byte("err"))
	p.NewBuffer(8).Write([]byte("x")) // Only out was lost.
	partial := p.Retain(out, errOut, 4, callback("partial"))
	if !partial.Touch() || out.Equals("out") || !errOut.Equals("err") {
		t.Fatal("expected a partially retained pair")
	}
	empty := p.Retain(p.NewBuffer(8), p.NewBuffer(8), 8, callback("empty"))
	if !empty.Touch() || len(evicted) != 0 {
		t.Fatal("empty job should fit by evicting an ordinary ring")
	}
	file := p.Retain(nil, nil, 16, callback("file"))
	if !file.Touch() || empty.Touch() || partial.Touch() || !slices.Equal(evicted, []string{"partial", "empty"}) {
		t.Fatalf("unexpected evictions: %v", evicted)
	}
	p.Clear()
	p.Clear()
	if used, _ := p.Stats(); used != 0 || file.Touch() || !slices.Equal(evicted, []string{"partial", "empty", "file"}) {
		t.Fatalf("after clear: %d bytes, evicted %v", used, evicted)
	}
}

func TestConcurrentRetainAndTouch(t *testing.T) {
	p := NewPool(64)
	var wg sync.WaitGroup
	var admitted, evicted atomic.Int32
	for range 8 {
		wg.Go(func() {
			for range 100 {
				b := p.NewBuffer(8)
				b.Write([]byte("output"))
				b.Touch()
				if e := p.Retain(b, nil, 4, func() { evicted.Add(1) }); e != nil {
					admitted.Add(1)
					e.Touch()
					if !b.Equals("output") {
						t.Error("lost admitted reader bytes")
					}
				}
			}
		})
	}
	wg.Wait()
	p.Clear()
	if evicted.Load() != admitted.Load() {
		t.Fatalf("%d admitted, %d evicted", admitted.Load(), evicted.Load())
	}
}
