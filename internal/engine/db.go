// Package engine ties storage and SQL together: catalog, planner, executor.
package engine

import (
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"sort"
	"strings"

	"github.com/viraj108-cell/stratadb/internal/btree"
	"github.com/viraj108-cell/stratadb/internal/pager"
	"github.com/viraj108-cell/stratadb/internal/record"
	"github.com/viraj108-cell/stratadb/internal/sql"
)

type Value = record.Value

// Error is a SQL-level error (bad statement, constraint violation...).
type Error struct {
	Msg      string
	Rollback bool // RAISE(ROLLBACK): undo the whole transaction
}

func (e *Error) Error() string { return e.Msg }

func fail(f string, a ...any) { panic(&Error{Msg: fmt.Sprintf(f, a...)}) }

// Column of a table.
type Column struct {
	Name    string
	Type    string
	Aff     record.Affinity
	NotNull bool
	Default sql.Expr
}

// Table is the in-memory description of a stored table.
type Table struct {
	Name     string
	Cols     []Column
	Root     uint32
	RowidCol int // index of INTEGER PRIMARY KEY column, -1 if none
	Indexes  []*Index
	SQL      string

	tree     *btree.Tree
	estRows  int
	estValid bool
}

// Index is a secondary index. Keys are (col values..., rowid).
type Index struct {
	Name   string
	Table  *Table
	Cols   []int
	Unique bool
	Root   uint32
	Auto   bool // created for a PRIMARY KEY / UNIQUE constraint
	SQL    string

	tree *btree.Tree
}

type View struct {
	Name   string
	Select *sql.Select
	SQL    string
}

// Result of executing one statement.
type Result struct {
	Columns      []string
	Rows         [][]Value
	RowsAffected int
}

// DB is an open database.
type DB struct {
	p           *pager.Pager
	schema      *btree.Tree
	tables      map[string]*Table
	indexes     map[string]*Index
	views       map[string]*View
	explicitTxn bool

	triggers     map[string]*Trigger
	triggerOrder []*Trigger // creation order
	trigStack    []*Trigger
	frames       []*trigFrame
}

const metaSchemaRoot = 0

// Open opens a database file.
func Open(path string, opt pager.Options) (*DB, error) {
	p, err := pager.OpenPath(path, opt)
	if err != nil {
		return nil, err
	}
	return OpenPager(p)
}

// OpenPager builds a DB on an already-open pager.
func OpenPager(p *pager.Pager) (*DB, error) {
	db := &DB{p: p}
	if p.Meta(metaSchemaRoot) == 0 {
		if err := p.Begin(); err != nil {
			return nil, err
		}
		t, err := btree.Create(p)
		if err != nil {
			p.Rollback()
			return nil, err
		}
		if err := p.SetMeta(metaSchemaRoot, t.Root); err != nil {
			p.Rollback()
			return nil, err
		}
		if err := p.Commit(); err != nil {
			return nil, err
		}
	}
	db.schema = btree.Open(p, p.Meta(metaSchemaRoot))
	if err := db.loadSchema(); err != nil {
		return nil, err
	}
	return db, nil
}

func (db *DB) Pager() *pager.Pager { return db.p }

func (db *DB) Close() error { return db.p.Close() }

// schema rows: key = lower(name); value = [type, name, tbl, root, sql]
func (db *DB) loadSchema() error {
	db.tables = map[string]*Table{}
	db.indexes = map[string]*Index{}
	db.views = map[string]*View{}
	db.triggers = map[string]*Trigger{}
	db.triggerOrder = nil
	db.trigStack, db.frames = nil, nil
	type ent struct {
		typ, name, tbl, sqlText string
		root                    uint32
	}
	var ents []ent
	c := db.schema.Cursor()
	for ok := c.First(); ok; ok = c.Next() {
		vals, err := record.DecodeRow(c.Value())
		if err != nil {
			return err
		}
		ents = append(ents, ent{vals[0].S, vals[1].S, vals[2].S, vals[4].S, uint32(vals[3].I)})
	}
	if c.Err() != nil {
		return c.Err()
	}
	// tables first, then indexes and views
	sort.SliceStable(ents, func(i, j int) bool { return ents[i].typ == "table" && ents[j].typ != "table" })
	for _, e := range ents {
		st, err := sql.Parse(e.sqlText)
		if err != nil {
			return fmt.Errorf("schema: %v", err)
		}
		switch e.typ {
		case "table":
			t := tableFromDef(st.(*sql.CreateTable))
			t.Root, t.SQL = e.root, e.sqlText
			t.tree = btree.Open(db.p, e.root)
			db.tables[strings.ToLower(t.Name)] = t
		case "index":
			ci := st.(*sql.CreateIndex)
			t := db.tables[strings.ToLower(e.tbl)]
			if t == nil {
				return fmt.Errorf("schema: index %s on missing table %s", e.name, e.tbl)
			}
			ix, err := indexFromDef(ci, t)
			if err != nil {
				return err
			}
			ix.Root, ix.SQL, ix.tree = e.root, e.sqlText, btree.Open(db.p, e.root)
			ix.Auto = strings.HasPrefix(e.name, "sqlite_autoindex_")
			t.Indexes = append(t.Indexes, ix)
			db.indexes[strings.ToLower(ix.Name)] = ix
		case "view":
			cv := st.(*sql.CreateView)
			db.views[strings.ToLower(cv.Name)] = &View{Name: cv.Name, Select: cv.Select, SQL: e.sqlText}
		case "trigger":
			tr := triggerFromDef(st.(*sql.CreateTrigger))
			tr.seq = e.root
			db.triggers[strings.ToLower(tr.Name)] = tr
			db.triggerOrder = append(db.triggerOrder, tr)
		}
	}
	sort.SliceStable(db.triggerOrder, func(i, j int) bool { return db.triggerOrder[i].seq < db.triggerOrder[j].seq })
	return nil
}

