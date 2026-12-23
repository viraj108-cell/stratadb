// Package btree implements a B+tree of byte-string keys over pager pages.
//
// Layout of a node page:
//
//	[0]     type: 1 = leaf, 2 = internal
//	[1:3]   number of cells
//	[3:7]   leaf: page of next leaf (0 = none); internal: rightmost child
//	[7:11]  leaf: page of previous leaf (0 = none); internal: unused
//	cells...
//
// Leaf cell:     klen u16 | vlen u16 | key | value
// Internal cell: klen u16 | child u32 | key
//
// Internal node with keys k0..kn-1 and children c0..cn-1 plus rightmost r:
// every key in ci is < ki, every key in c(i+1) (or r) is >= ki.
//
// Values too large to sit in a leaf go to a chain of overflow pages; the leaf
// then stores an 8-byte stub (total length, first overflow page) and sets the
// top bit of vlen.
package btree

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/viraj108-cell/stratadb/internal/pager"
)

const (
	typeLeaf     = 1
	typeInternal = 2
	nodeHdr      = 11
	overflowBit  = 0x8000
	ovfHdr       = 6 // next u32 | len u16
)

var ErrKeyTooLarge = errors.New("btree: key too large")

type node struct {
	leaf     bool
	keys     [][]byte
	vals     [][]byte // leaf: raw cell value (inline bytes or overflow stub)
	ovf      []bool   // leaf: value is an overflow stub
	children []uint32 // internal: len(keys) children; rightmost separate
	next     uint32   // leaf: next leaf; internal: rightmost child
	prev     uint32   // leaf: previous leaf
}

// Tree is a B+tree rooted at a fixed page.
type Tree struct {
	p    *pager.Pager
	Root uint32

	// Decoded nodes for read-only paths, valid while the pager generation
	// and the page buffer are unchanged. Write paths always decode afresh
	// because they modify the node they get.
	cache   map[uint32]cachedNode
	scratch []byte
}

type cachedNode struct {
	gen uint64
	buf *byte
	n   *node
}

const nodeCacheMax = 4096

// Create allocates an empty tree. Must run inside a transaction.
func Create(p *pager.Pager) (*Tree, error) {
	pg, buf, err := p.Allocate()
	if err != nil {
		return nil, err
	}
	buf[0] = typeLeaf
	return &Tree{p: p, Root: pg}, nil
}

// Open attaches to an existing tree.
func Open(p *pager.Pager, root uint32) *Tree { return &Tree{p: p, Root: root} }

func (t *Tree) maxKey() int { return t.p.PageSize() / 8 }

// maxInline is the largest value stored directly in a leaf cell.
func (t *Tree) maxInline() int { return t.p.PageSize()/4 - 4 - t.maxKey() }

// read decodes a node the caller may modify.
func (t *Tree) read(pg uint32) (*node, error) {
	b, err := t.p.Get(pg)
	if err != nil {
		return nil, err
	}
	return decode(b, pg)
}

// view returns a decoded node that the caller must not modify.
func (t *Tree) view(pg uint32) (*node, error) {
	b, err := t.p.Get(pg)
	if err != nil {
		return nil, err
	}
	gen := t.p.Gen()
	if c, ok := t.cache[pg]; ok && c.gen == gen && c.buf == &b[0] {
		return c.n, nil
	}
	n, err := decode(b, pg)
	if err != nil {
		return nil, err
	}
	if t.cache == nil || len(t.cache) >= nodeCacheMax {
		t.cache = make(map[uint32]cachedNode, 256)
	}
	t.cache[pg] = cachedNode{gen: gen, buf: &b[0], n: n}
	return n, nil
}

