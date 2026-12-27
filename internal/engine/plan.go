package engine

import (
	"bytes"
	"fmt"
	"math"
	"strings"

	"github.com/viraj108-cell/stratadb/internal/btree"
	"github.com/viraj108-cell/stratadb/internal/record"
	"github.com/viraj108-cell/stratadb/internal/sql"
)

// conj is one AND-term of a WHERE (or ON) clause.
type conj struct {
	x      sql.Expr
	fn     evalFn
	mask   uint64 // local sources referenced
	leftOn int    // source index if this is the ON clause of a LEFT JOIN, else -1
	sargs  []sarg
}

// sarg is a predicate of the form <column of src> <op> <expr> that an access
// path can use. mask is what the other side depends on.
type sarg struct {
	src, col int // col -1 = rowid
	op       string
	val      evalFn
	vals     []evalFn // op == "IN"
	mask     uint64
	colAff   record.Affinity
}

// sargsFor extracts index-usable predicates from one conjunct.
func (sc *scope) sargsFor(x sql.Expr) []sarg {
	colOf := func(e sql.Expr) (int, int, record.Affinity, bool) {
		cr, ok := e.(*sql.ColumnRef)
		if !ok {
			return 0, 0, 0, false
		}
		u, c := sc.saveState()
		depth, _, si, ci, aff := sc.resolve(cr)
		sc.restoreState(u, c)
		if depth != 0 {
			return 0, 0, 0, false
		}
		return si, ci, aff, true
	}
	usable := func(colAff, otherAff record.Affinity) bool {
		return otherAff == record.AffBlob || isNumAff(colAff) || colAff == otherAff
	}
	side := func(e sql.Expr) (evalFn, uint64) {
		u, c := sc.saveState()
		sc.used = 0
		fn := sc.compile(e)
		m := sc.used
		sc.restoreState(u, c)
		// correlation flags must survive: compile() may have marked inner
		// scopes, which is harmless; outer marks were already set by the
		// conjunct's own compile.
		return fn, m
	}
	flip := map[string]string{"=": "=", "<": ">", "<=": ">=", ">": "<", ">=": "<="}
	var out []sarg
	switch e := x.(type) {
	case *sql.Binary:
		if _, ok := flip[e.Op]; !ok {
			return nil
		}
		if si, ci, aff, ok := colOf(e.L); ok && usable(aff, sc.exprAff(e.R)) {
			fn, m := side(e.R)
			if m&(1<<uint(si)) == 0 {
				out = append(out, sarg{src: si, col: ci, op: e.Op, val: fn, mask: m, colAff: aff})
			}
		}
		if si, ci, aff, ok := colOf(e.R); ok && usable(aff, sc.exprAff(e.L)) {
			fn, m := side(e.L)
			if m&(1<<uint(si)) == 0 {
				out = append(out, sarg{src: si, col: ci, op: flip[e.Op], val: fn, mask: m, colAff: aff})
			}
		}
	case *sql.Between:
		if e.Not {
			return nil
		}
		if si, ci, aff, ok := colOf(e.X); ok &&
			usable(aff, sc.exprAff(e.Lo)) && usable(aff, sc.exprAff(e.Hi)) {
			lo, m1 := side(e.Lo)
			hi, m2 := side(e.Hi)
			if (m1|m2)&(1<<uint(si)) == 0 {
				out = append(out, sarg{src: si, col: ci, op: ">=", val: lo, mask: m1, colAff: aff},
					sarg{src: si, col: ci, op: "<=", val: hi, mask: m2, colAff: aff})
			}
		}
	case *sql.InList:
		if e.Not || e.Sub != nil || len(e.List) == 0 {
			return nil
		}
		if si, ci, aff, ok := colOf(e.X); ok {
			var fns []evalFn
			var m uint64
			for _, it := range e.List {
				if !usable(aff, sc.exprAff(it)) {
					return nil
				}
				fn, mm := side(it)
				fns = append(fns, fn)
				m |= mm
			}
			if m&(1<<uint(si)) == 0 {
				out = append(out, sarg{src: si, col: ci, op: "IN", vals: fns, mask: m, colAff: aff})
			}
		}
	}
	return out
}

// ------------------------------------------------------------ access paths

