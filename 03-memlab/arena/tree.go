// Package arena shows memory you manage yourself, inside a GC'd language:
// pointer-free data the GC doesn't need to scan, a slab allocator with
// generational handles, and memory outside the Go heap (mmap).
package arena

// PtrNode is a classic binary-tree node: two pointers the GC must follow.
type PtrNode struct {
	Left, Right *PtrNode
	Key         int64
}

// BuildPtrTree builds a balanced tree with keys 0..n-1.
func BuildPtrTree(n int) *PtrNode {
	var build func(lo, hi int) *PtrNode
	build = func(lo, hi int) *PtrNode { // a recursive closure must be declared first
		if lo >= hi {
			return nil
		}
		mid := (lo + hi) / 2
		return &PtrNode{Left: build(lo, mid), Right: build(mid+1, hi), Key: int64(mid)}
	}
	return build(0, n)
}

func (t *PtrNode) Sum() int64 {
	if t == nil { // methods can be called on a nil pointer receiver
		return 0
	}
	return t.Key + t.Left.Sum() + t.Right.Sum()
}

// IdxNode is the same node with int32 indexes instead of pointers. The
// struct contains no pointers, so a []IdxNode lives in a "noscan" span:
// the GC knows there is nothing to follow inside and never reads it.
type IdxNode struct {
	Left, Right int32 // -1 = none
	Key         int64
}

// IdxTree keeps every node in one slice: one allocation, contiguous.
type IdxTree struct {
	Nodes []IdxNode
	Root  int32
}

func BuildIdxTree(n int) *IdxTree {
	t := &IdxTree{Nodes: make([]IdxNode, 0, n)}
	var build func(lo, hi int) int32
	build = func(lo, hi int) int32 {
		if lo >= hi {
			return -1
		}
		mid := (lo + hi) / 2
		i := int32(len(t.Nodes))
		t.Nodes = append(t.Nodes, IdxNode{Key: int64(mid)})
		l, r := build(lo, mid), build(mid+1, hi)
		t.Nodes[i].Left, t.Nodes[i].Right = l, r // index, not pointer: safe after append
		return i
	}
	t.Root = build(0, n)
	return t
}

func (t *IdxTree) Sum() int64 {
	var sum func(i int32) int64
	sum = func(i int32) int64 {
		if i < 0 {
			return 0
		}
		n := &t.Nodes[i]
		return n.Key + sum(n.Left) + sum(n.Right)
	}
	return sum(t.Root)
}