func decode(b []byte, pg uint32) (*node, error) {
	n := &node{}
	switch b[0] {
	case typeLeaf:
		n.leaf = true
	case typeInternal:
	default:
		return nil, fmt.Errorf("btree: page %d has bad type %d", pg, b[0])
	}
	cnt := int(binary.LittleEndian.Uint16(b[1:]))
	n.next = binary.LittleEndian.Uint32(b[3:])
	n.prev = binary.LittleEndian.Uint32(b[7:])
	off := nodeHdr
	n.keys = make([][]byte, cnt)
	if n.leaf {
		n.vals = make([][]byte, cnt)
		n.ovf = make([]bool, cnt)
	} else {
		n.children = make([]uint32, cnt)
	}
	for i := 0; i < cnt; i++ {
		if off+6 > len(b) {
			return nil, fmt.Errorf("btree: page %d cell %d out of bounds", pg, i)
		}
		kl := int(binary.LittleEndian.Uint16(b[off:]))
		if n.leaf {
			vl := int(binary.LittleEndian.Uint16(b[off+2:]))
			if vl&overflowBit != 0 {
				n.ovf[i] = true
				vl = 8
			}
			off += 4
			if off+kl+vl > len(b) {
				return nil, fmt.Errorf("btree: page %d cell %d overruns page", pg, i)
			}
			n.keys[i] = b[off : off+kl : off+kl]
			n.vals[i] = b[off+kl : off+kl+vl : off+kl+vl]
			off += kl + vl
		} else {
			n.children[i] = binary.LittleEndian.Uint32(b[off+2:])
			off += 6
			if off+kl > len(b) {
				return nil, fmt.Errorf("btree: page %d cell %d overruns page", pg, i)
			}
			n.keys[i] = b[off : off+kl : off+kl]
			off += kl
		}
	}
	return n, nil
}

func (n *node) size() int {
	s := nodeHdr
	for i, k := range n.keys {
		if n.leaf {
			s += 4 + len(k) + len(n.vals[i])
		} else {
			s += 6 + len(k)
		}
	}
	return s
}

func (n *node) encode(b []byte) {
	for i := range b {
		b[i] = 0
	}
	if n.leaf {
		b[0] = typeLeaf
	} else {
		b[0] = typeInternal
	}
	binary.LittleEndian.PutUint16(b[1:], uint16(len(n.keys)))
	binary.LittleEndian.PutUint32(b[3:], n.next)
	binary.LittleEndian.PutUint32(b[7:], n.prev)
	off := nodeHdr
	for i, k := range n.keys {
		binary.LittleEndian.PutUint16(b[off:], uint16(len(k)))
		if n.leaf {
			vl := uint16(len(n.vals[i]))
			if n.ovf[i] {
				vl = overflowBit
			}
			binary.LittleEndian.PutUint16(b[off+2:], vl)
			off += 4
			off += copy(b[off:], k)
			off += copy(b[off:], n.vals[i])
		} else {
			binary.LittleEndian.PutUint32(b[off+2:], n.children[i])
			off += 6
			off += copy(b[off:], k)
		}
	}
}

func (t *Tree) write(pg uint32, n *node) error {
	// Encode into scratch space first: n's slices may alias the very page
	// we are about to overwrite.
	if len(t.scratch) != t.p.PageSize() {
		t.scratch = make([]byte, t.p.PageSize())
	}
	n.encode(t.scratch)
	b, err := t.p.Write(pg)
	if err != nil {
		return err
	}
	copy(b, t.scratch)
	return nil
}

// search returns the index of the first key >= key and whether it is equal.
func search(keys [][]byte, key []byte) (int, bool) {
	lo, hi := 0, len(keys)
	for lo < hi {
		m := (lo + hi) / 2
		if bytes.Compare(keys[m], key) < 0 {
			lo = m + 1
		} else {
			hi = m
		}
	}
	return lo, lo < len(keys) && bytes.Equal(keys[lo], key)
}

// childFor picks the child of an internal node that may contain key.
func (n *node) childFor(key []byte) (int, uint32) {
	i, eq := search(n.keys, key)
	if eq {
		i++
	}
	if i == len(n.keys) {
		return i, n.next
	}
	return i, n.children[i]
}

// ------------------------------------------------------------ overflow values

func (t *Tree) storeValue(v []byte) ([]byte, bool, error) {
	if len(v) <= t.maxInline() {
		return v, false, nil
	}
	cap := t.p.PageSize() - ovfHdr
	var first, prev uint32
	var prevBuf []byte
	for off := 0; off < len(v); off += cap {
		end := off + cap
		if end > len(v) {
			end = len(v)
		}
		pg, buf, err := t.p.Allocate()
		if err != nil {
			return nil, false, err
		}
		binary.LittleEndian.PutUint16(buf[4:], uint16(end-off))
		copy(buf[ovfHdr:], v[off:end])
		if prev == 0 {
			first = pg
		} else {
			binary.LittleEndian.PutUint32(prevBuf[0:], pg)
		}
		prev, prevBuf = pg, buf
	}
	stub := make([]byte, 8)
	binary.LittleEndian.PutUint32(stub[0:], uint32(len(v)))
	binary.LittleEndian.PutUint32(stub[4:], first)
	return stub, true, nil
}

