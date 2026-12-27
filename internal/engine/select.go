package engine

import (
	"fmt"
	"sort"
	"strings"

	"github.com/viraj108-cell/stratadb/internal/record"
	"github.com/viraj108-cell/stratadb/internal/sql"
)

// compiledSelect is a ready-to-run SELECT (possibly compound).
type compiledSelect struct {
	cols       []string
	affs       []record.Affinity
	correlated bool
	run        func(outer *env, emit func([]Value) bool)
}

// coreCompiled is one SELECT core; it emits output rows plus sort keys.
type coreCompiled struct {
	cols       []string
	affs       []record.Affinity
	exprs      []sql.Expr // result expressions (nil for * expansions)
	desc       []bool
	correlated bool
	run        func(outer *env, emit func(out, keys []Value) bool)
}

func (db *DB) execSelect(s *sql.Select) *Result {
	psc, pen := db.frame()
	cs := db.compileSelect(s, psc)
	res := &Result{Columns: cs.cols}
	cs.run(pen, func(r []Value) bool {
		res.Rows = append(res.Rows, append([]Value(nil), r...))
		return true
	})
	return res
}

func (db *DB) compileSelect(s *sql.Select, parent *scope) *compiledSelect {
	cs := &compiledSelect{}
	limScope := &scope{db: db, parent: parent}
	var limit, offset evalFn
	if s.Limit != nil {
		limit = limScope.compile(s.Limit)
	}
	if s.Offset != nil {
		offset = limScope.compile(s.Offset)
	}
	evalLimit := func(outer *env) (int64, int64) {
		lim, off := int64(-1), int64(0)
		en := &env{outer: outer}
		if limit != nil {
			v := limit(en)
			if v.K != record.Int {
				if n := record.ApplyAffinity(v, record.AffInteger); n.K == record.Int {
					v = n
				} else {
					fail("datatype mismatch")
				}
			}
			lim = v.I
		}
		if offset != nil {
			v := record.ApplyAffinity(offset(en), record.AffInteger)
			if v.K != record.Int {
				fail("datatype mismatch")
			}
			off = v.I
			if off < 0 {
				off = 0
			}
		}
		return lim, off
	}

	if len(s.Compound) == 0 {
		core := db.compileCore(s.Core, parent, s.OrderBy)
		cs.cols, cs.affs, cs.correlated = core.cols, core.affs, core.correlated || limScope.correlated
		ordered := len(s.OrderBy) > 0
		cs.run = func(outer *env, emit func([]Value) bool) {
			lim, off := evalLimit(outer)
			if lim == 0 {
				return
			}
			if !ordered {
				n, skipped := int64(0), int64(0)
				core.run(outer, func(out, _ []Value) bool {
					if skipped < off {
						skipped++
						return true
					}
					n++
					if !emit(out) {
						return false
					}
					return lim < 0 || n < lim
				})
				return
			}
			var rows []sortRow
			core.run(outer, func(out, keys []Value) bool {
				rows = append(rows, sortRow{append([]Value(nil), out...), append([]Value(nil), keys...)})
				return true
			})
			sortRows(rows, core.desc)
			emitRows(rows, lim, off, emit)
		}
		return cs
	}

	// Compound select: materialise each core, combine, then sort.
	cores := []*coreCompiled{db.compileCore(s.Core, parent, nil)}
	for _, part := range s.Compound {
		c := db.compileCore(part.Core, parent, nil)
		if len(c.cols) != len(cores[0].cols) {
			fail("SELECTs to the left and right of %s do not have the same number of result columns", part.Op)
		}
		cores = append(cores, c)
	}
	cs.cols, cs.affs = cores[0].cols, cores[0].affs
	for _, c := range cores {
		cs.correlated = cs.correlated || c.correlated
	}
	cs.correlated = cs.correlated || limScope.correlated
	// ORDER BY on a compound must name result columns.
	var orderIdx []int
	var desc []bool
	for _, t := range s.OrderBy {
		i := resolveCompoundOrder(t.Expr, cores[0])
		orderIdx = append(orderIdx, i)
		desc = append(desc, t.Desc)
	}
	cs.run = func(outer *env, emit func([]Value) bool) {
		collect := func(c *coreCompiled) [][]Value {
			var out [][]Value
			c.run(outer, func(r, _ []Value) bool {
				out = append(out, append([]Value(nil), r...))
				return true
			})
			return out
		}
		acc := collect(cores[0])
		for i, part := range s.Compound {
			right := collect(cores[i+1])
			switch part.Op {
			case "UNION ALL":
				acc = append(acc, right...)
			case "UNION":
				acc = distinctRows(append(acc, right...))
			case "INTERSECT":
				rs := rowSet(right)
				var out [][]Value
				for _, r := range distinctRows(acc) {
					if rs[rowKey(r)] {
						out = append(out, r)
					}
				}
				acc = out
			case "EXCEPT":
				rs := rowSet(right)
				var out [][]Value
				for _, r := range distinctRows(acc) {
					if !rs[rowKey(r)] {
						out = append(out, r)
					}
				}
				acc = out
			}
		}
		lim, off := evalLimit(outer)
		rows := make([]sortRow, len(acc))
		for i, r := range acc {
			keys := make([]Value, len(orderIdx))
			for j, k := range orderIdx {
				keys[j] = r[k]
			}
			rows[i] = sortRow{r, keys}
		}
		if len(orderIdx) > 0 {
			sortRows(rows, desc)
		}
		emitRows(rows, lim, off, emit)
	}
	return cs
}