type accessKind int

const (
	accScan accessKind = iota
	accRowidEq
	accRowidIn
	accRowidRange
	accIndex   // equality prefix, optional range on the next column
	accIndexIn // IN list on the first index column
	accHash    // equality on a column with no index: hash the source once
)

type access struct {
	kind    accessKind
	idx     *Index
	eq      []evalFn
	eqAff   []record.Affinity
	in      []evalFn
	inAff   record.Affinity
	lo, hi  evalFn
	rngAff  record.Affinity
	hashCol int
	cost    float64
	desc    string
}

type level struct {
	src       *source
	srcIdx    int
	acc       access
	onFilters []evalFn
	filters   []evalFn
	left      bool

	hash     map[string][][]Value // accHash: built once
	derived  [][]Value            // cached rows of an uncorrelated derived table
	haveRows bool
}

type queryPlan struct {
	sc     *scope
	pre    []evalFn
	levels []*level
}

func (t *Table) estimate() float64 {
	if !t.estValid {
		n := 0
		c := t.tree.Cursor()
		for ok := c.First(); ok; ok = c.Next() {
			n++
		}
		t.estRows, t.estValid = n, true
	}
	if t.estRows < 1 {
		return 1
	}
	return float64(t.estRows)
}

func (sc *scope) rows(i int) float64 {
	if s := sc.srcs[i]; s.table != nil {
		return s.table.estimate()
	}
	return 100
}

// bestAccess picks the cheapest access path for source si when the sources
// in bound are already available.
func (sc *scope) bestAccess(si int, bound uint64, conjs []*conj) access {
	src := sc.srcs[si]
	n := sc.rows(si)
	best := access{kind: accScan, cost: n, desc: "SCAN " + src.name}
	consider := func(a access) {
		if a.cost < best.cost {
			best = a
		}
	}
	var sargs []sarg
	for _, c := range conjs {
		if c.leftOn >= 0 && c.leftOn != si {
			continue
		}
		if c.leftOn < 0 && src.leftJoin {
			continue // WHERE terms must not restrict the inner side of a LEFT JOIN
		}
		for _, s := range c.sargs {
			if s.src == si && s.mask&^bound == 0 {
				sargs = append(sargs, s)
			}
		}
	}
	find := func(col int, ops ...string) *sarg {
		for i := range sargs {
			if sargs[i].col != col {
				continue
			}
			for _, op := range ops {
				if sargs[i].op == op {
					return &sargs[i]
				}
			}
		}
		return nil
	}
	if src.table != nil {
		if s := find(-1, "="); s != nil {
			consider(access{kind: accRowidEq, eq: []evalFn{s.val}, cost: 1, desc: "SEARCH " + src.name + " USING ROWID (=)"})
		}
		if s := find(-1, "IN"); s != nil {
			consider(access{kind: accRowidIn, in: s.vals, cost: float64(len(s.vals)), desc: "SEARCH " + src.name + " USING ROWID (IN)"})
		}
		lo, hi := find(-1, ">", ">="), find(-1, "<", "<=")
		if lo != nil || hi != nil {
			a := access{kind: accRowidRange, cost: n / 3, desc: "SEARCH " + src.name + " USING ROWID RANGE"}
			if lo != nil {
				a.lo = lo.val
			}
			if hi != nil {
				a.hi = hi.val
			}
			if lo != nil && hi != nil {
				a.cost = n / 9
			}
			consider(a)
		}
		for _, ix := range src.table.Indexes {
			a := access{kind: accIndex, idx: ix}
			k := 0
			for _, col := range ix.Cols {
				s := find(col, "=")
				if s == nil {
					break
				}
				a.eq = append(a.eq, s.val)
				a.eqAff = append(a.eqAff, src.table.Cols[col].Aff)
				k++
			}
			cost := n
			for i := 0; i < k; i++ {
				cost /= 10
			}
			if k == len(ix.Cols) && ix.Unique {
				cost = 1
			}
			ranged := false
			if k < len(ix.Cols) {
				col := ix.Cols[k]
				lo, hi := find(col, ">", ">="), find(col, "<", "<=")
				if lo != nil {
					a.lo = lo.val
				}
				if hi != nil {
					a.hi = hi.val
				}
				if lo != nil || hi != nil {
					ranged = true
					a.rngAff = src.table.Cols[col].Aff
					cost /= 3
					if lo != nil && hi != nil {
						cost /= 3
					}
				}
			}
			if k > 0 || ranged {
				if cost < 1 {
					cost = 1
				}
				a.cost = cost + 0.5 // a little worse than a rowid lookup
				a.desc = fmt.Sprintf("SEARCH %s USING INDEX %s (%d eq%s)", src.name, ix.Name, k, map[bool]string{true: " + range", false: ""}[ranged])
				consider(a)
			}
			if k == 0 {
				if s := find(ix.Cols[0], "IN"); s != nil {
					consider(access{kind: accIndexIn, idx: ix, in: s.vals, inAff: src.table.Cols[ix.Cols[0]].Aff,
						cost: float64(len(s.vals)) * (n/10 + 1), desc: "SEARCH " + src.name + " USING INDEX " + ix.Name + " (IN)"})
				}
			}
		}
	}
	if src.table != nil || (src.derived != nil && !src.derived.correlated) {
		for i := range sargs {
			s := sargs[i]
			if s.op != "=" || s.col < 0 && src.table == nil {
				continue
			}
			cost := n/10 + 1.5
			col := s.col
			if col < 0 {
				continue
			}
			consider(access{kind: accHash, hashCol: col, eq: []evalFn{s.val}, eqAff: []record.Affinity{s.colAff},
				cost: cost, desc: fmt.Sprintf("SEARCH %s USING AUTOMATIC HASH (%s=?)", src.name, src.cols[col])})
		}
	}
	return best
}

