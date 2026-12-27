package engine

import (
	"strings"

	"github.com/viraj108-cell/stratadb/internal/record"
	"github.com/viraj108-cell/stratadb/internal/sql"
)

// Trigger is a row-level trigger on a table (BEFORE/AFTER) or a view
// (INSTEAD OF).
type Trigger struct {
	Name   string
	Target string // lower-case table or view name
	Timing string
	Event  string
	Cols   []string
	When   sql.Expr
	Body   []sql.Stmt
	SQL    string
	seq    uint32 // creation order, stored in the schema's root-page column
}

// trigFrame is what a running trigger body sees: the NEW / OLD pseudo-rows.
type trigFrame struct {
	sc *scope
	en *env
}

// raiseIgnore unwinds to the row loop of the statement that fired the
// trigger, which then skips the current row (RAISE(IGNORE)).
type raiseIgnore struct{}

const maxTriggerDepth = 1000

func (db *DB) createTrigger(s *sql.CreateTrigger) *Result {
	n := strings.ToLower(s.Name)
	if _, ok := db.triggers[n]; ok {
		if s.IfNotExists {
			return &Result{}
		}
		fail("trigger %s already exists", s.Name)
	}
	target := strings.ToLower(s.Table)
	_, isTable := db.tables[target]
	_, isView := db.views[target]
	switch {
	case !isTable && !isView:
		fail("no such table: %s", s.Table)
	case isView && s.Timing != "INSTEAD OF":
		fail("cannot create %s trigger on view: %s", s.Timing, s.Table)
	case isTable && s.Timing == "INSTEAD OF":
		fail("cannot create INSTEAD OF trigger on table: %s", s.Table)
	}
	if isTable {
		t := db.tables[target]
		for _, c := range s.Cols {
			if t.colIndex(c) < 0 {
				fail("no such column: %s", c)
			}
		}
	}
	tr := triggerFromDef(s)
	for _, x := range db.triggerOrder {
		if x.seq >= tr.seq {
			tr.seq = x.seq + 1
		}
	}
	must(db.putSchema("trigger", s.Name, s.Table, tr.seq, s.Text))
	db.triggers[n] = tr
	db.triggerOrder = append(db.triggerOrder, tr)
	return &Result{}
}

func triggerFromDef(s *sql.CreateTrigger) *Trigger {
	return &Trigger{Name: s.Name, Target: strings.ToLower(s.Table), Timing: s.Timing, Event: s.Event,
		Cols: s.Cols, When: s.When, Body: s.Body, SQL: s.Text}
}

// triggersFor returns matching triggers, newest first (SQLite's order).
func (db *DB) triggersFor(target, timing, event string) []*Trigger {
	var out []*Trigger
	for _, tr := range db.triggerOrder {
		if tr.Target == target && tr.Timing == timing && tr.Event == event {
			out = append([]*Trigger{tr}, out...)
		}
	}
	return out
}

// pseudoSource builds the NEW or OLD source for a trigger body.
func pseudoSource(name string, cols []string, affs []record.Affinity, t *Table) *source {
	return &source{name: name, cols: cols, affs: affs, table: t, qualifiedOnly: true}
}

// fire runs every matching trigger for one row. oldRow/newRow are full
// column vectors (nil when the event has none); setCols lists the columns
// an UPDATE assigns (for UPDATE OF). It returns false if a trigger ran
// RAISE(IGNORE), meaning the caller must skip this row.
func (db *DB) fire(target, timing, event string, cols []string, affs []record.Affinity, t *Table,
	oldRow []Value, oldID int64, newRow []Value, newID int64, setCols map[string]bool) (ok bool) {
	trs := db.triggersFor(target, timing, event)
	if len(trs) == 0 {
		return true
	}
	defer func() {
		if r := recover(); r != nil {
			if _, ign := r.(raiseIgnore); ign {
				ok = false
				return
			}
			panic(r)
		}
	}()
	for _, tr := range trs {
		if db.onStack(tr) {
			continue // recursive_triggers is off: a trigger never re-fires itself
		}
		if event == "UPDATE" && len(tr.Cols) > 0 {
			hit := false
			for _, c := range tr.Cols {
				if setCols[strings.ToLower(c)] {
					hit = true
				}
			}
			if !hit {
				continue
			}
		}
		if len(db.trigStack) >= maxTriggerDepth {
			fail("too many levels of trigger recursion")
		}
		sc := &scope{db: db}
		var row []Value
		addPseudo := func(name string, vals []Value, id int64) {
			s := pseudoSource(name, cols, affs, t)
			sc.addSource(s)
			row = append(row, vals...)
			if s.rowidSlot >= 0 {
				row = append(row, record.IntV(id))
			}
		}
		if oldRow != nil {
			addPseudo("old", oldRow, oldID)
		}
		if newRow != nil {
			addPseudo("new", newRow, newID)
		}
		fr := &trigFrame{sc: sc, en: &env{row: row}}
		db.trigStack = append(db.trigStack, tr)
		db.frames = append(db.frames, fr)
		func() {
			defer func() {
				db.trigStack = db.trigStack[:len(db.trigStack)-1]
				db.frames = db.frames[:len(db.frames)-1]
			}()
			if tr.When != nil {
				if !isTrue(sc.compile(tr.When)(fr.en)) {
					return
				}
			}
			for _, st := range tr.Body {
				db.run(st)
			}
		}()
	}
	return true
}