func resolveCompoundOrder(x sql.Expr, c *coreCompiled) int {
	if lit, ok := x.(*sql.Literal); ok && lit.V.K == record.Int {
		k := int(lit.V.I)
		if k < 1 || k > len(c.cols) {
			fail("ORDER BY term out of range - should be between 1 and %d", len(c.cols))
		}
		return k - 1
	}
	if cr, ok := x.(*sql.ColumnRef); ok {
		for i, n := range c.cols {
			if strings.EqualFold(n, cr.Name) {
				return i
			}
		}
	}
	for i, e := range c.exprs {
		if e != nil && exprEqual(e, x) {
			return i
		}
	}
	fail("ORDER BY term does not match any column in the result set")
	return 0
}

func exprEqual(a, b sql.Expr) bool { return fmt.Sprintf("%#v", a) == fmt.Sprintf("%#v", b) }

type sortRow struct{ out, keys []Value }

func sortRows(rows []sortRow, desc []bool) {
	sort.SliceStable(rows, func(i, j int) bool {
		for k := range desc {
			c := record.Compare(rows[i].keys[k], rows[j].keys[k])
			if c != 0 {
				if desc[k] {
					return c > 0
				}
				return c < 0
			}
		}
		return false
	})
}

func emitRows(rows []sortRow, lim, off int64, emit func([]Value) bool) {
	for i, r := range rows {
		if int64(i) < off {
			continue
		}
		if lim >= 0 && int64(i)-off >= lim {
			return
		}
		if !emit(r.out) {
			return
		}
	}
}

func rowKey(r []Value) string { return string(record.EncodeKey(nil, r...)) }

func rowSet(rows [][]Value) map[string]bool {
	m := make(map[string]bool, len(rows))
	for _, r := range rows {
		m[rowKey(r)] = true
	}
	return m
}

func distinctRows(rows [][]Value) [][]Value {
	seen := map[string]bool{}
	var out [][]Value
	for _, r := range rows {
		k := rowKey(r)
		if !seen[k] {
			seen[k] = true
			out = append(out, r)
		}
	}
	return out
}

// ------------------------------------------------------------ SELECT core

type resultItem struct {
	expr  sql.Expr // nil: direct column read (star expansion)
	off   int
	src   int
	aff   record.Affinity
	name  string
	alias string
}