func tableFromDef(ct *sql.CreateTable) *Table {
	t := &Table{Name: ct.Name, RowidCol: -1}
	for _, c := range ct.Cols {
		t.Cols = append(t.Cols, Column{Name: c.Name, Type: c.Type, Aff: record.AffinityOf(c.Type),
			NotNull: c.NotNull, Default: c.Default})
	}
	pk := ct.PrimaryKey
	for _, c := range ct.Cols {
		if c.PrimaryKey {
			pk = []string{c.Name}
		}
	}
	if len(pk) == 1 {
		i := t.colIndex(pk[0])
		if i >= 0 && strings.EqualFold(strings.TrimSpace(t.Cols[i].Type), "INTEGER") {
			t.RowidCol = i
		}
	}
	return t
}

func indexFromDef(ci *sql.CreateIndex, t *Table) (*Index, error) {
	ix := &Index{Name: ci.Name, Table: t, Unique: ci.Unique}
	for _, c := range ci.Cols {
		i := t.colIndex(c.Name)
		if i < 0 {
			return nil, fmt.Errorf("no such column: %s", c.Name)
		}
		ix.Cols = append(ix.Cols, i)
	}
	return ix, nil
}

func (t *Table) colIndex(name string) int {
	for i, c := range t.Cols {
		if strings.EqualFold(c.Name, name) {
			return i
		}
	}
	return -1
}

func (db *DB) putSchema(typ, name, tbl string, root uint32, sqlText string) error {
	v := record.EncodeRow([]Value{record.TextV(typ), record.TextV(name), record.TextV(tbl),
		record.IntV(int64(root)), record.TextV(sqlText)})
	return db.schema.Put(record.EncodeKey(nil, record.TextV(strings.ToLower(name))), v)
}

func (db *DB) delSchema(name string) error {
	_, err := db.schema.Delete(record.EncodeKey(nil, record.TextV(strings.ToLower(name))))
	return err
}

// ------------------------------------------------------------ execution

// Exec runs every statement in src and returns the result of the last.
func (db *DB) Exec(src string) (*Result, error) {
	stmts, err := sql.ParseAll(src)
	if err != nil {
		return nil, err
	}
	var res *Result
	for _, st := range stmts {
		res, err = db.ExecStmt(st)
		if err != nil {
			return nil, err
		}
	}
	if res == nil {
		res = &Result{}
	}
	return res, nil
}

// ExecStmt runs one parsed statement with statement-level atomicity.
func (db *DB) ExecStmt(st sql.Stmt) (res *Result, err error) {
	switch st.(type) {
	case *sql.Begin:
		if db.explicitTxn {
			return nil, &Error{Msg: "cannot start a transaction within a transaction"}
		}
		if err := db.p.Begin(); err != nil {
			return nil, err
		}
		db.explicitTxn = true
		return &Result{}, nil
	case *sql.Commit:
		if !db.explicitTxn {
			return nil, &Error{Msg: "cannot commit - no transaction is active"}
		}
		db.explicitTxn = false
		db.p.EndStmt()
		if err := db.p.Commit(); err != nil {
			_ = db.loadSchema()
			return nil, err
		}
		return &Result{}, nil
	case *sql.Rollback:
		if !db.explicitTxn {
			return nil, &Error{Msg: "cannot rollback - no transaction is active"}
		}
		db.explicitTxn = false
		db.p.Rollback()
		db.invalidate()
		return &Result{}, db.loadSchema()
	case *sql.Noop:
		return &Result{}, nil
	}
	auto := !db.explicitTxn
	if auto {
		if err := db.p.Begin(); err != nil {
			return nil, err
		}
	}
	db.p.BeginStmt()
	defer func() {
		r := recover()
		if r != nil {
			e, ok := r.(*Error)
			if !ok {
				if ee, ok2 := r.(error); ok2 && !isRuntimeErr(ee) {
					e = &Error{Msg: ee.Error()}
				} else {
					// A bug, not a SQL error. Roll back and report it rather
					// than taking the whole process down.
					e = &Error{Msg: fmt.Sprintf("internal error: %v", r)}
					if os.Getenv("STRATA_DEBUG") != "" {
						debug.PrintStack()
					}
				}
			}
			err = e
		}
		if err != nil {
			if e, ok := err.(*Error); ok && e.Rollback && !auto {
				db.p.Rollback()
				db.explicitTxn = false
			} else if auto {
				db.p.Rollback()
			} else {
				db.p.RollbackStmt()
			}
			db.invalidate()
			if lerr := db.loadSchema(); lerr != nil {
				err = errors.Join(err, lerr)
			}
			res = nil
			return
		}
		db.p.EndStmt()
		if auto {
			if cerr := db.p.Commit(); cerr != nil {
				err = cerr
				res = nil
				db.invalidate()
				_ = db.loadSchema()
			}
		}
	}()
	return db.run(st), nil
}

