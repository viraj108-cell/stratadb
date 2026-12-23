package btree

import (
	"bytes"
	"fmt"
)

// Cursor walks leaf entries in key order. It snapshots one leaf at a time,
// so callers must not modify the tree while a cursor is open.
type Cursor struct {
	t    *Tree
	leaf *node
	i    int
	err  error
}

func (t *Tree) Cursor() *Cursor { return &Cursor{t: t} }

// First positions at the smallest key.
func (c *Cursor) First() bool { return c.Seek(nil) }

// Seek positions at the first key >= key.
func (c *Cursor) Seek(key []byte) bool {
	pg := c.t.Root
	for {
		n, err := c.t.view(pg)
		if err != nil {
			c.err, c.leaf = err, nil
			return false
		}
		if !n.leaf {
			if key == nil {
				if len(n.children) > 0 {
					pg = n.children[0]
				} else {
					pg = n.next
				}
			} else {
				_, pg = n.childFor(key)
			}
			continue
		}
		c.leaf = n
		c.i, _ = search(n.keys, key)
		return c.settle()
	}
}

// settle moves forward past empty leaves / end of leaf.
func (c *Cursor) settle() bool {
	for c.leaf != nil && c.i >= len(c.leaf.keys) {
		if c.leaf.next == 0 {
			c.leaf = nil
			return false
		}
		n, err := c.t.view(c.leaf.next)
		if err != nil {
			c.err, c.leaf = err, nil
			return false
		}
		c.leaf, c.i = n, 0
	}
	return c.leaf != nil
}

func (c *Cursor) Valid() bool { return c.leaf != nil }
func (c *Cursor) Err() error  { return c.err }

func (c *Cursor) Next() bool {
	if c.leaf == nil {
		return false
	}
	c.i++
	return c.settle()
}

func (c *Cursor) Key() []byte { return c.leaf.keys[c.i] }

func (c *Cursor) Value() []byte {
	v, err := c.t.loadValue(c.leaf.vals[c.i], c.leaf.ovf[c.i])
	if err != nil {
		c.err = err
		return nil
	}
	return v
}

// Last returns the largest key in the tree (nil if empty).
func (t *Tree) Last() ([]byte, error) {
	pg := t.Root
	for {
		n, err := t.view(pg)
		if err != nil {
			return nil, err
		}
		if !n.leaf {
			pg = n.next
			continue
		}
		if len(n.keys) > 0 {
			return append([]byte(nil), n.keys[len(n.keys)-1]...), nil
		}
		// Rightmost leaf is empty after deletes: fall back to a scan.
		var last []byte
		c := t.Cursor()
		for ok := c.First(); ok; ok = c.Next() {
			last = c.Key()
		}
		return append([]byte(nil), last...), c.Err()
	}
}

// Check verifies structural invariants and returns every page the tree
// owns. It checks key order, separator bounds, uniform leaf depth, the leaf
// chain, overflow chains, and that no page is referenced twice.
func (t *Tree) Check() ([]uint32, int, error) {
	seen := map[uint32]bool{}
	var pages []uint32
	leafDepth := -1
	var leaves []uint32
	entries := 0
	claim := func(pg uint32) error {
		if pg == 0 {
			return fmt.Errorf("reference to page 0")
		}
		if seen[pg] {
			return fmt.Errorf("page %d referenced twice", pg)
		}
		seen[pg] = true
		pages = append(pages, pg)
		return nil
	}
	var walk func(pg uint32, lo, hi []byte, depth int) error
	walk = func(pg uint32, lo, hi []byte, depth int) error {
		if err := claim(pg); err != nil {
			return err
		}
		n, err := t.view(pg)
		if err != nil {
			return err
		}
		for i, k := range n.keys {
			if i > 0 && bytes.Compare(n.keys[i-1], k) >= 0 {
				return fmt.Errorf("page %d: keys out of order at %d", pg, i)
			}
			if lo != nil && bytes.Compare(k, lo) < 0 {
				return fmt.Errorf("page %d: key below lower bound", pg)
			}
			if hi != nil && bytes.Compare(k, hi) >= 0 {
				return fmt.Errorf("page %d: key above upper bound", pg)
			}
		}
		if n.leaf {
			if leafDepth == -1 {
				leafDepth = depth
			} else if leafDepth != depth {
				return fmt.Errorf("leaf %d at depth %d, expected %d", pg, depth, leafDepth)
			}
			leaves = append(leaves, pg)
			entries += len(n.keys)
			for i, v := range n.vals {
				if n.ovf[i] {
					ps, err := t.overflowPages(v)
					if err != nil {
						return err
					}
					for _, op := range ps {
						if err := claim(op); err != nil {
							return err
						}
					}
					if _, err := t.loadValue(v, true); err != nil {
						return err
					}
				}
			}
			return nil
		}
		prev := lo
		for i, c := range n.children {
			if err := walk(c, prev, n.keys[i], depth+1); err != nil {
				return err
			}
			prev = n.keys[i]
		}
		return walk(n.next, prev, hi, depth+1)
	}
	if err := walk(t.Root, nil, nil, 0); err != nil {
		return nil, 0, err
	}
	// The leaf chain must visit exactly the leaves, left to right, in both
	// directions.
	for i, pg := range leaves {
		n, err := t.view(pg)
		if err != nil {
			return nil, 0, err
		}
		want, wantPrev := uint32(0), uint32(0)
		if i+1 < len(leaves) {
			want = leaves[i+1]
		}
		if i > 0 {
			wantPrev = leaves[i-1]
		}
		if n.next != want {
			return nil, 0, fmt.Errorf("leaf %d next=%d, want %d", pg, n.next, want)
		}
		if n.prev != wantPrev {
			return nil, 0, fmt.Errorf("leaf %d prev=%d, want %d", pg, n.prev, wantPrev)
		}
		if len(n.keys) == 0 && pg != t.Root {
			return nil, 0, fmt.Errorf("empty leaf %d left in the tree", pg)
		}
	}
	return pages, entries, nil
}
