// Package weakcache is a cache that never keeps a value alive by itself.
//
// It maps keys to weak pointers (package weak, Go 1.24): as long as some
// other part of the program holds a value, Get returns it; once nobody
// does, the GC may free it, and a cleanup (runtime.AddCleanup, Go 1.24)
// removes its entry. Useful for "canonical" objects that are expensive to
// build but shouldn't pin memory: parsed configs, compiled templates,
// interned values.
package weakcache

import (
	"runtime"
	"sync"
	"weak"
)

// Cache is safe for concurrent use. The zero value is ready to use.
type Cache[K comparable, V any] struct {
	mu sync.Mutex
	m  map[K]weak.Pointer[V]
}

// Get returns the cached value for key, or nil if there is none or it
// has been garbage collected.
func (c *Cache[K, V]) Get(key K) *V {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.m[key].Value() // the zero weak.Pointer's Value() is nil too
}

// Put caches v under key, replacing any previous entry.
func (c *Cache[K, V]) Put(key K, v *V) {
	wp := weak.Make(v)
	c.mu.Lock()
	if c.m == nil {
		c.m = make(map[K]weak.Pointer[V])
	}
	c.m[key] = wp
	c.mu.Unlock()

	// When v becomes unreachable, remove its entry. Two rules:
	//  - the cleanup must not reference v (or v could never become
	//    unreachable), so it gets the key and the weak pointer as its arg;
	//  - only delete the entry if it is still *this* value's: the key may
	//    have been Put again with a new value since.
	runtime.AddCleanup(v, func(e entry[K, V]) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.m[e.key] == e.wp { // weak pointers compare equal iff made from the same pointer
			delete(c.m, e.key)
		}
	}, entry[K, V]{key, wp})
}

type entry[K comparable, V any] struct {
	key K
	wp  weak.Pointer[V]
}

// Len is the number of entries, including any whose value was collected
// but whose cleanup hasn't run yet.
func (c *Cache[K, V]) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.m)
}
