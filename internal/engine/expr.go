package engine

import (
	"math"
	"strings"

	"github.com/viraj108-cell/stratadb/internal/record"
	"github.com/viraj108-cell/stratadb/internal/sql"
)

// env is the runtime context an expression is evaluated in.
type env struct {
	row   []Value // combined row of the current query level
	aggs  []Value // finished aggregate values for the current group
	outer *env
}

type evalFn func(e *env) Value

// source is one FROM item as seen by name resolution.
type source struct {
	name      string // lower-case alias or table name
	cols      []string
	affs      []record.Affinity
	offset    int
	rowidSlot int // offset of hidden rowid, -1 if none
	table     *Table
	// qualifiedOnly: NEW/OLD in a trigger body must be written new.x / old.x
	qualifiedOnly bool
	derived       *compiledSelect
	leftJoin      bool
}

func (s *source) width() int {
	w := len(s.cols)
	if s.rowidSlot >= 0 {
		w++
	}
	return w
}

// scope is one query level for name resolution.
type scope struct {
	db         *DB
	srcs       []*source
	parent     *scope
	width      int
	used       uint64 // sources referenced since last reset
	correlated bool   // something inside referenced an enclosing scope
	agg        *aggCtx
	allowAgg   bool
}

type aggCall struct {
	name     string
	args     []evalFn
	star     bool
	distinct bool
}

type aggCtx struct{ calls []*aggCall }

func (sc *scope) addSource(s *source) {
	s.offset = sc.width
	if s.table != nil {
		s.rowidSlot = sc.width + len(s.cols)
	} else {
		s.rowidSlot = -1
	}
	sc.width += s.width()
	sc.srcs = append(sc.srcs, s)
}

func isRowidName(n string) bool {
	n = strings.ToLower(n)
	return n == "rowid" || n == "oid" || n == "_rowid_"
}

// resolve finds a column: returns depth (0 = this scope), absolute offset,
// source index within that scope, column index (-1 = rowid) and affinity.
func (sc *scope) resolve(ref *sql.ColumnRef) (depth, off, srcIdx, col int, aff record.Affinity) {
	tbl := strings.ToLower(ref.Table)
	for s, d := sc, 0; s != nil; s, d = s.parent, d+1 {
		found := false
		for si, src := range s.srcs {
			if tbl != "" && src.name != tbl {
				continue
			}
			if tbl == "" && src.qualifiedOnly {
				continue
			}
			for ci, cn := range src.cols {
				if strings.EqualFold(cn, ref.Name) {
					if found {
						fail("ambiguous column name: %s", ref.Name)
					}
					found = true
					depth, srcIdx, col, aff = d, si, ci, src.affs[ci]
					off = src.offset + ci
					if src.table != nil && src.table.RowidCol == ci {
						col = -1
					}
				}
			}
			if !found && src.rowidSlot >= 0 && isRowidName(ref.Name) {
				found = true
				depth, srcIdx, col, aff = d, si, -1, record.AffInteger
				off = src.rowidSlot
			}
		}
		if found {
			s.used |= 1 << uint(srcIdx)
			for x := sc; x != s; x = x.parent {
				x.correlated = true
			}
			return
		}
	}
	if tbl != "" {
		fail("no such column: %s.%s", ref.Table, ref.Name)
	}
	fail("no such column: %s", ref.Name)
	return
}

// exprAff returns the affinity an expression carries for comparisons.
// Only column references and CASTs have one; everything else is "none".
func (sc *scope) exprAff(x sql.Expr) record.Affinity {
	switch e := x.(type) {
	case *sql.ColumnRef:
		saveUsed, saveCorr := sc.saveState()
		_, _, _, _, aff := sc.resolve(e)
		sc.restoreState(saveUsed, saveCorr)
		return aff
	case *sql.Cast:
		return record.AffinityOf(e.Type)
	case *sql.Collate:
		return sc.exprAff(e.X)
	case *sql.Unary:
		if e.Op == "+" {
			return sc.exprAff(e.X)
		}
	}
	return record.AffBlob
}

