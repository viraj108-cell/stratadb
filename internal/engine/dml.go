package engine

import (
	"bytes"
	"fmt"
	"sort"
	"strings"

	"github.com/viraj108-cell/stratadb/internal/btree"
	"github.com/viraj108-cell/stratadb/internal/record"
	"github.com/viraj108-cell/stratadb/internal/sql"
)

func (db *DB) nameTaken(name string) bool {
	n := strings.ToLower(name)
	_, t := db.tables[n]
	_, i := db.indexes[n]
	_, v := db.views[n]
	return t || i || v
}

func (db *DB) createTable(s *sql.CreateTable) *Result {
	if db.nameTaken(s.Name) {
		if s.IfNotExists {
			return &Result{}
		}
		fail("table %s already exists", s.Name)
	}
	if strings.HasPrefix(strings.ToLower(s.Name), "sqlite_") {
		fail("object name reserved for internal use: %s", s.Name)
	}
	seen := map[string]bool{}
	for _, c := range s.Cols {
		if seen[strings.ToLower(c.Name)] {
			fail("duplicate column name: %s", c.Name)
		}
		seen[strings.ToLower(c.Name)] = true
	}
	t := tableFromDef(s)
	tr, err := btree.Create(db.p)
	must(err)
	t.Root, t.tree, t.SQL = tr.Root, tr, sqlCreateTable(s)
	must(db.putSchema("table", t.Name, t.Name, t.Root, t.SQL))
	db.tables[strings.ToLower(t.Name)] = t
	// PRIMARY KEY (unless it is the rowid) and UNIQUE become automatic indexes.
	var uniq [][]string
	pk := s.PrimaryKey
	for _, c := range s.Cols {
		if c.PrimaryKey {
			pk = []string{c.Name}
		}
		if c.Unique {
			uniq = append(uniq, []string{c.Name})
		}
	}
	if len(pk) > 0 && t.RowidCol < 0 {
		uniq = append([][]string{pk}, uniq...)
	}
	uniq = append(uniq, s.Uniques...)
	for i, cols := range uniq {
		ci := &sql.CreateIndex{Name: fmt.Sprintf("sqlite_autoindex_%s_%d", t.Name, i+1), Table: t.Name, Unique: true}
		for _, c := range cols {
			if t.colIndex(c) < 0 {
				fail("no such column: %s", c)
			}
			ci.Cols = append(ci.Cols, sql.IndexCol{Name: c})
		}
		db.buildIndex(ci, t, true)
	}
	return &Result{}
}

// sqlCreateTable regenerates canonical CREATE TABLE text for the schema.
func sqlCreateTable(s *sql.CreateTable) string {
	var b strings.Builder
	fmt.Fprintf(&b, "CREATE TABLE %s(", quoteIdent(s.Name))
	for i, c := range s.Cols {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(quoteIdent(c.Name))
		if c.Type != "" {
			b.WriteString(" " + c.Type)
		}
		if c.PrimaryKey {
			b.WriteString(" PRIMARY KEY")
		}
		if c.NotNull {
			b.WriteString(" NOT NULL")
		}
		if c.Unique {
			b.WriteString(" UNIQUE")
		}
		if c.Default != nil {
			b.WriteString(" DEFAULT (" + exprSQL(c.Default) + ")")
		}
	}
	if len(s.PrimaryKey) > 0 {
		b.WriteString(", PRIMARY KEY(" + joinIdents(s.PrimaryKey) + ")")
	}
	for _, u := range s.Uniques {
		b.WriteString(", UNIQUE(" + joinIdents(u) + ")")
	}
	b.WriteString(")")
	return b.String()
}

func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

func joinIdents(xs []string) string {
	var q []string
	for _, x := range xs {
		q = append(q, quoteIdent(x))
	}
	return strings.Join(q, ", ")
}

// exprSQL renders simple default expressions back to SQL.
func exprSQL(x sql.Expr) string {
	switch e := x.(type) {
	case *sql.Literal:
		switch e.V.K {
		case record.Null:
			return "NULL"
		case record.Text:
			return "'" + strings.ReplaceAll(e.V.S, "'", "''") + "'"
		case record.Blob:
			return fmt.Sprintf("X'%X'", e.V.S)
		}
		return e.V.String()
	case *sql.Unary:
		return e.Op + exprSQL(e.X)
	}
	fail("unsupported DEFAULT expression")
	return ""
}

