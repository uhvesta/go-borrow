package own_test

import (
	"slices"
	"sync"
	"testing"

	"github.com/uhvesta/go-borrow/own"
)

type sampleStruct struct {
	Name  string
	Count int
	Tags  []string
}

func TestOwnBasicOperations(t *testing.T) {
	o := own.New(42)
	if got := o.Get(); got != 42 {
		t.Fatalf("Get() = %d, want 42", got)
	}

	o.Set(100)
	if got := o.Get(); got != 100 {
		t.Fatalf("after Set(100), Get() = %d, want 100", got)
	}

	old := o.Replace(200)
	if old != 100 {
		t.Fatalf("Replace(200) returned %d, want 100", old)
	}
	if got := o.Get(); got != 200 {
		t.Fatalf("after Replace(200), Get() = %d, want 200", got)
	}

	inner := o.IntoInner()
	if inner != 200 {
		t.Fatalf("IntoInner() = %d, want 200", inner)
	}
	if got := o.Get(); got != 0 {
		t.Fatalf("after IntoInner(), Get() = %d, want zero value 0", got)
	}
}

func TestOwnDrop(t *testing.T) {
	o := own.New("hello")
	o.Drop()
	if got := o.Get(); got != "" {
		t.Fatalf("after Drop(), Get() = %q, want empty string", got)
	}

	s := own.New(sampleStruct{Name: "item", Count: 5, Tags: []string{"a"}})
	s.Drop()
	got := s.Get()
	if got.Name != "" || got.Count != 0 || got.Tags != nil {
		t.Fatalf("after Drop(), Get() = %+v, want zero struct", got)
	}
}

func TestMoveAndClone(t *testing.T) {
	src := own.New(sampleStruct{
		Name:  "original",
		Count: 1,
		Tags:  []string{"x", "y"},
	})

	moved := own.Move(src)
	if got := moved.Get(); got.Name != "original" || got.Count != 1 {
		t.Fatalf("Move() produced %+v, want original/1", got)
	}

	// Deep clone via Clone with custom function.
	r := moved.Borrow()
	cloned := own.Clone(r, func(v sampleStruct) sampleStruct {
		v.Tags = slices.Clone(v.Tags)
		return v
	})

	// Mutating the clone's slice must not affect the original.
	cm := cloned.BorrowMut()
	cm.Ptr().Tags[0] = "modified"
	cm.Ptr().Name = "cloned"

	if moved.Get().Tags[0] != "x" {
		t.Fatalf("original tags mutated: got %v, want [x y]", moved.Get().Tags)
	}
	if cloned.Get().Name != "cloned" || cloned.Get().Tags[0] != "modified" {
		t.Fatalf("cloned value unexpected: %+v", cloned.Get())
	}

	// Shallow clone with nil fn.
	num := own.New(77)
	numClone := own.Clone(num.Borrow(), nil)
	if numClone.Get() != 77 {
		t.Fatalf("Clone with nil fn = %d, want 77", numClone.Get())
	}
}

func TestRefBorrowAndReborrow(t *testing.T) {
	o := own.New(10)
	r1 := o.Borrow()
	r2 := o.Borrow()
	r3 := r1.Reborrow()

	if r1.Deref() != 10 || r2.Deref() != 10 || r3.Deref() != 10 {
		t.Fatalf("unexpected deref values: r1=%d r2=%d r3=%d", r1.Deref(), r2.Deref(), r3.Deref())
	}
}

func TestBorrowField(t *testing.T) {
	o := own.New(sampleStruct{Name: "alpha", Count: 7})
	r := o.Borrow()

	nameRef := own.BorrowField(r, func(s *sampleStruct) *string { return &s.Name })
	countRef := own.BorrowField(r, func(s *sampleStruct) *int { return &s.Count })

	if nameRef.Deref() != "alpha" {
		t.Fatalf("nameRef.Deref() = %q, want %q", nameRef.Deref(), "alpha")
	}
	if countRef.Deref() != 7 {
		t.Fatalf("countRef.Deref() = %d, want 7", countRef.Deref())
	}
}