func (sc *scope) saveState() ([]uint64, []bool) {
	var u []uint64
	var c []bool
	for s := sc; s != nil; s = s.parent {
		u = append(u, s.used)
		c = append(c, s.correlated)
	}
	return u, c
}

func (sc *scope) restoreState(u []uint64, c []bool) {
	i := 0
	for s := sc; s != nil; s = s.parent {
		s.used, s.correlated = u[i], c[i]
		i++
	}
}

func isNumAff(a record.Affinity) bool {
	return a == record.AffInteger || a == record.AffReal || a == record.AffNumeric
}

// cmpConv returns converters applied to the left and right operand before a
// comparison, following SQLite's affinity rules.
func cmpConv(la, ra record.Affinity) (func(Value) Value, func(Value) Value) {
	id := func(v Value) Value { return v }
	num := func(v Value) Value { return record.ApplyAffinity(v, record.AffNumeric) }
	txt := func(v Value) Value { return record.ApplyAffinity(v, record.AffText) }
	switch {
	case isNumAff(la) && !isNumAff(ra):
		return id, num
	case isNumAff(ra) && !isNumAff(la):
		return num, id
	case la == record.AffText && ra == record.AffBlob:
		return id, txt
	case ra == record.AffText && la == record.AffBlob:
		return txt, id
	}
	return id, id
}

// ------------------------------------------------------------ compilation

func walkOuter(e *env, depth int) *env {
	for ; depth > 0; depth-- {
		e = e.outer
	}
	return e
}

func (sc *scope) compile(x sql.Expr) evalFn {
	switch e := x.(type) {
	case *sql.Literal:
		v := e.V
		return func(*env) Value { return v }
	case *sql.ColumnRef:
		depth, off, _, _, _ := sc.resolve(e)
		if depth == 0 {
			return func(en *env) Value { return en.row[off] }
		}
		return func(en *env) Value { return walkOuter(en, depth).row[off] }
	case *sql.Param:
		fail("parameters are not supported")
	case *sql.Raise:
		return sc.compileRaise(e)
	case *sql.Collate:
		return sc.compile(e.X)
	case *sql.Unary:
		return sc.compileUnary(e)
	case *sql.Binary:
		return sc.compileBinary(e)
	case *sql.Between:
		x := sc.compile(e.X)
		lo, hi := sc.compile(e.Lo), sc.compile(e.Hi)
		xa := sc.exprAff(e.X)
		lx, lr := cmpConv(xa, sc.exprAff(e.Lo))
		hx, hr := cmpConv(xa, sc.exprAff(e.Hi))
		not := e.Not
		return func(en *env) Value {
			v := x(en)
			a := cmpOp(">=", lx(v), lr(lo(en)))
			b := cmpOp("<=", hx(v), hr(hi(en)))
			r := and3(a, b)
			if not {
				return not3(r)
			}
			return r
		}
	case *sql.IsNull:
		x := sc.compile(e.X)
		not := e.Not
		return func(en *env) Value { return record.BoolV(x(en).IsNull() != not) }
	case *sql.InList:
		return sc.compileIn(e)
	case *sql.Like:
		return sc.compileLike(e)
	case *sql.Exists:
		sub := sc.compileSubquery(e.Sub)
		not := e.Not
		cached := -1
		return func(en *env) Value {
			if !sub.correlated && cached >= 0 {
				return record.BoolV((cached == 1) != not)
			}
			found := false
			sub.run(en, func([]Value) bool { found = true; return false })
			if found {
				cached = 1
			} else {
				cached = 0
			}
			return record.BoolV(found != not)
		}
	case *sql.Subquery:
		sub := sc.compileSubquery(e.Sub)
		var cache *Value
		return func(en *env) Value {
			if !sub.correlated && cache != nil {
				return *cache
			}
			v := record.NullValue
			sub.run(en, func(r []Value) bool { v = r[0]; return false })
			cache = &v
			return v
		}
	case *sql.Case:
		return sc.compileCase(e)
	case *sql.Cast:
		x := sc.compile(e.X)
		aff := record.AffinityOf(e.Type)
		typ := strings.ToUpper(e.Type)
		return func(en *env) Value { return castValue(x(en), aff, typ) }
	case *sql.FuncCall:
		return sc.compileFunc(e)
	}
	fail("unsupported expression %T", x)
	return nil
}