func (db *DB) onStack(tr *Trigger) bool {
	for _, x := range db.trigStack {
		if x == tr {
			return true
		}
	}
	return false
}

// frame returns the scope and env statements compile against: the
// innermost running trigger's NEW/OLD, or nothing at top level.
func (db *DB) frame() (*scope, *env) {
	if len(db.frames) == 0 {
		return nil, nil
	}
	f := db.frames[len(db.frames)-1]
	return f.sc, f.en
}

func (sc *scope) compileRaise(e *sql.Raise) evalFn {
	if len(sc.db.frames) == 0 {
		fail("RAISE() may only be used within a trigger-program")
	}
	action, msg := e.Action, e.Msg
	return func(*env) Value {
		switch action {
		case "IGNORE":
			panic(raiseIgnore{})
		case "ROLLBACK":
			panic(&Error{Msg: msg, Rollback: true})
		default:
			panic(&Error{Msg: msg})
		}
	}
}

// ------------------------------------------------------------ INSTEAD OF

func (db *DB) viewCols(v *View) ([]string, []record.Affinity) {
	cs := db.compileSelect(v.Select, nil)
	return cs.cols, cs.affs
}

func (db *DB) insertIntoView(v *View, s *sql.Insert) *Result {
	trs := db.triggersFor(strings.ToLower(v.Name), "INSTEAD OF", "INSERT")
	if len(trs) == 0 {
		fail("cannot modify %s because it is a view", v.Name)
	}
	cols, affs := db.viewCols(v)
	rows := db.insertSourceRows(s)
	target := make([]int, 0, len(cols))
	if len(s.Cols) == 0 {
		for i := range cols {
			target = append(target, i)
		}
	} else {
		for _, c := range s.Cols {
			i := indexFold(cols, c)
			if i < 0 {
				fail("table %s has no column named %s", v.Name, c)
			}
			target = append(target, i)
		}
	}
	n := 0
	for _, r := range rows {
		if len(r) != len(target) {
			fail("%d values for %d columns", len(r), len(target))
		}
		vals := make([]Value, len(cols))
		for j, ci := range target {
			vals[ci] = r[j]
		}
		if db.fire(strings.ToLower(v.Name), "INSTEAD OF", "INSERT", cols, affs, nil, nil, 0, vals, 0, nil) {
			n++
		}
	}
	return &Result{RowsAffected: n}
}

// viewRows evaluates SELECT *, extra... FROM view WHERE where.
func (db *DB) viewRows(v *View, where sql.Expr, extra []sql.Expr) [][]Value {
	core := &sql.SelectCore{Cols: []sql.ResultCol{{Star: true}}, From: []sql.FromItem{{Table: v.Name}}, Where: where}
	for _, x := range extra {
		core.Cols = append(core.Cols, sql.ResultCol{Expr: x})
	}
	psc, pen := db.frame()
	cs := db.compileSelect(&sql.Select{Core: core}, psc)
	var out [][]Value
	cs.run(pen, func(r []Value) bool {
		out = append(out, append([]Value(nil), r...))
		return true
	})
	return out
}

func (db *DB) deleteFromView(v *View, s *sql.Delete) *Result {
	name := strings.ToLower(v.Name)
	if len(db.triggersFor(name, "INSTEAD OF", "DELETE")) == 0 {
		fail("cannot modify %s because it is a view", v.Name)
	}
	cols, affs := db.viewCols(v)
	n := 0
	for _, r := range db.viewRows(v, s.Where, nil) {
		if db.fire(name, "INSTEAD OF", "DELETE", cols, affs, nil, r, 0, nil, 0, nil) {
			n++
		}
	}
	return &Result{RowsAffected: n}
}

func (db *DB) updateView(v *View, s *sql.Update) *Result {
	name := strings.ToLower(v.Name)
	if len(db.triggersFor(name, "INSTEAD OF", "UPDATE")) == 0 {
		fail("cannot modify %s because it is a view", v.Name)
	}
	cols, affs := db.viewCols(v)
	var extra []sql.Expr
	idx := make([]int, len(s.Set))
	set := map[string]bool{}
	for i, a := range s.Set {
		idx[i] = indexFold(cols, a.Col)
		if idx[i] < 0 {
			fail("no such column: %s", a.Col)
		}
		extra = append(extra, a.Expr)
		set[strings.ToLower(a.Col)] = true
	}
	n := 0
	for _, r := range db.viewRows(v, s.Where, extra) {
		old := r[:len(cols)]
		nw := append([]Value(nil), old...)
		for i, ci := range idx {
			nw[ci] = r[len(cols)+i]
		}
		if db.fire(name, "INSTEAD OF", "UPDATE", cols, affs, nil, old, 0, nw, 0, set) {
			n++
		}
	}
	return &Result{RowsAffected: n}
}

func indexFold(list []string, s string) int {
	for i, x := range list {
		if strings.EqualFold(x, s) {
			return i
		}
	}
	return -1
}
