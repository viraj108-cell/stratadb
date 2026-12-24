package btree

import (
	"bytes"
	"errors"
)

// BulkLoad fills an empty tree from keys that are already sorted and
// unique, building it bottom-up: leaves are packed left to right, then each
// level of internal nodes is built over the one below, and the top node is
// written into the fixed root page. That writes every page once, where
// inserting the keys one by one would decode and re-encode a leaf per key.
func (t *Tree) BulkLoad(keys, vals [][]byte) error {
	root, err := t.read(t.Root)
	if err != nil {
		return err
	}
	if !root.leaf || len(root.keys) != 0 {
		return errors.New("btree: BulkLoad needs an empty tree")
	}
	if len(keys) == 0 {
		return nil
	}
	for i := range keys {
		if len(keys[i]) > t.maxKey() {
			return ErrKeyTooLarge
		}
		if i > 0 && bytes.Compare(keys[i-1], keys[i]) >= 0 {
			return errors.New("btree: BulkLoad keys must be sorted and unique")
		}
	}
	// Leave some room in each page so the first inserts after a bulk load
	// do not split every leaf.
	limit := t.p.PageSize() * 9 / 10

	// Leaf level.
	var leaves []*node
	cur := &node{leaf: true}
	size := nodeHdr
	for i, k := range keys {
		var v []byte
		if vals != nil {
			v = vals[i]
		}
		stored, ovf, err := t.storeValue(v)
		if err != nil {
			return err
		}
		cell := 4 + len(k) + len(stored)
		if size+cell > limit && len(cur.keys) > 0 {
			leaves = append(leaves, cur)
			cur, size = &node{leaf: true}, nodeHdr
		}
		cur.keys = append(cur.keys, k)
		cur.vals = append(cur.vals, stored)
		cur.ovf = append(cur.ovf, ovf)
		size += cell
	}
	leaves = append(leaves, cur)
	if len(leaves) == 1 {
		return t.write(t.Root, leaves[0])
	}
	type child struct {
		pg  uint32
		min []byte
	}
	level := make([]child, len(leaves))
	for i := range leaves {
		pg, _, err := t.p.Allocate()
		if err != nil {
			return err
		}
		level[i] = child{pg, leaves[i].keys[0]}
	}
	for i, n := range leaves {
		if i > 0 {
			n.prev = level[i-1].pg
		}
		if i+1 < len(leaves) {
			n.next = level[i+1].pg
		}
		if err := t.write(level[i].pg, n); err != nil {
			return err
		}
	}
	// Internal levels until one node is left; that one goes into the root.
	for {
		var nodes []*node
		var mins [][]byte
		cur := &node{}
		size := nodeHdr
		start := 0
		for i, c := range level {
			if i == start {
				cur.next = c.pg // first child of a fresh node, for now
				continue
			}
			cell := 6 + len(c.min)
			if size+cell > limit && len(cur.keys) > 0 {
				nodes = append(nodes, cur)
				mins = append(mins, level[start].min)
				cur, size, start = &node{next: c.pg}, nodeHdr, i
				continue
			}
			// the previous rightmost child becomes an ordinary child
			cur.children = append(cur.children, cur.next)
			cur.keys = append(cur.keys, c.min)
			cur.next = c.pg
			size += cell
		}
		nodes = append(nodes, cur)
		mins = append(mins, level[start].min)
		if len(nodes) == 1 {
			return t.write(t.Root, nodes[0])
		}
		next := make([]child, len(nodes))
		for i, n := range nodes {
			pg, _, err := t.p.Allocate()
			if err != nil {
				return err
			}
			if err := t.write(pg, n); err != nil {
				return err
			}
			next[i] = child{pg, mins[i]}
		}
		level = next
	}
}