func (db *DB) buildSources(sc *scope, from []sql.FromItem, parent *scope) []sql.Expr {
	var extraOn []sql.Expr // ON conditions synthesised from USING / NATURAL
	for i, it := range from {
		src := &source{leftJoin: it.JoinOp == "LEFT"}
		switch {
		case it.Subquery != nil:
			sub := db.compileSelect(it.Subquery, parent)
			src.derived = sub
			src.cols, src.affs = sub.cols, sub.affs
			src.name = strings.ToLower(it.Alias)
			if src.name == "" {
				src.name = fmt.Sprintf("(subquery-%d)", i)
			}
		default:
			name := strings.ToLower(it.Table)
			if v, ok := db.views[name]; ok {
				sub := db.compileSelect(v.Select, nil)
				src.derived = sub
				src.cols, src.affs = sub.cols, sub.affs
			} else {
				t, ok := db.tables[name]
				if !ok {
					fail("no such table: %s", it.Table)
				}
				src.table = t
				for _, c := range t.Cols {
					src.cols = append(src.cols, c.Name)
					src.affs = append(src.affs, c.Aff)
				}
			}
			src.name = name
			if it.Alias != "" {
				src.name = strings.ToLower(it.Alias)
			}
		}
		var using []string
		if it.Natural && i > 0 {
			for _, c := range src.cols {
				for _, prev := range sc.srcs {
					if containsFold(prev.cols, c) {
						using = append(using, c)
						break
					}
				}
			}
		}
		using = append(using, it.Using...)
		for _, c := range using {
			var left *source
			for _, prev := range sc.srcs {
				if containsFold(prev.cols, c) {
					left = prev
					break
				}
			}
			if left == nil || !containsFold(src.cols, c) {
				fail("cannot join using column %s - column not present in both tables", c)
			}
			extraOn = append(extraOn, &sql.Binary{Op: "=",
				L: &sql.ColumnRef{Table: left.name, Name: c}, R: &sql.ColumnRef{Table: src.name, Name: c}})
		}
		sc.addSource(src)
		if src.derived != nil && src.derived.correlated {
			sc.correlated = true
		}
	}
	return extraOn
}