func (db *DB) createIndex(s *sql.CreateIndex) *Result {
	if db.nameTaken(s.Name) {
		if s.IfNotExists {
			return &Result{}
		}
		fail("index %s already exists", s.Name)
	}
	t, ok := db.tables[strings.ToLower(s.Table)]
	if !ok {
		fail("no such table: %s", s.Table)
	}
	db.buildIndex(s, t, false)
	return &Result{}
}

func (db *DB) buildIndex(s *sql.CreateIndex, t *Table, auto bool) {
	ix, err := indexFromDef(s, t)
	if err != nil {
		fail("%v", err)
	}
	tr, err := btree.Create(db.p)
	must(err)
	ix.Root, ix.tree, ix.Auto = tr.Root, tr, auto
	var b strings.Builder
	if s.Unique {
		fmt.Fprintf(&b, "CREATE UNIQUE INDEX %s ON %s(", quoteIdent(s.Name), quoteIdent(t.Name))
	} else {
		fmt.Fprintf(&b, "CREATE INDEX %s ON %s(", quoteIdent(s.Name), quoteIdent(t.Name))
	}
	for i, c := range s.Cols {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(quoteIdent(c.Name))
		if c.Desc {
			b.WriteString(" DESC")
		}
	}
	b.WriteString(")")
	ix.SQL = b.String()
	// Populate from existing rows (collect first: we must not write while a
	// cursor is open on another tree of the same pager... it is safe, but
	// collecting keeps the rule simple).
	type kv struct {
		vals  []Value
		rowid int64
	}
	var rows []kv
	c := t.tree.Cursor()
	for ok := c.First(); ok; ok = c.Next() {
		vals, err := record.DecodeRow(c.Value())
		must(err)
		id := record.RowidFromKey(c.Key())
		for len(vals) < len(t.Cols) {
			vals = append(vals, record.NullValue)
		}
		if t.RowidCol >= 0 {
			vals[t.RowidCol] = record.IntV(id)
		}
		rows = append(rows, kv{vals, id})
	}
	must(c.Err())
	// Insert in key order: sequential inserts touch each leaf once instead
	// of jumping around the tree.
	keys := make([][]byte, len(rows))
	for i, r := range rows {
		keys[i] = ix.key(r.vals, r.rowid)
	}
	sort.Slice(keys, func(i, j int) bool { return bytes.Compare(keys[i], keys[j]) < 0 })
	if ix.Unique {
		plen := func(k []byte) int { return len(k) - 17 } // strip the trailing rowid
		for i := 1; i < len(keys); i++ {
			a, b := keys[i-1], keys[i]
			if bytes.Equal(a[:plen(a)], b[:plen(b)]) && !hasNullPrefix(a[:plen(a)]) {
				fail("UNIQUE constraint failed: %s", ix.colNames())
			}
		}
	}
	must(ix.tree.BulkLoad(keys, nil))
	must(db.putSchema("index", ix.Name, t.Name, ix.Root, ix.SQL))
	t.Indexes = append(t.Indexes, ix)
	db.indexes[strings.ToLower(ix.Name)] = ix
}

// hasNullPrefix reports whether an encoded index prefix contains a NULL
// (NULLs never violate UNIQUE).
func hasNullPrefix(p []byte) bool {
	for len(p) > 0 {
		v, n := record.DecodeKeyValue(p)
		if v.IsNull() {
			return true
		}
		p = p[n:]
	}
	return false
}

func (ix *Index) colNames() string {
	var n []string
	for _, c := range ix.Cols {
		n = append(n, ix.Table.Name+"."+ix.Table.Cols[c].Name)
	}
	return strings.Join(n, ", ")
}

// conflict reports whether another row already has these unique values.
// NULLs never conflict.
func (ix *Index) conflict(vals []Value, rowid int64) bool {
	for _, c := range ix.Cols {
		if vals[c].IsNull() {
			return false
		}
	}
	return len(ix.conflictingRowids(vals, rowid)) > 0
}

