package main

import (
	"testing"

	"github.com/viraj108-cell/stratadb/internal/engine"
	"github.com/viraj108-cell/stratadb/internal/pager"
)

func TestNoCrash(t *testing.T) {
	dbF, walF := pager.NewMemFile(), pager.NewMemFile()
	p, _ := pager.Open(dbF, walF, pager.Options{CheckpointPages: 64})
	db, _ := engine.OpenPager(p)
	if _, err := db.Exec(schema); err != nil {
		t.Fatal(err)
	}
	m := model{}
	g := newGen(42, m)
	for i := 0; i < 400; i++ {
		tx := g.next(m)
		for _, s := range tx.stmts {
			if _, err := db.Exec(s); err != nil {
				t.Fatalf("txn %d %q: %v", i, s[:min(len(s), 60)], err)
			}
		}
		tx.apply(m)
		if err := db.CheckIntegrity(); err != nil {
			t.Fatalf("after txn %d: %v", i, err)
		}
	}
	got, _ := readModel(db)
	if !equal(got, m) {
		t.Fatalf("model mismatch")
	}
}