func containsFold(list []string, s string) bool {
	for _, x := range list {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}

func splitAnd(x sql.Expr, out []sql.Expr) []sql.Expr {
	if b, ok := x.(*sql.Binary); ok && b.Op == "AND" {
		return splitAnd(b.R, splitAnd(b.L, out))
	}
	if x == nil {
		return out
	}
	return append(out, x)
}

func (db *DB) compileCore(core *sql.SelectCore, parent *scope, order []sql.OrderTerm) *coreCompiled {
	cc := &coreCompiled{}
	if core.Values != nil {
		return db.compileValues(core, parent, order)
	}
	sc := &scope{db: db, parent: parent}
	extraOn := db.buildSources(sc, core.From, parent)
	if len(sc.srcs) > 64 {
		fail("at most 64 tables in a join")
	}

	// Result columns.
	var items []resultItem
	for _, rc := range core.Cols {
		switch {
		case rc.Star || rc.TableStar != "":
			matched := false
			for si, src := range sc.srcs {
				if rc.TableStar != "" && src.name != strings.ToLower(rc.TableStar) {
					continue
				}
				matched = true
				for ci, cn := range src.cols {
					items = append(items, resultItem{off: src.offset + ci, src: si, aff: src.affs[ci], name: cn})
				}
			}
			if !matched {
				if rc.TableStar != "" {
					fail("no such table: %s", rc.TableStar)
				}
				fail("no tables specified")
			}
		default:
			name := rc.Alias
			if name == "" {
				if cr, ok := rc.Expr.(*sql.ColumnRef); ok {
					name = cr.Name
				} else {
					name = fmt.Sprintf("column%d", len(items)+1)
				}
			}
			items = append(items, resultItem{expr: rc.Expr, name: name, alias: rc.Alias})
		}
	}

	// Is this an aggregate query?
	isAgg := len(core.GroupBy) > 0 || core.Having != nil
	for _, it := range items {
		if it.expr != nil && hasAggregate(it.expr) {
			isAgg = true
		}
	}
	for _, t := range order {
		if hasAggregate(t.Expr) {
			isAgg = true
		}
	}

	// WHERE / ON conjuncts.
	var conjs []*conj
	addConj := func(x sql.Expr, leftOn int) {
		sc.used = 0
		fn := sc.compile(x)
		c := &conj{x: x, fn: fn, mask: sc.used, leftOn: leftOn}
		c.sargs = sc.sargsFor(x)
		conjs = append(conjs, c)
	}
	for _, x := range splitAnd(core.Where, nil) {
		addConj(x, -1)
	}
	for i, it := range core.From {
		if it.On == nil {
			continue
		}
		for _, x := range splitAnd(it.On, nil) {
			if it.JoinOp == "LEFT" {
				addConj(x, i)
			} else {
				addConj(x, -1)
			}
		}
	}
	for _, x := range extraOn {
		// USING/NATURAL equalities belong to the right-hand source's ON clause
		sc.used = 0
		_ = sc.compile(x)
		m := sc.used
		hi := 0
		for i := range sc.srcs {
			if m&(1<<uint(i)) != 0 {
				hi = i
			}
		}
		if sc.srcs[hi].leftJoin {
			addConj(x, hi)
		} else {
			addConj(x, -1)
		}
	}

	plan := sc.plan(conjs)

	// Compile outputs.
	if isAgg {
		sc.agg = &aggCtx{}
		sc.allowAgg = true
	}
	outFns := make([]evalFn, len(items))
	for i, it := range items {
		cc.cols = append(cc.cols, it.name)
		cc.exprs = append(cc.exprs, it.expr)
		if it.expr == nil {
			off := it.off
			sc.used |= 1 << uint(it.src)
			outFns[i] = func(en *env) Value { return en.row[off] }
			cc.affs = append(cc.affs, it.aff)
		} else {
			outFns[i] = sc.compile(it.expr)
			cc.affs = append(cc.affs, sc.exprAff(it.expr))
		}
	}
	var having evalFn
	if core.Having != nil {
		having = sc.compile(core.Having)
	}
	type orderKey struct {
		out int
		fn  evalFn
	}
	var keys []orderKey
	for _, t := range order {
		cc.desc = append(cc.desc, t.Desc)
		if lit, ok := t.Expr.(*sql.Literal); ok && lit.V.K == record.Int {
			k := int(lit.V.I)
			if k < 1 || k > len(items) {
				fail("ORDER BY term out of range - should be between 1 and %d", len(items))
			}
			keys = append(keys, orderKey{out: k - 1})
			continue
		}
		if cr, ok := t.Expr.(*sql.ColumnRef); ok && cr.Table == "" {
			found := -1
			for i, it := range items {
				if it.alias != "" && strings.EqualFold(it.alias, cr.Name) {
					found = i
					break
				}
			}
			if found >= 0 {
				keys = append(keys, orderKey{out: found})
				continue
			}
		}
		keys = append(keys, orderKey{out: -1, fn: sc.compile(t.Expr)})
	}
	var groupFns []evalFn
	if len(core.GroupBy) > 0 {
		sc.allowAgg = false
		for _, g := range core.GroupBy {
			if lit, ok := g.(*sql.Literal); ok && lit.V.K == record.Int {
				k := int(lit.V.I)
				if k < 1 || k > len(items) {
					fail("GROUP BY term out of range - should be between 1 and %d", len(items))
				}
				groupFns = append(groupFns, outFns[k-1])
				continue
			}
			// A GROUP BY name means a FROM-clause column if there is one;
			// only otherwise is it a result-column alias (first match).
			if cr, ok := g.(*sql.ColumnRef); ok && cr.Table == "" && !sc.canResolve(cr) {
				found := -1
				for i, it := range items {
					if it.alias != "" && strings.EqualFold(it.alias, cr.Name) {
						found = i
						break
					}
				}
				if found >= 0 && items[found].expr != nil && !hasAggregate(items[found].expr) {
					groupFns = append(groupFns, sc.compile(items[found].expr))
					continue
				}
			}
			groupFns = append(groupFns, sc.compile(g))
		}
		sc.allowAgg = true
	}
	cc.correlated = sc.correlated

	nOut := len(items)
	produce := func(en *env, emit func(out, keys []Value) bool, distinct map[string]bool) bool {
		out := make([]Value, nOut)
		for i, f := range outFns {
			out[i] = f(en)
		}
		if distinct != nil {
			k := rowKey(out)
			if distinct[k] {
				return true
			}
			distinct[k] = true
		}
		ks := make([]Value, len(keys))
		for i, k := range keys {
			if k.out >= 0 {
				ks[i] = out[k.out]
			} else {
				ks[i] = k.fn(en)
			}
		}
		return emit(out, ks)
	}

	width := sc.width
	if !isAgg {
		cc.run = func(outer *env, emit func(out, keys []Value) bool) {
			en := &env{row: make([]Value, width), outer: outer}
			var distinct map[string]bool
			if core.Distinct {
				distinct = map[string]bool{}
			}
			plan.execute(en, func() bool { return produce(en, emit, distinct) })
		}
		return cc
	}

	calls := sc.agg.calls
	cc.run = func(outer *env, emit func(out, keys []Value) bool) {
		en := &env{row: make([]Value, width), outer: outer}
		type group struct {
			row    []Value
			states []aggState
		}
		groups := map[string]*group{}
		var orderG []*group
		plan.execute(en, func() bool {
			var gk string
			if len(groupFns) > 0 {
				vals := make([]Value, len(groupFns))
				for i, f := range groupFns {
					vals[i] = f(en)
				}
				gk = rowKey(vals)
			}
			g := groups[gk]
			if g == nil {
				g = &group{states: make([]aggState, len(calls))}
				groups[gk] = g
				orderG = append(orderG, g)
			}
			g.row = append(g.row[:0], en.row...)
			for i, c := range calls {
				c.step(&g.states[i], en)
			}
			return true
		})
		if len(orderG) == 0 && len(groupFns) == 0 {
			orderG = append(orderG, &group{row: make([]Value, width), states: make([]aggState, len(calls))})
		}
		var distinct map[string]bool
		if core.Distinct {
			distinct = map[string]bool{}
		}
		for _, g := range orderG {
			en.row = g.row
			en.aggs = make([]Value, len(calls))
			for i, c := range calls {
				en.aggs[i] = c.final(&g.states[i])
			}
			if having != nil {
				if t, null := record.Truth(having(en)); !t || null {
					continue
				}
			}
			if !produce(en, emit, distinct) {
				return
			}
		}
	}
	return cc
}

func (db *DB) compileValues(core *sql.SelectCore, parent *scope, order []sql.OrderTerm) *coreCompiled {
	cc := &coreCompiled{}
	sc := &scope{db: db, parent: parent}
	n := len(core.Values[0])
	var rows [][]evalFn
	for _, r := range core.Values {
		if len(r) != n {
			fail("all VALUES must have the same number of terms")
		}
		var fns []evalFn
		for _, x := range r {
			fns = append(fns, sc.compile(x))
		}
		rows = append(rows, fns)
	}
	for i := 0; i < n; i++ {
		cc.cols = append(cc.cols, fmt.Sprintf("column%d", i+1))
		cc.affs = append(cc.affs, record.AffBlob)
		cc.exprs = append(cc.exprs, nil)
	}
	var keyIdx []int
	for _, t := range order {
		keyIdx = append(keyIdx, resolveCompoundOrder(t.Expr, cc))
		cc.desc = append(cc.desc, t.Desc)
	}
	cc.correlated = sc.correlated
	cc.run = func(outer *env, emit func(out, keys []Value) bool) {
		en := &env{outer: outer}
		for _, r := range rows {
			out := make([]Value, n)
			for i, f := range r {
				out[i] = f(en)
			}
			ks := make([]Value, len(keyIdx))
			for i, k := range keyIdx {
				ks[i] = out[k]
			}
			if !emit(out, ks) {
				return
			}
		}
	}
	return cc
}