func (t *Tree) loadValue(raw []byte, ovf bool) ([]byte, error) {
	if !ovf {
		return raw, nil
	}
	total := int(binary.LittleEndian.Uint32(raw[0:]))
	pg := binary.LittleEndian.Uint32(raw[4:])
	out := make([]byte, 0, total)
	for pg != 0 && len(out) < total {
		if pg >= t.p.PageCount() {
			return nil, fmt.Errorf("btree: overflow page %d out of range", pg)
		}
		b, err := t.p.Get(pg)
		if err != nil {
			return nil, err
		}
		l := int(binary.LittleEndian.Uint16(b[4:]))
		out = append(out, b[ovfHdr:ovfHdr+l]...)
		pg = binary.LittleEndian.Uint32(b[0:])
	}
	if len(out) != total {
		return nil, fmt.Errorf("btree: overflow chain short (%d of %d bytes)", len(out), total)
	}
	return out, nil
}

func (t *Tree) overflowPages(raw []byte) ([]uint32, error) {
	var out []uint32
	total := int(binary.LittleEndian.Uint32(raw[0:]))
	maxPages := total/(t.p.PageSize()-ovfHdr) + 1
	pg := binary.LittleEndian.Uint32(raw[4:])
	for pg != 0 {
		if len(out) >= maxPages || pg >= t.p.PageCount() {
			return nil, fmt.Errorf("btree: overflow chain for %d bytes is corrupt at page %d", total, pg)
		}
		out = append(out, pg)
		b, err := t.p.Get(pg)
		if err != nil {
			return nil, err
		}
		pg = binary.LittleEndian.Uint32(b[0:])
	}
	return out, nil
}

func (t *Tree) freeValue(raw []byte, ovf bool) error {
	if !ovf {
		return nil
	}
	pgs, err := t.overflowPages(raw)
	if err != nil {
		return err
	}
	for _, pg := range pgs {
		if err := t.p.Free(pg); err != nil {
			return err
		}
	}
	return nil
}

// ------------------------------------------------------------------ lookups

// Get returns the value stored under key.
func (t *Tree) Get(key []byte) ([]byte, bool, error) {
	pg := t.Root
	for {
		n, err := t.view(pg)
		if err != nil {
			return nil, false, err
		}
		if !n.leaf {
			_, pg = n.childFor(key)
			continue
		}
		i, eq := search(n.keys, key)
		if !eq {
			return nil, false, nil
		}
		v, err := t.loadValue(n.vals[i], n.ovf[i])
		if err != nil {
			return nil, false, err
		}
		return append([]byte(nil), v...), true, nil
	}
}

// ------------------------------------------------------------------ inserts

type split struct {
	sep   []byte
	right uint32
}

// Put inserts or replaces key.
func (t *Tree) Put(key, val []byte) error {
	if len(key) > t.maxKey() {
		return ErrKeyTooLarge
	}
	sp, err := t.insert(t.Root, key, val)
	if err != nil || sp == nil {
		return err
	}
	// The root split. Keep the root page number stable by moving its
	// current contents to a fresh left page.
	rootBuf, err := t.p.Get(t.Root)
	if err != nil {
		return err
	}
	left, lbuf, err := t.p.Allocate()
	if err != nil {
		return err
	}
	rootBuf, _ = t.p.Get(t.Root) // Allocate may have changed the dirty set
	copy(lbuf, rootBuf)
	if lbuf[0] == typeLeaf {
		// the right half still points back at the root page
		if err := t.setPrev(sp.right, left); err != nil {
			return err
		}
	}
	newRoot := &node{keys: [][]byte{sp.sep}, children: []uint32{left}, next: sp.right}
	return t.write(t.Root, newRoot)
}