func (ix *Index) conflictingRowids(vals []Value, rowid int64) []int64 {
	p := ix.prefix(vals)
	c := ix.tree.Cursor()
	var out []int64
	for ok := c.Seek(p); ok && bytes.HasPrefix(c.Key(), p); ok = c.Next() {
		if id := record.RowidFromIndexKey(c.Key()); id != rowid {
			out = append(out, id)
		}
	}
	must(c.Err())
	return out
}

func (db *DB) createView(s *sql.CreateView) *Result {
	if db.nameTaken(s.Name) {
		if s.IfNotExists {
			return &Result{}
		}
		fail("view %s already exists", s.Name)
	}
	// Validate by compiling once.
	db.compileSelect(s.Select, nil)
	text := s.SQLText()
	must(db.putSchema("view", s.Name, s.Name, 0, text))
	db.views[strings.ToLower(s.Name)] = &View{Name: s.Name, Select: s.Select, SQL: text}
	return &Result{}
}

func (db *DB) drop(s *sql.Drop) *Result {
	n := strings.ToLower(s.Name)
	switch s.What {
	case "TABLE":
		t, ok := db.tables[n]
		if !ok {
			if s.IfExists {
				return &Result{}
			}
			fail("no such table: %s", s.Name)
		}
		for _, ix := range t.Indexes {
			must(ix.tree.Drop())
			must(db.delSchema(ix.Name))
			delete(db.indexes, strings.ToLower(ix.Name))
		}
		must(t.tree.Drop())
		must(db.delSchema(t.Name))
		delete(db.tables, n)
		db.dropTriggersOn(n)
	case "INDEX":
		ix, ok := db.indexes[n]
		if !ok {
			if s.IfExists {
				return &Result{}
			}
			fail("no such index: %s", s.Name)
		}
		if ix.Auto {
			fail("index associated with UNIQUE or PRIMARY KEY constraint cannot be dropped")
		}
		must(ix.tree.Drop())
		must(db.delSchema(ix.Name))
		delete(db.indexes, n)
		t := ix.Table
		for i, x := range t.Indexes {
			if x == ix {
				t.Indexes = append(t.Indexes[:i], t.Indexes[i+1:]...)
				break
			}
		}
	case "VIEW":
		if _, ok := db.views[n]; !ok {
			if s.IfExists {
				return &Result{}
			}
			fail("no such view: %s", s.Name)
		}
		must(db.delSchema(s.Name))
		delete(db.views, n)
		db.dropTriggersOn(n)
	case "TRIGGER":
		tr, ok := db.triggers[n]
		if !ok {
			if s.IfExists {
				return &Result{}
			}
			fail("no such trigger: %s", s.Name)
		}
		db.removeTrigger(tr)
	}
	return &Result{}
}

func (db *DB) removeTrigger(tr *Trigger) {
	must(db.delSchema(tr.Name))
	delete(db.triggers, strings.ToLower(tr.Name))
	for i, x := range db.triggerOrder {
		if x == tr {
			db.triggerOrder = append(db.triggerOrder[:i], db.triggerOrder[i+1:]...)
			break
		}
	}
}

func (db *DB) dropTriggersOn(target string) {
	for _, tr := range append([]*Trigger(nil), db.triggerOrder...) {
		if tr.Target == target {
			db.removeTrigger(tr)
		}
	}
}

// ------------------------------------------------------------ row writes

func (db *DB) nextRowid(t *Table) int64 {
	k, err := t.tree.Last()
	must(err)
	if k == nil {
		return 1
	}
	id := record.RowidFromKey(k)
	if id == 1<<63-1 {
		fail("database or disk is full (rowid space exhausted)")
	}
	return id + 1
}

// writeRow stores a row and its index entries. vals must already have
// affinity applied; the rowid column (if any) is stored as NULL.
func (db *DB) writeRow(t *Table, rowid int64, vals []Value) {
	stored := append([]Value(nil), vals...)
	if t.RowidCol >= 0 {
		stored[t.RowidCol] = record.NullValue
	}
	must(t.tree.Put(record.RowidKey(rowid), record.EncodeRow(stored)))
	for _, ix := range t.Indexes {
		must(ix.tree.Put(ix.key(vals, rowid), nil))
	}
	t.estRows++ // callers only write rowids that are not present
}