// plan orders the joins greedily and assigns access paths and filters.
func (sc *scope) plan(conjs []*conj) *queryPlan {
	qp := &queryPlan{sc: sc}
	n := len(sc.srcs)
	hasLeft := false
	for _, s := range sc.srcs {
		if s.leftJoin {
			hasLeft = true
		}
	}
	var bound uint64
	used := make([]bool, n)
	for step := 0; step < n; step++ {
		bestI := -1
		var bestA access
		bestScore := math.Inf(1)
		for i := 0; i < n; i++ {
			if used[i] {
				continue
			}
			a := sc.bestAccess(i, bound, conjs)
			// Prefer sources that let more filters apply early.
			score := a.cost
			for _, c := range conjs {
				if c.leftOn < 0 && c.mask&(1<<uint(i)) != 0 && c.mask&^(bound|1<<uint(i)) == 0 {
					score *= 0.5
				}
			}
			if score < bestScore {
				bestI, bestA, bestScore = i, a, score
			}
			if hasLeft {
				break // LEFT JOIN: keep FROM order
			}
		}
		used[bestI] = true
		bound |= 1 << uint(bestI)
		qp.levels = append(qp.levels, &level{src: sc.srcs[bestI], srcIdx: bestI, acc: bestA, left: sc.srcs[bestI].leftJoin})
	}
	// Attach each conjunct to the earliest level where it can be evaluated.
	for _, c := range conjs {
		if c.leftOn >= 0 {
			for _, lv := range qp.levels {
				if lv.srcIdx == c.leftOn {
					lv.onFilters = append(lv.onFilters, c.fn)
				}
			}
			continue
		}
		if c.mask == 0 {
			qp.pre = append(qp.pre, c.fn)
			continue
		}
		var b uint64
		for _, lv := range qp.levels {
			b |= 1 << uint(lv.srcIdx)
			if c.mask&^b == 0 {
				lv.filters = append(lv.filters, c.fn)
				break
			}
		}
	}
	return qp
}

// Explain describes the chosen plan (for tests and the REPL).
func (qp *queryPlan) Explain() string {
	var b strings.Builder
	for i, lv := range qp.levels {
		fmt.Fprintf(&b, "%d: %s\n", i, lv.acc.desc)
	}
	return b.String()
}

// ------------------------------------------------------------ execution

func isTrue(v Value) bool {
	t, null := record.Truth(v)
	return t && !null
}

func (qp *queryPlan) execute(en *env, k func() bool) {
	for _, f := range qp.pre {
		if !isTrue(f(en)) {
			return
		}
	}
	qp.loop(en, 0, k)
}