func (sc *scope) compileSubquery(s *sql.Select) *compiledSelect {
	sub := sc.db.compileSelect(s, sc)
	if len(sub.cols) != 1 && s.Core != nil {
		// EXISTS may have any number of columns; scalar/IN are checked by callers
	}
	return sub
}

func castValue(v Value, aff record.Affinity, typ string) Value {
	if v.IsNull() {
		return v
	}
	switch aff {
	case record.AffInteger:
		return record.IntV(record.ToInt(v))
	case record.AffReal:
		return record.RealV(record.ToFloat(v))
	case record.AffText:
		return record.TextV(v.String())
	case record.AffNumeric:
		n := record.ToNumeric(v)
		if n.K == record.Real && n.F == math.Trunc(n.F) && math.Abs(n.F) < 9e18 {
			return record.IntV(int64(n.F))
		}
		return n
	default:
		if typ == "" || strings.Contains(typ, "BLOB") {
			if v.K == record.Text || v.K == record.Blob {
				return Value{K: record.Blob, S: v.S}
			}
			return Value{K: record.Blob, S: v.String()}
		}
		return v
	}
}

func not3(v Value) Value {
	t, null := record.Truth(v)
	if null {
		return record.NullValue
	}
	return record.BoolV(!t)
}

func and3(a, b Value) Value {
	at, an := record.Truth(a)
	bt, bn := record.Truth(b)
	if (!an && !at) || (!bn && !bt) {
		return record.IntV(0)
	}
	if an || bn {
		return record.NullValue
	}
	return record.IntV(1)
}

func (sc *scope) compileUnary(e *sql.Unary) evalFn {
	x := sc.compile(e.X)
	switch e.Op {
	case "NOT":
		return func(en *env) Value { return not3(x(en)) }
	case "+":
		return x
	case "-":
		return func(en *env) Value {
			v := record.ToNumeric(x(en))
			switch v.K {
			case record.Int:
				if v.I == math.MinInt64 {
					return record.RealV(-float64(v.I))
				}
				return record.IntV(-v.I)
			case record.Real:
				return record.RealV(-v.F)
			}
			return v
		}
	case "~":
		return func(en *env) Value {
			v := x(en)
			if v.IsNull() {
				return v
			}
			return record.IntV(^record.ToInt(v))
		}
	}
	fail("unknown unary operator %s", e.Op)
	return nil
}

func cmpOp(op string, a, b Value) Value {
	if a.IsNull() || b.IsNull() {
		return record.NullValue
	}
	c := record.Compare(a, b)
	var r bool
	switch op {
	case "=":
		r = c == 0
	case "!=":
		r = c != 0
	case "<":
		r = c < 0
	case "<=":
		r = c <= 0
	case ">":
		r = c > 0
	case ">=":
		r = c >= 0
	}
	return record.BoolV(r)
}