func TestBorrowSlice(t *testing.T) {
	o := own.New([]int{10, 20, 30, 40, 50})
	r := o.Borrow()

	subRef := own.BorrowSlice(r, 1, 4)
	got := subRef.Deref()
	want := []int{20, 30, 40}
	if !slices.Equal(got, want) {
		t.Fatalf("BorrowSlice(1, 4) = %v, want %v", got, want)
	}
	if cap(got) != len(want) {
		t.Fatalf("cap(BorrowSlice(1, 4)) = %d, want %d (capacity capped)", cap(got), len(want))
	}

	// Empty subslice.
	emptyRef := own.BorrowSlice(r, 2, 2)
	if len(emptyRef.Deref()) != 0 {
		t.Fatalf("BorrowSlice(2, 2) len = %d, want 0", len(emptyRef.Deref()))
	}
}

func TestMutOperations(t *testing.T) {
	o := own.New(sampleStruct{Name: "init", Count: 1})

	m := o.BorrowMut()
	if m.Deref().Name != "init" {
		t.Fatalf("m.Deref().Name = %q, want init", m.Deref().Name)
	}

	// In-place mutation via Ptr().
	m.Ptr().Count = 42
	if m.Deref().Count != 42 {
		t.Fatalf("after Ptr() mutation, Count = %d, want 42", m.Deref().Count)
	}

	// ReborrowMut.
	m2 := m.ReborrowMut()
	m2.Set(sampleStruct{Name: "updated", Count: 99})
	if m.Deref().Name != "updated" || m.Deref().Count != 99 {
		t.Fatalf("after ReborrowMut.Set, got %+v", m.Deref())
	}

	// Downgrade via AsRef.
	r := m.AsRef()
	if r.Deref().Name != "updated" || r.Deref().Count != 99 {
		t.Fatalf("AsRef().Deref() = %+v, want updated/99", r.Deref())
	}

	// Owner observes all mutations.
	if got := o.Get(); got.Name != "updated" || got.Count != 99 {
		t.Fatalf("owner Get() = %+v, want updated/99", got)
	}
}

func TestBorrowFieldMut(t *testing.T) {
	o := own.New(sampleStruct{Name: "before", Count: 3})
	m := o.BorrowMut()

	nameMut := own.BorrowFieldMut(m, func(s *sampleStruct) *string { return &s.Name })
	nameMut.Set("after")

	countMut := own.BorrowFieldMut(m, func(s *sampleStruct) *int { return &s.Count })
	*countMut.Ptr() += 10

	got := o.Get()
	if got.Name != "after" || got.Count != 13 {
		t.Fatalf("after BorrowFieldMut, owner = %+v, want after/13", got)
	}
}

func TestSharedConcurrentReads(t *testing.T) {
	s := own.NewShared(sampleStruct{Name: "shared-config", Count: 123})
	if got := s.Deref(); got.Name != "shared-config" || got.Count != 123 {
		t.Fatalf("Deref() = %+v, want shared-config/123", got)
	}

	const workers = 16
	const iterations = 100
	var wg sync.WaitGroup
	wg.Add(workers)

	for range workers {
		handle := s.Clone()
		go func(h own.Shared[sampleStruct]) {
			defer wg.Done()
			for range iterations {
				v := h.Deref()
				if v.Name != "shared-config" || v.Count != 123 {
					t.Errorf("concurrent Deref() = %+v, want shared-config/123", v)
					return
				}
			}
		}(handle)
	}
	wg.Wait()
}

func TestWith(t *testing.T) {
	o := own.New(sampleStruct{
		Name:  "scoped-read",
		Count: 5,
		Tags:  []string{"a", "b", "c"},
	})
	r := o.Borrow()

	tagCount := own.With(r, func(s *sampleStruct) int {
		return len(s.Tags)
	})
	if tagCount != 3 {
		t.Fatalf("With(len(Tags)) = %d, want 3", tagCount)
	}

	summary := own.With(r, func(s *sampleStruct) string {
		return s.Name + ":" + s.Tags[1]
	})
	if summary != "scoped-read:b" {
		t.Fatalf("With(summary) = %q, want %q", summary, "scoped-read:b")
	}

	// Map inspection without shallow-copying the map header out.
	m := own.New(map[string]int{"x": 10, "y": 20})
	sum := own.With(m.Borrow(), func(mp *map[string]int) int {
		total := 0
		for _, v := range *mp {
			total += v
		}
		return total
	})
	if sum != 30 {
		t.Fatalf("With(map sum) = %d, want 30", sum)
	}
}