func (qp *queryPlan) loop(en *env, i int, k func() bool) bool {
	if i == len(qp.levels) {
		return k()
	}
	lv := qp.levels[i]
	next := func() bool {
		for _, f := range lv.filters {
			if !isTrue(f(en)) {
				return true
			}
		}
		return qp.loop(en, i+1, k)
	}
	if !lv.left {
		return lv.scan(en, func() bool {
			for _, f := range lv.onFilters {
				if !isTrue(f(en)) {
					return true
				}
			}
			return next()
		})
	}
	matched := false
	if !lv.scan(en, func() bool {
		for _, f := range lv.onFilters {
			if !isTrue(f(en)) {
				return true
			}
		}
		matched = true
		return next()
	}) {
		return false
	}
	if !matched {
		s := lv.src
		for j := 0; j < s.width(); j++ {
			en.row[s.offset+j] = record.NullValue
		}
		return next()
	}
	return true
}

// load decodes a stored row into the env.
func (s *source) load(en *env, rowid int64, data []byte) {
	nv, err := record.DecodeRowInto(en.row[s.offset:s.offset+len(s.cols)], data)
	must(err)
	for j := nv; j < len(s.cols); j++ { // columns added later
		en.row[s.offset+j] = record.NullValue
	}
	if s.table.RowidCol >= 0 {
		en.row[s.offset+s.table.RowidCol] = record.IntV(rowid)
	}
	en.row[s.rowidSlot] = record.IntV(rowid)
}

func (s *source) loadRowid(en *env, rowid int64) bool {
	v, ok, err := s.table.tree.Get(record.RowidKey(rowid))
	must(err)
	if !ok {
		return false
	}
	s.load(en, rowid, v)
	return true
}

// rowidOf converts a value to an exact integer rowid if it has one.
func rowidOf(v Value) (int64, bool) {
	v = record.ApplyAffinity(v, record.AffInteger)
	if v.K == record.Int {
		return v.I, true
	}
	return 0, false
}

func (lv *level) scan(en *env, cb func() bool) bool {
	s := lv.src
	a := &lv.acc
	if s.derived != nil {
		return lv.scanDerived(en, cb)
	}
	switch a.kind {
	case accRowidEq:
		id, ok := rowidOf(a.eq[0](en))
		if !ok || !s.loadRowid(en, id) {
			return true
		}
		return cb()
	case accRowidIn:
		seen := map[int64]bool{}
		for _, f := range a.in {
			id, ok := rowidOf(f(en))
			if !ok || seen[id] {
				continue
			}
			seen[id] = true
			if s.loadRowid(en, id) && !cb() {
				return false
			}
		}
		return true
	case accRowidRange:
		start, end := int64(math.MinInt64), int64(math.MaxInt64)
		if a.lo != nil {
			v := record.ApplyAffinity(a.lo(en), record.AffNumeric)
			switch v.K {
			case record.Null:
				return true
			case record.Int:
				start = v.I
			case record.Real:
				start = int64(math.Max(math.Floor(v.F), -9.2e18))
			default: // text sorts above every number: no rowid qualifies
				return true
			}
		}
		if a.hi != nil {
			v := record.ApplyAffinity(a.hi(en), record.AffNumeric)
			switch v.K {
			case record.Null:
				return true
			case record.Int:
				end = v.I
			case record.Real:
				end = int64(math.Min(math.Ceil(v.F), 9.2e18))
			}
		}
		c := s.table.tree.Cursor()
		for ok := c.Seek(record.RowidKey(start)); ok; ok = c.Next() {
			id := record.RowidFromKey(c.Key())
			if id > end {
				break
			}
			s.load(en, id, c.Value())
			if !cb() {
				return false
			}
		}
		must(c.Err())
		return true
	case accIndex:
		prefix := make([]byte, 0, 32)
		for i, f := range a.eq {
			v := record.ApplyAffinity(f(en), a.eqAff[i])
			if v.IsNull() {
				return true
			}
			prefix = record.EncodeKey(prefix, v)
		}
		var hi *Value
		start := prefix
		if a.lo != nil || a.hi != nil {
			start = append([]byte(nil), prefix...)
			if a.lo != nil {
				v := record.ApplyAffinity(a.lo(en), a.rngAff)
				if v.IsNull() {
					return true
				}
				start = record.EncodeKey(start, v)
			} else {
				start = append(start, 0x06) // skip NULLs
			}
			if a.hi != nil {
				v := record.ApplyAffinity(a.hi(en), a.rngAff)
				if v.IsNull() {
					return true
				}
				hi = &v
			}
		}
		return lv.indexRange(en, a.idx, prefix, start, hi, cb)
	case accIndexIn:
		seen := map[string]bool{}
		for _, f := range a.in {
			v := record.ApplyAffinity(f(en), a.inAff)
			if v.IsNull() {
				continue
			}
			p := record.EncodeKey(nil, v)
			if seen[string(p)] {
				continue
			}
			seen[string(p)] = true
			if !lv.indexRange(en, a.idx, p, p, nil, cb) {
				return false
			}
		}
		return true
	case accHash:
		if lv.hash == nil {
			lv.hash = map[string][][]Value{}
			c := s.table.tree.Cursor()
			for ok := c.First(); ok; ok = c.Next() {
				s.load(en, record.RowidFromKey(c.Key()), c.Value())
				v := en.row[s.offset+a.hashCol]
				if v.IsNull() {
					continue
				}
				k := string(record.EncodeKey(nil, v))
				lv.hash[k] = append(lv.hash[k], append([]Value(nil), en.row[s.offset:s.offset+s.width()]...))
			}
			must(c.Err())
		}
		v := record.ApplyAffinity(a.eq[0](en), a.eqAff[0])
		if v.IsNull() {
			return true
		}
		for _, r := range lv.hash[string(record.EncodeKey(nil, v))] {
			copy(en.row[s.offset:], r)
			if !cb() {
				return false
			}
		}
		return true
	}
	c := s.table.tree.Cursor()
	for ok := c.First(); ok; ok = c.Next() {
		s.load(en, record.RowidFromKey(c.Key()), c.Value())
		if !cb() {
			return false
		}
	}
	must(c.Err())
	return true
}