func (sc *scope) compileBinary(e *sql.Binary) evalFn {
	switch e.Op {
	case "AND":
		l, r := sc.compile(e.L), sc.compile(e.R)
		return func(en *env) Value {
			a := l(en)
			if t, null := record.Truth(a); !null && !t {
				return record.IntV(0)
			}
			return and3(a, r(en))
		}
	case "OR":
		l, r := sc.compile(e.L), sc.compile(e.R)
		return func(en *env) Value {
			a := l(en)
			at, an := record.Truth(a)
			if !an && at {
				return record.IntV(1)
			}
			b := r(en)
			bt, bn := record.Truth(b)
			if !bn && bt {
				return record.IntV(1)
			}
			if an || bn {
				return record.NullValue
			}
			return record.IntV(0)
		}
	case "=", "!=", "<", "<=", ">", ">=":
		l, r := sc.compile(e.L), sc.compile(e.R)
		lc, rc := cmpConv(sc.exprAff(e.L), sc.exprAff(e.R))
		op := e.Op
		return func(en *env) Value { return cmpOp(op, lc(l(en)), rc(r(en))) }
	case "IS", "ISNOT":
		l, r := sc.compile(e.L), sc.compile(e.R)
		lc, rc := cmpConv(sc.exprAff(e.L), sc.exprAff(e.R))
		want := e.Op == "IS"
		return func(en *env) Value {
			a, b := lc(l(en)), rc(r(en))
			var eq bool
			switch {
			case a.IsNull() && b.IsNull():
				eq = true
			case a.IsNull() || b.IsNull():
				eq = false
			default:
				eq = record.Compare(a, b) == 0
			}
			return record.BoolV(eq == want)
		}
	case "||":
		l, r := sc.compile(e.L), sc.compile(e.R)
		return func(en *env) Value {
			a, b := l(en), r(en)
			if a.IsNull() || b.IsNull() {
				return record.NullValue
			}
			return record.TextV(a.String() + b.String())
		}
	case "+", "-", "*", "/", "%":
		l, r := sc.compile(e.L), sc.compile(e.R)
		op := e.Op[0]
		return func(en *env) Value { return arith(op, l(en), r(en)) }
	case "&", "|", "<<", ">>":
		l, r := sc.compile(e.L), sc.compile(e.R)
		op := e.Op
		return func(en *env) Value {
			a, b := l(en), r(en)
			if a.IsNull() || b.IsNull() {
				return record.NullValue
			}
			x, y := record.ToInt(a), record.ToInt(b)
			switch op {
			case "&":
				return record.IntV(x & y)
			case "|":
				return record.IntV(x | y)
			case "<<":
				return record.IntV(shift(x, y))
			default:
				return record.IntV(shift(x, -y))
			}
		}
	}
	fail("unknown operator %s", e.Op)
	return nil
}

func shift(x, n int64) int64 {
	switch {
	case n >= 64:
		return 0
	case n <= -64:
		if x < 0 {
			return -1
		}
		return 0
	case n >= 0:
		return x << uint(n)
	default:
		return x >> uint(-n)
	}
}

func arith(op byte, a, b Value) Value {
	if a.IsNull() || b.IsNull() {
		return record.NullValue
	}
	a, b = record.ToNumeric(a), record.ToNumeric(b)
	if a.K == record.Int && b.K == record.Int {
		x, y := a.I, b.I
		switch op {
		case '+':
			s := x + y
			if (x >= 0) == (y >= 0) && (s >= 0) != (x >= 0) {
				return record.RealV(float64(x) + float64(y))
			}
			return record.IntV(s)
		case '-':
			s := x - y
			if (x >= 0) != (y >= 0) && (s >= 0) != (x >= 0) {
				return record.RealV(float64(x) - float64(y))
			}
			return record.IntV(s)
		case '*':
			if x != 0 && y != 0 {
				p := x * y
				if p/y != x || (x == -1 && y == math.MinInt64) || (y == -1 && x == math.MinInt64) {
					return record.RealV(float64(x) * float64(y))
				}
				return record.IntV(p)
			}
			return record.IntV(0)
		case '/':
			if y == 0 {
				return record.NullValue
			}
			if x == math.MinInt64 && y == -1 {
				return record.RealV(-float64(x))
			}
			return record.IntV(x / y)
		case '%':
			if y == 0 {
				return record.NullValue
			}
			if y == -1 {
				return record.IntV(0)
			}
			return record.IntV(x % y)
		}
	}
	x, y := record.ToFloat(a), record.ToFloat(b)
	switch op {
	case '+':
		return record.RealV(x + y)
	case '-':
		return record.RealV(x - y)
	case '*':
		return record.RealV(x * y)
	case '/':
		if y == 0 {
			return record.NullValue
		}
		return record.RealV(x / y)
	default:
		xi, yi := record.ToInt(a), record.ToInt(b)
		if yi == 0 {
			return record.NullValue
		}
		if yi == -1 {
			return record.RealV(0)
		}
		return record.RealV(float64(xi % yi))
	}
}