func (t *Tree) insert(pg uint32, key, val []byte) (*split, error) {
	n, err := t.read(pg)
	if err != nil {
		return nil, err
	}
	if n.leaf {
		i, eq := search(n.keys, key)
		stored, ovf, err := t.storeValue(val)
		if err != nil {
			return nil, err
		}
		if eq {
			if err := t.freeValue(n.vals[i], n.ovf[i]); err != nil {
				return nil, err
			}
			n.vals[i], n.ovf[i] = stored, ovf
		} else {
			n.keys = insertAt(n.keys, i, key)
			n.vals = insertAt(n.vals, i, stored)
			n.ovf = insertBool(n.ovf, i, ovf)
		}
		return t.finish(pg, n)
	}
	i, child := n.childFor(key)
	sp, err := t.insert(child, key, val)
	if err != nil || sp == nil {
		return nil, err
	}
	// Child split: left half stays at child, right half is sp.right.
	n, err = t.read(pg) // re-read; pages may have moved in the dirty set
	if err != nil {
		return nil, err
	}
	n.keys = insertAt(n.keys, i, sp.sep)
	if i == len(n.children) {
		// child was the rightmost pointer
		n.children = append(n.children, n.next)
		n.next = sp.right
	} else {
		n.children = insertU32(n.children, i, n.children[i])
		n.children[i+1] = sp.right
		// keys[i] = sep separates children[i] (old left) and children[i+1] (right)
	}
	return t.finish(pg, n)
}

// finish writes n to pg, splitting it if it no longer fits.
func (t *Tree) finish(pg uint32, n *node) (*split, error) {
	if n.size() <= t.p.PageSize() {
		return nil, t.write(pg, n)
	}
	// Split roughly in half by bytes.
	total, acc, mid := n.size(), nodeHdr, 0
	for i, k := range n.keys {
		if n.leaf {
			acc += 4 + len(k) + len(n.vals[i])
		} else {
			acc += 6 + len(k)
		}
		if acc > total/2 {
			mid = i
			break
		}
	}
	if mid == 0 {
		mid = 1
	}
	rpg, _, err := t.p.Allocate()
	if err != nil {
		return nil, err
	}
	var left, right *node
	var sep []byte
	if n.leaf {
		left = &node{leaf: true, keys: n.keys[:mid], vals: n.vals[:mid], ovf: n.ovf[:mid], next: rpg, prev: n.prev}
		right = &node{leaf: true, keys: n.keys[mid:], vals: n.vals[mid:], ovf: n.ovf[mid:], next: n.next, prev: pg}
		sep = append([]byte(nil), n.keys[mid]...)
		if n.next != 0 {
			if err := t.setPrev(n.next, rpg); err != nil {
				return nil, err
			}
		}
	} else {
		// keys[mid] moves up; children[mid] becomes left's rightmost.
		left = &node{keys: n.keys[:mid], children: n.children[:mid], next: n.children[mid]}
		right = &node{keys: n.keys[mid+1:], children: n.children[mid+1:], next: n.next}
		sep = append([]byte(nil), n.keys[mid]...)
	}
	// Deep-copy before writing: slices alias each other and old page bytes.
	left, right = clone(left), clone(right)
	if err := t.write(rpg, right); err != nil {
		return nil, err
	}
	if err := t.write(pg, left); err != nil {
		return nil, err
	}
	return &split{sep: sep, right: rpg}, nil
}

func clone(n *node) *node {
	c := &node{leaf: n.leaf, next: n.next, prev: n.prev}
	for i, k := range n.keys {
		c.keys = append(c.keys, append([]byte(nil), k...))
		if n.leaf {
			c.vals = append(c.vals, append([]byte(nil), n.vals[i]...))
			c.ovf = append(c.ovf, n.ovf[i])
		}
	}
	if !n.leaf {
		c.children = append([]uint32(nil), n.children...)
	}
	return c
}

func insertAt(s [][]byte, i int, v []byte) [][]byte {
	s = append(s, nil)
	copy(s[i+1:], s[i:])
	s[i] = v
	return s
}

func insertBool(s []bool, i int, v bool) []bool {
	s = append(s, false)
	copy(s[i+1:], s[i:])
	s[i] = v
	return s
}

func insertU32(s []uint32, i int, v uint32) []uint32 {
	s = append(s, 0)
	copy(s[i+1:], s[i:])
	s[i] = v
	return s
}

// ------------------------------------------------------------------ deletes

// Delete removes key. A leaf that becomes empty is unlinked from the leaf
// chain and freed, internal nodes that lose all children are freed too, and
// a root left with a single child absorbs it. Non-empty nodes are not merged
// with their siblings, so pages can stay underfull.
func (t *Tree) Delete(key []byte) (bool, error) {
	found, _, err := t.del(t.Root, key)
	if err != nil || !found {
		return found, err
	}
	return true, t.collapseRoot()
}