// indexRange walks index entries starting at start whose key begins with
// prefix; if hi is set it stops once the next column exceeds hi.
func (lv *level) indexRange(en *env, ix *Index, prefix, start []byte, hi *Value, cb func() bool) bool {
	s := lv.src
	c := ix.tree.Cursor()
	var rowids []int64
	for ok := c.Seek(start); ok; ok = c.Next() {
		k := c.Key()
		if !bytes.HasPrefix(k, prefix) {
			break
		}
		if hi != nil {
			v, _ := record.DecodeKeyValue(k[len(prefix):])
			if record.Compare(v, *hi) > 0 {
				break
			}
		}
		rowids = append(rowids, record.RowidFromIndexKey(k))
	}
	must(c.Err())
	for _, id := range rowids {
		if !s.loadRowid(en, id) {
			fail("index %s points at missing rowid %d", ix.Name, id)
		}
		if !cb() {
			return false
		}
	}
	return true
}

func (lv *level) scanDerived(en *env, cb func() bool) bool {
	s := lv.src
	rows := lv.derived
	if !lv.haveRows || s.derived.correlated {
		rows = nil
		s.derived.run(en.outer, func(r []Value) bool {
			rows = append(rows, append([]Value(nil), r...))
			return true
		})
		lv.derived, lv.haveRows = rows, true
	}
	a := &lv.acc
	if a.kind == accHash {
		if lv.hash == nil {
			lv.hash = map[string][][]Value{}
			for _, r := range rows {
				v := r[a.hashCol]
				if !v.IsNull() {
					k := string(record.EncodeKey(nil, v))
					lv.hash[k] = append(lv.hash[k], r)
				}
			}
		}
		v := record.ApplyAffinity(a.eq[0](en), a.eqAff[0])
		if v.IsNull() {
			return true
		}
		rows = lv.hash[string(record.EncodeKey(nil, v))]
	}
	for _, r := range rows {
		copy(en.row[s.offset:s.offset+len(s.cols)], r)
		if !cb() {
			return false
		}
	}
	return true
}

var _ = btree.ErrKeyTooLarge