func (db *DB) readRow(t *Table, rowid int64) ([]Value, bool) {
	data, ok, err := t.tree.Get(record.RowidKey(rowid))
	must(err)
	if !ok {
		return nil, false
	}
	vals, err := record.DecodeRow(data)
	must(err)
	for len(vals) < len(t.Cols) {
		vals = append(vals, record.NullValue)
	}
	if t.RowidCol >= 0 {
		vals[t.RowidCol] = record.IntV(rowid)
	}
	return vals, true
}

func (db *DB) deleteRow(t *Table, rowid int64) {
	vals, ok := db.readRow(t, rowid)
	if !ok {
		return
	}
	for _, ix := range t.Indexes {
		_, err := ix.tree.Delete(ix.key(vals, rowid))
		must(err)
	}
	_, err := t.tree.Delete(record.RowidKey(rowid))
	must(err)
	t.estRows--
}

// checkRow enforces NOT NULL and UNIQUE. With replace=true conflicting rows
// are deleted instead; it returns false if the row should be skipped (IGNORE).
func (db *DB) checkRow(t *Table, rowid int64, vals []Value, orWhat string, isNewRowid bool) bool {
	for i, c := range t.Cols {
		if c.NotNull && vals[i].IsNull() && i != t.RowidCol {
			if orWhat == "IGNORE" {
				return false
			}
			fail("NOT NULL constraint failed: %s.%s", t.Name, c.Name)
		}
	}
	if isNewRowid {
		if _, exists := db.readRow(t, rowid); exists {
			switch orWhat {
			case "REPLACE":
				db.deleteRow(t, rowid)
			case "IGNORE":
				return false
			default:
				name := "rowid"
				if t.RowidCol >= 0 {
					name = t.Cols[t.RowidCol].Name
				}
				fail("UNIQUE constraint failed: %s.%s", t.Name, name)
			}
		}
	}
	for _, ix := range t.Indexes {
		if !ix.Unique {
			continue
		}
		skip := false
		for _, c := range ix.Cols {
			if vals[c].IsNull() {
				skip = true
			}
		}
		if skip {
			continue
		}
		ids := ix.conflictingRowids(vals, rowid)
		if len(ids) == 0 {
			continue
		}
		switch orWhat {
		case "REPLACE":
			for _, id := range ids {
				db.deleteRow(t, id)
			}
		case "IGNORE":
			return false
		default:
			fail("UNIQUE constraint failed: %s", ix.colNames())
		}
	}
	return true
}

// insertSourceRows evaluates the VALUES rows or the SELECT of an INSERT.
// Everything is gathered before any row is written, so INSERT ... SELECT
// from the same table sees the table as it was.
func (db *DB) insertSourceRows(s *sql.Insert) [][]Value {
	psc, pen := db.frame()
	var rows [][]Value
	if s.Select != nil {
		cs := db.compileSelect(s.Select, psc)
		cs.run(pen, func(r []Value) bool {
			rows = append(rows, append([]Value(nil), r...))
			return true
		})
		return rows
	}
	sc := &scope{db: db, parent: psc}
	en := &env{outer: pen}
	for _, r := range s.Rows {
		var vals []Value
		for _, x := range r {
			vals = append(vals, sc.compile(x)(en))
		}
		rows = append(rows, vals)
	}
	return rows
}