func isRuntimeErr(e error) bool {
	type runtimeError interface{ RuntimeError() }
	_, ok := e.(runtimeError)
	return ok
}

func (db *DB) invalidate() {
	for _, t := range db.tables {
		t.estValid = false
	}
}

func (db *DB) run(st sql.Stmt) *Result {
	switch s := st.(type) {
	case *sql.Select:
		return db.execSelect(s)
	case *sql.CreateTable:
		return db.createTable(s)
	case *sql.CreateIndex:
		return db.createIndex(s)
	case *sql.CreateView:
		return db.createView(s)
	case *sql.Drop:
		return db.drop(s)
	case *sql.Insert:
		return db.insert(s)
	case *sql.Update:
		return db.update(s)
	case *sql.Delete:
		return db.delete(s)
	case *sql.Reindex:
		return db.reindex(s)
	case *sql.CreateTrigger:
		return db.createTrigger(s)
	}
	fail("unsupported statement")
	return nil
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}

// CheckIntegrity verifies every tree, index consistency, and that each
// allocated page is owned by exactly one tree or the freelist.
func (db *DB) CheckIntegrity() error {
	owned := map[uint32]string{}
	claim := func(pgs []uint32, who string) error {
		for _, pg := range pgs {
			if o, ok := owned[pg]; ok {
				return fmt.Errorf("page %d owned by both %s and %s", pg, o, who)
			}
			owned[pg] = who
		}
		return nil
	}
	pgs, _, err := db.schema.Check()
	if err != nil {
		return fmt.Errorf("schema tree: %w", err)
	}
	if err := claim(pgs, "schema"); err != nil {
		return err
	}
	for _, t := range db.tables {
		pgs, n, err := t.tree.Check()
		if err != nil {
			return fmt.Errorf("table %s: %w", t.Name, err)
		}
		if err := claim(pgs, t.Name); err != nil {
			return err
		}
		for _, ix := range t.Indexes {
			ipgs, in, err := ix.tree.Check()
			if err != nil {
				return fmt.Errorf("index %s: %w", ix.Name, err)
			}
			if err := claim(ipgs, ix.Name); err != nil {
				return err
			}
			if in != n {
				return fmt.Errorf("index %s has %d entries, table has %d rows", ix.Name, in, n)
			}
		}
		// every row must be findable through every index
		c := t.tree.Cursor()
		for ok := c.First(); ok; ok = c.Next() {
			rowid := record.RowidFromKey(c.Key())
			vals, err := record.DecodeRow(c.Value())
			if err != nil {
				return fmt.Errorf("table %s rowid %d: %w", t.Name, rowid, err)
			}
			if len(vals) != len(t.Cols) {
				return fmt.Errorf("table %s rowid %d: %d values, want %d", t.Name, rowid, len(vals), len(t.Cols))
			}
			if t.RowidCol >= 0 {
				vals[t.RowidCol] = record.IntV(rowid)
			}
			for _, ix := range t.Indexes {
				if _, ok, err := ix.tree.Get(ix.key(vals, rowid)); err != nil || !ok {
					return fmt.Errorf("index %s missing entry for %s rowid %d", ix.Name, t.Name, rowid)
				}
			}
		}
		if c.Err() != nil {
			return c.Err()
		}
	}
	free, err := db.p.FreeList()
	if err != nil {
		return err
	}
	if err := claim(free, "freelist"); err != nil {
		return err
	}
	for pg := uint32(1); pg < db.p.PageCount(); pg++ {
		if _, ok := owned[pg]; !ok {
			return fmt.Errorf("page %d is leaked (not in any tree or the freelist)", pg)
		}
	}
	return nil
}

func (ix *Index) key(vals []Value, rowid int64) []byte {
	k := make([]byte, 0, 32)
	for _, c := range ix.Cols {
		k = record.EncodeKey(k, vals[c])
	}
	return record.EncodeKey(k, record.IntV(rowid))
}

func (ix *Index) prefix(vals []Value) []byte {
	k := make([]byte, 0, 32)
	for _, c := range ix.Cols {
		k = record.EncodeKey(k, vals[c])
	}
	return k
}
