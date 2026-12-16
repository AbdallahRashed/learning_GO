package arena

// Handle refers to a value in a Slab. It's two integers, not a pointer:
// copying it is free, it contains nothing for the GC to scan, and a stale
// handle is detected instead of reading freed memory.
type Handle struct {
	index uint32
	gen   uint32 // generation of the slot when the handle was issued
}

type slot[T any] struct {
	val  T
	gen  uint32 // bumped on every Free: old handles stop matching
	used bool
}

// Slab is a generational arena: values live in one slice, freed slots are
// reused, and each reuse bumps the slot's generation. The same design as
// Rust's slotmap / generational-arena crates and many game engines'
// entity systems. The zero value is ready to use. Not safe for concurrent
// use.
type Slab[T any] struct {
	slots []slot[T]
	free  []uint32
	live  int
}

func (s *Slab[T]) Alloc(v T) Handle {
	s.live++
	if n := len(s.free); n > 0 {
		i := s.free[n-1]
		s.free = s.free[:n-1]
		s.slots[i].val, s.slots[i].used = v, true
		return Handle{i, s.slots[i].gen}
	}
	s.slots = append(s.slots, slot[T]{val: v, used: true})
	return Handle{uint32(len(s.slots) - 1), 0}
}

// Get returns a copy of the value, and false if h was freed (even if its
// slot has been reused since).
//
// It deliberately returns a copy, not a *T: a pointer into s.slots would
// silently go stale when the next Alloc grows the slice (see
// TestPointerIntoGrowingSliceGoesStale).
func (s *Slab[T]) Get(h Handle) (T, bool) {
	if !s.valid(h) {
		var zero T
		return zero, false
	}
	return s.slots[h.index].val, true
}

// Set replaces the value; false if h is stale.
func (s *Slab[T]) Set(h Handle, v T) bool {
	if !s.valid(h) {
		return false
	}
	s.slots[h.index].val = v
	return true
}

// Free releases h's slot; false if h was already freed.
func (s *Slab[T]) Free(h Handle) bool {
	if !s.valid(h) {
		return false
	}
	sl := &s.slots[h.index]
	var zero T
	sl.val = zero // drop references held by the value, so the GC can free them
	sl.used = false
	sl.gen++
	s.free = append(s.free, h.index)
	s.live--
	return true
}

func (s *Slab[T]) Len() int { return s.live }

func (s *Slab[T]) valid(h Handle) bool {
	return int(h.index) < len(s.slots) && s.slots[h.index].used && s.slots[h.index].gen == h.gen
}