func (sc *scope) compileCase(e *sql.Case) evalFn {
	type arm struct{ cond, then evalFn }
	var arms []arm
	for _, w := range e.Whens {
		arms = append(arms, arm{sc.compile(w.Cond), sc.compile(w.Then)})
	}
	var els evalFn
	if e.Else != nil {
		els = sc.compile(e.Else)
	}
	if e.Operand == nil {
		return func(en *env) Value {
			for _, a := range arms {
				if t, null := record.Truth(a.cond(en)); t && !null {
					return a.then(en)
				}
			}
			if els != nil {
				return els(en)
			}
			return record.NullValue
		}
	}
	op := sc.compile(e.Operand)
	opAff := sc.exprAff(e.Operand)
	var convs [][2]func(Value) Value
	for _, w := range e.Whens {
		l, r := cmpConv(opAff, sc.exprAff(w.Cond))
		convs = append(convs, [2]func(Value) Value{l, r})
	}
	return func(en *env) Value {
		v := op(en)
		if !v.IsNull() {
			for i, a := range arms {
				w := a.cond(en)
				if !w.IsNull() && record.Compare(convs[i][0](v), convs[i][1](w)) == 0 {
					return a.then(en)
				}
			}
		}
		if els != nil {
			return els(en)
		}
		return record.NullValue
	}
}

// ------------------------------------------------------------ IN

func (sc *scope) compileIn(e *sql.InList) evalFn {
	x := sc.compile(e.X)
	xa := sc.exprAff(e.X)
	not := e.Not
	finish := func(found, sawNull bool, v Value, empty bool) Value {
		var r Value
		switch {
		case empty: // x IN () is false even when x is NULL
			r = record.IntV(0)
		case v.IsNull():
			r = record.NullValue
		case found:
			r = record.IntV(1)
		case sawNull:
			r = record.NullValue
		default:
			r = record.IntV(0)
		}
		if not {
			return not3(r)
		}
		return r
	}
	if e.Sub == nil {
		if len(e.List) == 0 {
			return func(en *env) Value { return record.BoolV(not) }
		}
		items := make([]evalFn, len(e.List))
		convs := make([][2]func(Value) Value, len(e.List))
		constant := true
		for i, it := range e.List {
			items[i] = sc.compile(it)
			l, r := cmpConv(xa, sc.exprAff(it))
			convs[i] = [2]func(Value) Value{l, r}
			if _, ok := it.(*sql.Literal); !ok {
				constant = false
			}
		}
		if constant {
			// Literal lists: precompute a hash set (literals have no affinity,
			// so only the left operand's affinity applies to them).
			set := map[string]bool{}
			sawNull := false
			for i := range items {
				v := convs[i][1](items[i](nil))
				if v.IsNull() {
					sawNull = true
					continue
				}
				set[string(record.EncodeKey(nil, v))] = true
			}
			lconv := convs[0][0]
			return func(en *env) Value {
				v := lconv(x(en))
				if v.IsNull() {
					return finish(false, false, v, false)
				}
				return finish(set[string(record.EncodeKey(nil, v))], sawNull, v, false)
			}
		}
		return func(en *env) Value {
			v := x(en)
			if v.IsNull() {
				return finish(false, false, v, false)
			}
			found, sawNull := false, false
			for i, it := range items {
				w := it(en)
				if w.IsNull() {
					sawNull = true
					continue
				}
				if record.Compare(convs[i][0](v), convs[i][1](w)) == 0 {
					found = true
					break
				}
			}
			return finish(found, sawNull, v, false)
		}
	}
	sub := sc.compileSubquery(e.Sub)
	if len(sub.cols) != 1 {
		fail("sub-select returns %d columns - expected 1", len(sub.cols))
	}
	lc, rc := cmpConv(xa, sub.affs[0])
	var set map[string]bool
	var sawNull bool
	build := func(en *env) {
		set = map[string]bool{}
		sawNull = false
		sub.run(en, func(r []Value) bool {
			w := rc(r[0])
			if w.IsNull() {
				sawNull = true
			} else {
				set[string(record.EncodeKey(nil, w))] = true
			}
			return true
		})
	}
	return func(en *env) Value {
		if set == nil || sub.correlated {
			build(en)
		}
		empty := len(set) == 0 && !sawNull
		v := lc(x(en))
		if v.IsNull() {
			return finish(false, false, v, empty)
		}
		return finish(set[string(record.EncodeKey(nil, v))], sawNull, v, empty)
	}
}