func (db *DB) insert(s *sql.Insert) *Result {
	name := strings.ToLower(s.Table)
	t, ok := db.tables[name]
	if !ok {
		if v, isView := db.views[name]; isView {
			return db.insertIntoView(v, s)
		}
		fail("no such table: %s", s.Table)
	}
	// Map target columns.
	var target []int
	if len(s.Cols) == 0 {
		for i := range t.Cols {
			target = append(target, i)
		}
	} else {
		seen := map[int]bool{}
		for _, c := range s.Cols {
			i := t.colIndex(c)
			if i < 0 {
				if isRowidName(c) {
					i = -1
				} else {
					fail("table %s has no column named %s", t.Name, c)
				}
			}
			if seen[i] {
				fail("duplicate column %s in INSERT", c)
			}
			seen[i] = true
			target = append(target, i)
		}
	}
	rows := db.insertSourceRows(s)
	defaults := make([]Value, len(t.Cols))
	for i, c := range t.Cols {
		if c.Default != nil {
			defaults[i] = (&scope{db: db}).compile(c.Default)(&env{})
		}
	}
	cols, affs := colNames(t), colAffs(t)
	n := 0
	for _, r := range rows {
		if len(r) != len(target) && !(len(r) == 0 && len(s.Cols) == 0) {
			fail("%d values for %d columns", len(r), len(target))
		}
		vals := append([]Value(nil), defaults...)
		var explicitRowid *Value
		for j, ci := range target {
			if j >= len(r) {
				break
			}
			if ci == -1 || ci == t.RowidCol {
				v := r[j]
				explicitRowid = &v
				if ci == -1 {
					continue
				}
			}
			vals[ci] = r[j]
		}
		for i, c := range t.Cols {
			if i != t.RowidCol {
				vals[i] = record.ApplyAffinity(vals[i], c.Aff)
			}
		}
		haveRowid := explicitRowid != nil && !explicitRowid.IsNull()
		var rowid int64 = -1 // what BEFORE INSERT triggers see for an automatic rowid
		if haveRowid {
			id, ok := rowidOf(*explicitRowid)
			if !ok {
				fail("datatype mismatch")
			}
			rowid = id
		}
		if t.RowidCol >= 0 {
			vals[t.RowidCol] = record.IntV(rowid) // -1 until assigned, as in SQLite
		}
		if !db.fire(name, "BEFORE", "INSERT", cols, affs, t, nil, 0, vals, rowid, nil) {
			continue
		}
		if !haveRowid {
			rowid = db.nextRowid(t) // after BEFORE triggers, which may have inserted rows
		}
		if t.RowidCol >= 0 {
			vals[t.RowidCol] = record.IntV(rowid)
		}
		if !db.checkRow(t, rowid, vals, s.OrWhat, true) {
			continue
		}
		db.writeRow(t, rowid, vals)
		n++
		db.fire(name, "AFTER", "INSERT", cols, affs, t, nil, 0, vals, rowid, nil)
	}
	return &Result{RowsAffected: n}
}

// rowMatcher finds the rows an UPDATE or DELETE targets and evaluates SET
// expressions against a row.
type rowMatcher struct {
	t      *Table
	ids    []int64
	setFns []evalFn
	src    *source
	en     *env
}

func (db *DB) matchRows(t *Table, where sql.Expr, set []sql.Assignment) *rowMatcher {
	psc, pen := db.frame()
	sc := &scope{db: db, parent: psc}
	sc.addSource(&source{name: strings.ToLower(t.Name), table: t, cols: colNames(t), affs: colAffs(t)})
	var conjs []*conj
	for _, x := range splitAnd(where, nil) {
		sc.used = 0
		fn := sc.compile(x)
		c := &conj{x: x, fn: fn, mask: sc.used, leftOn: -1}
		c.sargs = sc.sargsFor(x)
		conjs = append(conjs, c)
	}
	plan := sc.plan(conjs)
	m := &rowMatcher{t: t, src: sc.srcs[0], en: &env{row: make([]Value, sc.width), outer: pen}}
	for _, a := range set {
		m.setFns = append(m.setFns, sc.compile(a.Expr))
	}
	plan.execute(m.en, func() bool {
		m.ids = append(m.ids, m.en.row[m.src.rowidSlot].I)
		return true
	})
	return m
}

// newValues evaluates the SET expressions with old as the current row.
func (m *rowMatcher) newValues(old []Value, id int64) []Value {
	copy(m.en.row, old)
	m.en.row[m.src.rowidSlot] = record.IntV(id)
	out := make([]Value, len(m.setFns))
	for i, f := range m.setFns {
		out[i] = f(m.en)
	}
	return out
}

func colNames(t *Table) []string {
	var n []string
	for _, c := range t.Cols {
		n = append(n, c.Name)
	}
	return n
}

func colAffs(t *Table) []record.Affinity {
	var a []record.Affinity
	for _, c := range t.Cols {
		a = append(a, c.Aff)
	}
	return a
}