func TestWithMut(t *testing.T) {
	o := own.New(sampleStruct{
		Name:  "mutable",
		Count: 1,
		Tags:  []string{"init"},
	})
	m := o.BorrowMut()

	newLen := own.WithMut(m, func(s *sampleStruct) int {
		s.Count += 9
		s.Tags = append(s.Tags, "added")
		return len(s.Tags)
	})
	if newLen != 2 {
		t.Fatalf("WithMut returned %d, want 2", newLen)
	}

	got := o.Get()
	if got.Count != 10 || !slices.Equal(got.Tags, []string{"init", "added"}) {
		t.Fatalf("after WithMut, owner = %+v, want Count=10 Tags=[init added]", got)
	}
}

func TestWithMutDo(t *testing.T) {
	o := own.New(map[string]int{"a": 1})
	m := o.BorrowMut()

	own.WithMutDo(m, func(mp *map[string]int) {
		(*mp)["b"] = 2
		(*mp)["a"] = 42
	})

	valA := own.With(o.Borrow(), func(mp *map[string]int) int { return (*mp)["a"] })
	valB := own.With(o.Borrow(), func(mp *map[string]int) int { return (*mp)["b"] })
	if valA != 42 || valB != 2 {
		t.Fatalf("after WithMutDo, map values = (a:%d, b:%d), want (42, 2)", valA, valB)
	}
}

func TestMutexConcurrentUpdates(t *testing.T) {
	m := own.NewMutex(sampleStruct{Name: "counter", Count: 0})

	const workers = 16
	const iterations = 100
	var wg sync.WaitGroup
	wg.Add(workers)

	for range workers {
		h := m.Clone()
		go func(mu own.Mutex[sampleStruct]) {
			defer wg.Done()
			for range iterations {
				mu.WithLock(func(g own.Mut[sampleStruct]) {
					own.WithMutDo(g, func(s *sampleStruct) {
						s.Count++
					})
				})
			}
		}(h)
	}
	wg.Wait()

	got := own.WithLock(m, func(g own.Mut[sampleStruct]) int {
		return g.Deref().Count
	})
	if got != workers*iterations {
		t.Fatalf("after concurrent Mutex updates, Count = %d, want %d", got, workers*iterations)
	}
}

func TestRWMutexConcurrentReadWrite(t *testing.T) {
	rw := own.NewRWMutex(map[string]int{"k": 0})

	const writers = 8
	const readers = 8
	const iterations = 50
	var wg sync.WaitGroup
	wg.Add(writers + readers)

	for range writers {
		h := rw.Clone()
		go func(mu own.RWMutex[map[string]int]) {
			defer wg.Done()
			for range iterations {
				mu.WithLock(func(g own.Mut[map[string]int]) {
					own.WithMutDo(g, func(mp *map[string]int) {
						(*mp)["k"]++
					})
				})
			}
		}(h)
	}
	for range readers {
		h := rw.Clone()
		go func(mu own.RWMutex[map[string]int]) {
			defer wg.Done()
			for range iterations {
				mu.WithRLock(func(g own.Ref[map[string]int]) {
					_ = own.With(g, func(mp *map[string]int) int {
						return (*mp)["k"]
					})
				})
			}
		}(h)
	}
	wg.Wait()

	got := own.WithRLock(rw, func(g own.Ref[map[string]int]) int {
		return own.With(g, func(mp *map[string]int) int { return (*mp)["k"] })
	})
	if got != writers*iterations {
		t.Fatalf("after concurrent RWMutex updates, k = %d, want %d", got, writers*iterations)
	}
	next := own.WithRWLock(rw, func(g own.Mut[map[string]int]) int {
		return own.WithMut(g, func(mp *map[string]int) int {
			(*mp)["k"] += 5
			return (*mp)["k"]
		})
	})
	if next != writers*iterations+5 {
		t.Fatalf("after WithRWLock, k = %d, want %d", next, writers*iterations+5)
	}
}