// ------------------------------------------------------------ LIKE / GLOB

func (sc *scope) compileLike(e *sql.Like) evalFn {
	x, pat := sc.compile(e.X), sc.compile(e.Pattern)
	var esc evalFn
	if e.Escape != nil {
		esc = sc.compile(e.Escape)
	}
	glob, not := e.Glob, e.Not
	return func(en *env) Value {
		v, p := x(en), pat(en)
		if v.IsNull() || p.IsNull() {
			return record.NullValue
		}
		var escCh rune = -1
		if esc != nil {
			ev := esc(en)
			if ev.IsNull() {
				return record.NullValue
			}
			r := []rune(ev.String())
			if len(r) != 1 {
				fail("ESCAPE expression must be a single character")
			}
			escCh = r[0]
		}
		var m bool
		if glob {
			m = globMatch([]rune(p.String()), []rune(v.String()))
		} else {
			m = likeMatch([]rune(p.String()), []rune(v.String()), escCh)
		}
		return record.BoolV(m != not)
	}
}

func lowerASCII(r rune) rune {
	if r >= 'A' && r <= 'Z' {
		return r + 32
	}
	return r
}

func likeMatch(p, s []rune, esc rune) bool {
	for len(p) > 0 {
		c := p[0]
		switch {
		case c == esc && len(p) > 1:
			if len(s) == 0 || lowerASCII(s[0]) != lowerASCII(p[1]) {
				return false
			}
			p, s = p[2:], s[1:]
		case c == '%':
			for len(p) > 0 && p[0] == '%' {
				p = p[1:]
			}
			if len(p) == 0 {
				return true
			}
			for i := 0; i <= len(s); i++ {
				if likeMatch(p, s[i:], esc) {
					return true
				}
			}
			return false
		case c == '_':
			if len(s) == 0 {
				return false
			}
			p, s = p[1:], s[1:]
		default:
			if len(s) == 0 || lowerASCII(s[0]) != lowerASCII(c) {
				return false
			}
			p, s = p[1:], s[1:]
		}
	}
	return len(s) == 0
}

func globMatch(p, s []rune) bool {
	for len(p) > 0 {
		switch p[0] {
		case '*':
			for len(p) > 0 && p[0] == '*' {
				p = p[1:]
			}
			if len(p) == 0 {
				return true
			}
			for i := 0; i <= len(s); i++ {
				if globMatch(p, s[i:]) {
					return true
				}
			}
			return false
		case '?':
			if len(s) == 0 {
				return false
			}
			p, s = p[1:], s[1:]
		case '[':
			if len(s) == 0 {
				return false
			}
			end := 1
			if end < len(p) && p[end] == '^' {
				end++
			}
			if end < len(p) && p[end] == ']' {
				end++
			}
			for end < len(p) && p[end] != ']' {
				end++
			}
			if end >= len(p) {
				return false
			}
			set := p[1:end]
			neg := len(set) > 0 && set[0] == '^'
			if neg {
				set = set[1:]
			}
			hit := false
			for i := 0; i < len(set); i++ {
				if i+2 < len(set) && set[i+1] == '-' {
					if s[0] >= set[i] && s[0] <= set[i+2] {
						hit = true
					}
					i += 2
				} else if set[i] == s[0] {
					hit = true
				}
			}
			if hit == neg {
				return false
			}
			p, s = p[end+1:], s[1:]
		default:
			if len(s) == 0 || s[0] != p[0] {
				return false
			}
			p, s = p[1:], s[1:]
		}
	}
	return len(s) == 0
}

// canResolve reports whether ref names a column visible from sc.
func (sc *scope) canResolve(ref *sql.ColumnRef) (ok bool) {
	u, c := sc.saveState()
	defer func() {
		sc.restoreState(u, c)
		if r := recover(); r != nil {
			if _, isErr := r.(*Error); !isErr {
				panic(r)
			}
			ok = false
		}
	}()
	sc.resolve(ref)
	return true
}