// del returns whether key was found and whether page pg is now empty.
func (t *Tree) del(pg uint32, key []byte) (found, empty bool, err error) {
	n, err := t.read(pg)
	if err != nil {
		return false, false, err
	}
	if n.leaf {
		i, eq := search(n.keys, key)
		if !eq {
			return false, false, nil
		}
		if err := t.freeValue(n.vals[i], n.ovf[i]); err != nil {
			return false, false, err
		}
		n.keys = append(n.keys[:i], n.keys[i+1:]...)
		n.vals = append(n.vals[:i], n.vals[i+1:]...)
		n.ovf = append(n.ovf[:i], n.ovf[i+1:]...)
		if err := t.write(pg, n); err != nil {
			return false, false, err
		}
		return true, len(n.keys) == 0 && pg != t.Root, nil
	}
	i, child := n.childFor(key)
	found, childEmpty, err := t.del(child, key)
	if err != nil || !childEmpty {
		return found, false, err
	}
	if err := t.freeNode(child); err != nil {
		return false, false, err
	}
	n, err = t.read(pg)
	if err != nil {
		return false, false, err
	}
	if i < len(n.children) {
		// keys in child i+1 are >= keys[i] >= keys[i-1]: drop child i and keys[i]
		n.children = append(n.children[:i], n.children[i+1:]...)
		n.keys = append(n.keys[:i], n.keys[i+1:]...)
	} else if len(n.children) > 0 {
		last := len(n.children) - 1
		n.next = n.children[last]
		n.children = n.children[:last]
		n.keys = n.keys[:last]
	} else {
		// the only child is gone: this node is empty
		return found, pg != t.Root, t.write(pg, &node{})
	}
	return found, false, t.write(pg, n)
}

// freeNode unlinks an empty node (and, for a leaf, fixes its neighbours'
// chain pointers) and returns its page to the freelist.
func (t *Tree) freeNode(pg uint32) error {
	n, err := t.read(pg)
	if err != nil {
		return err
	}
	if n.leaf {
		if n.prev != 0 {
			p, err := t.read(n.prev)
			if err != nil {
				return err
			}
			p.next = n.next
			if err := t.write(n.prev, p); err != nil {
				return err
			}
		}
		if n.next != 0 {
			if err := t.setPrev(n.next, n.prev); err != nil {
				return err
			}
		}
	}
	return t.p.Free(pg)
}

func (t *Tree) setPrev(pg, prev uint32) error {
	n, err := t.read(pg)
	if err != nil {
		return err
	}
	n.prev = prev
	return t.write(pg, n)
}

// collapseRoot pulls the only child of a key-less internal root up into the
// root page, so the tree gets shorter as it empties.
func (t *Tree) collapseRoot() error {
	for {
		n, err := t.read(t.Root)
		if err != nil {
			return err
		}
		if n.leaf || len(n.keys) > 0 {
			return nil
		}
		child := n.next
		c, err := t.read(child)
		if err != nil {
			return err
		}
		// A lone child leaf has no neighbours; an internal child is not on
		// the leaf chain. Either way nothing else points at its page.
		if c.leaf {
			c.prev, c.next = 0, 0
		}
		if err := t.write(t.Root, c); err != nil {
			return err
		}
		if err := t.p.Free(child); err != nil {
			return err
		}
	}
}

// Drop frees every page of the tree, including the root.
func (t *Tree) Drop() error {
	pages, err := t.pages()
	if err != nil {
		return err
	}
	for _, pg := range pages {
		if err := t.p.Free(pg); err != nil {
			return err
		}
	}
	return nil
}

// Clear removes all entries but keeps the root page.
func (t *Tree) Clear() error {
	pages, err := t.pages()
	if err != nil {
		return err
	}
	for _, pg := range pages {
		if pg != t.Root {
			if err := t.p.Free(pg); err != nil {
				return err
			}
		}
	}
	return t.write(t.Root, &node{leaf: true})
}

func (t *Tree) pages() ([]uint32, error) {
	var out []uint32
	var walk func(pg uint32) error
	walk = func(pg uint32) error {
		out = append(out, pg)
		n, err := t.view(pg)
		if err != nil {
			return err
		}
		if n.leaf {
			for i, v := range n.vals {
				if n.ovf[i] {
					ps, err := t.overflowPages(v)
					if err != nil {
						return err
					}
					out = append(out, ps...)
				}
			}
			return nil
		}
		for _, c := range n.children {
			if err := walk(c); err != nil {
				return err
			}
		}
		return walk(n.next)
	}
	return out, walk(t.Root)
}