func (db *DB) delete(s *sql.Delete) *Result {
	name := strings.ToLower(s.Table)
	t, ok := db.tables[name]
	if !ok {
		if v, isView := db.views[name]; isView {
			return db.deleteFromView(v, s)
		}
		fail("no such table: %s", s.Table)
	}
	m := db.matchRows(t, s.Where, nil)
	cols, affs := colNames(t), colAffs(t)
	n := 0
	for _, id := range m.ids {
		old, ok := db.readRow(t, id)
		if !ok {
			continue // removed by a trigger earlier in this statement
		}
		if !db.fire(name, "BEFORE", "DELETE", cols, affs, t, old, id, nil, 0, nil) {
			continue
		}
		if old, ok = db.readRow(t, id); !ok {
			continue
		}
		db.deleteRow(t, id)
		n++
		db.fire(name, "AFTER", "DELETE", cols, affs, t, old, id, nil, 0, nil)
	}
	return &Result{RowsAffected: n}
}

func (db *DB) update(s *sql.Update) *Result {
	name := strings.ToLower(s.Table)
	t, ok := db.tables[name]
	if !ok {
		if v, isView := db.views[name]; isView {
			return db.updateView(v, s)
		}
		fail("no such table: %s", s.Table)
	}
	cols := make([]int, len(s.Set))
	setCols := map[string]bool{}
	for i, a := range s.Set {
		ci := t.colIndex(a.Col)
		if ci < 0 {
			if isRowidName(a.Col) {
				ci = -1
			} else {
				fail("no such column: %s", a.Col)
			}
		}
		cols[i] = ci
		setCols[strings.ToLower(a.Col)] = true
	}
	m := db.matchRows(t, s.Where, s.Set)
	names, affs := colNames(t), colAffs(t)
	n := 0
	for _, id := range m.ids {
		old, ok := db.readRow(t, id)
		if !ok {
			continue
		}
		nv := m.newValues(old, id)
		vals := append([]Value(nil), old...)
		newID := id
		for i, ci := range cols {
			if ci == -1 || ci == t.RowidCol {
				nid, ok := rowidOf(nv[i])
				if !ok {
					fail("datatype mismatch")
				}
				newID = nid
				if ci == -1 {
					continue
				}
			}
			vals[ci] = record.ApplyAffinity(nv[i], t.Cols[ci].Aff)
		}
		if t.RowidCol >= 0 {
			vals[t.RowidCol] = record.IntV(newID)
		}
		if !db.fire(name, "BEFORE", "UPDATE", names, affs, t, old, id, vals, newID, setCols) {
			continue
		}
		if _, ok := db.readRow(t, id); !ok {
			continue
		}
		db.deleteRow(t, id)
		if !db.checkRow(t, newID, vals, "", newID != id) {
			continue
		}
		db.writeRow(t, newID, vals)
		n++
		db.fire(name, "AFTER", "UPDATE", names, affs, t, old, id, vals, newID, setCols)
	}
	return &Result{RowsAffected: n}
}

func (db *DB) reindex(s *sql.Reindex) *Result {
	var targets []*Index
	n := strings.ToLower(s.Name)
	switch {
	case n == "":
		for _, t := range db.tables {
			targets = append(targets, t.Indexes...)
		}
	case db.indexes[n] != nil:
		targets = []*Index{db.indexes[n]}
	case db.tables[n] != nil:
		targets = db.tables[n].Indexes
	default:
		fail("unable to identify the object to be reindexed")
	}
	for _, ix := range targets {
		t := ix.Table
		must(ix.tree.Clear())
		c := t.tree.Cursor()
		var keys [][]byte
		for ok := c.First(); ok; ok = c.Next() {
			id := record.RowidFromKey(c.Key())
			vals, err := record.DecodeRow(c.Value())
			must(err)
			for len(vals) < len(t.Cols) {
				vals = append(vals, record.NullValue)
			}
			if t.RowidCol >= 0 {
				vals[t.RowidCol] = record.IntV(id)
			}
			keys = append(keys, ix.key(vals, id))
		}
		must(c.Err())
		sort.Slice(keys, func(i, j int) bool { return bytes.Compare(keys[i], keys[j]) < 0 })
		must(ix.tree.BulkLoad(keys, nil))
	}
	return &Result{}
}
