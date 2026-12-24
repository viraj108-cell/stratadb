package btree

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand"
	"sort"
	"testing"

	"github.com/viraj108-cell/stratadb/internal/pager"
)

func newTree(t *testing.T) (*pager.Pager, *Tree, *pager.MemFile, *pager.MemFile) {
	db, wal := pager.NewMemFile(), pager.NewMemFile()
	p, err := pager.Open(db, wal, pager.Options{PageSize: 1024, CheckpointPages: 50})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Begin(); err != nil {
		t.Fatal(err)
	}
	tr, err := Create(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.SetMeta(0, tr.Root); err != nil {
		t.Fatal(err)
	}
	if err := p.Commit(); err != nil {
		t.Fatal(err)
	}
	return p, tr, db, wal
}

func key(i int) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, uint64(i))
	return b
}

func TestRandomOpsAgainstMap(t *testing.T) {
	p, tr, _, _ := newTree(t)
	rng := rand.New(rand.NewSource(1))
	model := map[string][]byte{}
	for round := 0; round < 200; round++ {
		if err := p.Begin(); err != nil {
			t.Fatal(err)
		}
		for j := 0; j < 50; j++ {
			k := key(rng.Intn(3000))
			switch rng.Intn(4) {
			case 0:
				if _, err := tr.Delete(k); err != nil {
					t.Fatal(err)
				}
				delete(model, string(k))
			default:
				v := bytes.Repeat([]byte{byte(rng.Intn(256))}, rng.Intn(700)) // some overflow
				if err := tr.Put(k, v); err != nil {
					t.Fatal(err)
				}
				model[string(k)] = v
			}
		}
		if err := p.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	if _, n, err := tr.Check(); err != nil {
		t.Fatal(err)
	} else if n != len(model) {
		t.Fatalf("tree has %d entries, model %d", n, len(model))
	}
	keys := make([]string, 0, len(model))
	for k := range model {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	c := tr.Cursor()
	i := 0
	for ok := c.First(); ok; ok = c.Next() {
		if string(c.Key()) != keys[i] || !bytes.Equal(c.Value(), model[keys[i]]) {
			t.Fatalf("mismatch at %d", i)
		}
		i++
	}
	if i != len(keys) {
		t.Fatalf("cursor saw %d, want %d", i, len(keys))
	}
	for k, v := range model {
		got, ok, err := tr.Get([]byte(k))
		if err != nil || !ok || !bytes.Equal(got, v) {
			t.Fatalf("get %x: ok=%v err=%v", k, ok, err)
		}
	}
}

func TestSeek(t *testing.T) {
	p, tr, _, _ := newTree(t)
	p.Begin()
	for i := 0; i < 5000; i += 2 {
		if err := tr.Put(key(i), []byte(fmt.Sprint(i))); err != nil {
			t.Fatal(err)
		}
	}
	p.Commit()
	c := tr.Cursor()
	for _, q := range []int{0, 1, 2, 777, 4998, 4999} {
		ok := c.Seek(key(q))
		want := q + q%2
		if want >= 5000 {
			if ok {
				t.Fatalf("seek %d should be past end", q)
			}
			continue
		}
		if !ok || !bytes.Equal(c.Key(), key(want)) {
			t.Fatalf("seek %d landed wrong", q)
		}
	}
}

func TestRollbackAndRecovery(t *testing.T) {
	p, tr, db, wal := newTree(t)
	p.Begin()
	for i := 0; i < 1000; i++ {
		tr.Put(key(i), []byte("committed"))
	}
	if err := p.Commit(); err != nil {
		t.Fatal(err)
	}
	p.Begin()
	for i := 0; i < 1000; i++ {
		tr.Put(key(i), []byte("rolled back"))
	}
	p.Rollback()
	v, _, _ := tr.Get(key(5))
	if string(v) != "committed" {
		t.Fatalf("rollback leaked: %q", v)
	}
	// Uncommitted work in flight when the power goes out.
	p.Begin()
	for i := 1000; i < 2000; i++ {
		tr.Put(key(i), []byte("lost"))
	}
	p.Abandon()
	db.Crash(0)
	wal.Crash(0)
	p2, err := pager.Open(db, wal, pager.Options{PageSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	tr2 := Open(p2, p2.Meta(0))
	if _, n, err := tr2.Check(); err != nil || n != 1000 {
		t.Fatalf("after recovery: n=%d err=%v", n, err)
	}
}

func TestTornWalTail(t *testing.T) {
	for keep := 1; keep < 3000; keep += 97 {
		p, tr, db, wal := newTree(t)
		p.Begin()
		for i := 0; i < 300; i++ {
			tr.Put(key(i), []byte("a"))
		}
		if err := p.Commit(); err != nil {
			t.Fatal(err)
		}
		// Write a second commit but only part of it reaches disk.
		p.Begin()
		for i := 300; i < 600; i++ {
			tr.Put(key(i), []byte("b"))
		}
		// commit writes the frames but the fsync never lands
		wal.DropSyncs, db.DropSyncs = true, true
		p.Commit()
		wal.DropSyncs, db.DropSyncs = false, false
		p.Abandon()
		wal.Crash(keep)
		db.Crash(0)
		p2, err := pager.Open(db, wal, pager.Options{PageSize: 1024})
		if err != nil {
			t.Fatal(err)
		}
		tr2 := Open(p2, p2.Meta(0))
		_, n, err := tr2.Check()
		if err != nil {
			t.Fatalf("keep=%d: %v", keep, err)
		}
		if n != 300 && n != 600 {
			t.Fatalf("keep=%d: %d entries, want 300 or 600", keep, n)
		}
	}
}

func TestDeleteReclaimsPages(t *testing.T) {
	p, tr, _, _ := newTree(t)
	// Sliding window: insert at the right, delete from the left. Without
	// page reclamation the tree grows forever.
	next, oldest := 0, 0
	var peak int
	for round := 0; round < 300; round++ {
		p.Begin()
		for j := 0; j < 40; j++ {
			if err := tr.Put(key(next), bytes.Repeat([]byte("v"), 100)); err != nil {
				t.Fatal(err)
			}
			next++
		}
		for oldest < next-200 {
			if _, err := tr.Delete(key(oldest)); err != nil {
				t.Fatal(err)
			}
			oldest++
		}
		if err := p.Commit(); err != nil {
			t.Fatal(err)
		}
		pages, n, err := tr.Check()
		if err != nil {
			t.Fatal(err)
		}
		if n != next-oldest {
			t.Fatalf("entries %d, want %d", n, next-oldest)
		}
		if len(pages) > peak {
			peak = len(pages)
		}
	}
	if peak > 60 {
		t.Fatalf("tree grew to %d pages for 200 live entries", peak)
	}
	if pc := p.PageCount(); pc > 120 {
		t.Fatalf("file grew to %d pages; freed pages are not being reused", pc)
	}
	// Delete everything: the tree must shrink back to a single root page.
	p.Begin()
	for k := oldest; k < next; k++ {
		tr.Delete(key(k))
	}
	p.Commit()
	if pages, n, err := tr.Check(); err != nil || n != 0 || len(pages) != 1 {
		t.Fatalf("after deleting all: pages=%d entries=%d err=%v", len(pages), n, err)
	}
}

func TestBulkLoad(t *testing.T) {
	for _, n := range []int{0, 1, 5, 80, 1000, 20000} {
		p, tr, _, _ := newTree(t)
		var keys, vals [][]byte
		for i := 0; i < n; i++ {
			keys = append(keys, key(i*2))
			vals = append(vals, bytes.Repeat([]byte{byte(i)}, i%300)) // some values overflow
		}
		p.Begin()
		if err := tr.BulkLoad(keys, vals); err != nil {
			t.Fatal(err)
		}
		p.Commit()
		if _, got, err := tr.Check(); err != nil || got != n {
			t.Fatalf("n=%d: entries=%d err=%v", n, got, err)
		}
		c := tr.Cursor()
		i := 0
		for ok := c.First(); ok; ok = c.Next() {
			if !bytes.Equal(c.Key(), keys[i]) || !bytes.Equal(c.Value(), vals[i]) {
				t.Fatalf("n=%d: mismatch at %d", n, i)
			}
			i++
		}
		// The tree must stay healthy under ordinary writes afterwards.
		p.Begin()
		for i := 0; i < n; i += 3 {
			tr.Put(key(i*2+1), []byte("x"))
			tr.Delete(key(i * 2))
		}
		p.Commit()
		if _, _, err := tr.Check(); err != nil {
			t.Fatalf("n=%d after writes: %v", n, err)
		}
	}
}
