package engine

import (
	"fmt"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/viraj108-cell/stratadb/internal/record"
	"github.com/viraj108-cell/stratadb/internal/sql"
)

var aggNames = map[string]bool{"count": true, "sum": true, "total": true, "avg": true,
	"min": true, "max": true, "group_concat": true}

func isAggCall(f *sql.FuncCall) bool {
	if !aggNames[f.Name] {
		return false
	}
	if (f.Name == "min" || f.Name == "max") && len(f.Args) != 1 {
		return false
	}
	return true
}

// hasAggregate reports whether x contains an aggregate call at this query
// level (subqueries are their own level).
func hasAggregate(x sql.Expr) bool {
	found := false
	walkExpr(x, func(e sql.Expr) bool {
		if f, ok := e.(*sql.FuncCall); ok && isAggCall(f) {
			found = true
		}
		return !found
	})
	return found
}

// walkExpr visits x and its children, not descending into subqueries.
func walkExpr(x sql.Expr, f func(sql.Expr) bool) {
	if x == nil || !f(x) {
		return
	}
	switch e := x.(type) {
	case *sql.Unary:
		walkExpr(e.X, f)
	case *sql.Binary:
		walkExpr(e.L, f)
		walkExpr(e.R, f)
	case *sql.Between:
		walkExpr(e.X, f)
		walkExpr(e.Lo, f)
		walkExpr(e.Hi, f)
	case *sql.InList:
		walkExpr(e.X, f)
		for _, i := range e.List {
			walkExpr(i, f)
		}
	case *sql.IsNull:
		walkExpr(e.X, f)
	case *sql.Like:
		walkExpr(e.X, f)
		walkExpr(e.Pattern, f)
		walkExpr(e.Escape, f)
	case *sql.Case:
		walkExpr(e.Operand, f)
		for _, w := range e.Whens {
			walkExpr(w.Cond, f)
			walkExpr(w.Then, f)
		}
		walkExpr(e.Else, f)
	case *sql.Cast:
		walkExpr(e.X, f)
	case *sql.Collate:
		walkExpr(e.X, f)
	case *sql.FuncCall:
		for _, a := range e.Args {
			walkExpr(a, f)
		}
	}
}

func (sc *scope) compileFunc(f *sql.FuncCall) evalFn {
	if isAggCall(f) {
		if sc.agg == nil || !sc.allowAgg {
			fail("misuse of aggregate function %s()", f.Name)
		}
		call := &aggCall{name: f.Name, star: f.Star, distinct: f.Distinct}
		if f.Star && f.Name != "count" {
			fail("wrong number of arguments to function %s()", f.Name)
		}
		// arguments are evaluated per input row, where aggregates are illegal
		sc.allowAgg = false
		for _, a := range f.Args {
			call.args = append(call.args, sc.compile(a))
		}
		sc.allowAgg = true
		if !f.Star {
			want := 1
			if f.Name == "group_concat" && len(f.Args) == 2 && !f.Distinct {
				want = 2
			}
			if len(f.Args) != want {
				fail("wrong number of arguments to function %s()", f.Name)
			}
		}
		idx := len(sc.agg.calls)
		sc.agg.calls = append(sc.agg.calls, call)
		return func(en *env) Value { return en.aggs[idx] }
	}
	args := make([]evalFn, len(f.Args))
	for i, a := range f.Args {
		args[i] = sc.compile(a)
	}
	nargs := func(lo, hi int) {
		if len(args) < lo || (hi >= 0 && len(args) > hi) {
			fail("wrong number of arguments to function %s()", f.Name)
		}
	}
	switch f.Name {
	case "abs":
		nargs(1, 1)
		return func(en *env) Value {
			v := args[0](en)
			switch v.K {
			case record.Null:
				return v
			case record.Int:
				if v.I == math.MinInt64 {
					fail("integer overflow")
				}
				if v.I < 0 {
					return record.IntV(-v.I)
				}
				return v
			case record.Real:
				return record.RealV(math.Abs(v.F))
			}
			n := record.ToNumeric(v)
			if n.K == record.Int {
				if n.I < 0 {
					n.I = -n.I
				}
				return record.RealV(float64(n.I))
			}
			return record.RealV(math.Abs(n.F))
		}
	case "coalesce", "ifnull":
		if f.Name == "ifnull" {
			nargs(2, 2)
		} else {
			nargs(2, -1)
		}
		return func(en *env) Value {
			for _, a := range args {
				if v := a(en); !v.IsNull() {
					return v
				}
			}
			return record.NullValue
		}
	case "nullif":
		nargs(2, 2)
		return func(en *env) Value {
			a, b := args[0](en), args[1](en)
			if !a.IsNull() && !b.IsNull() && record.Compare(a, b) == 0 {
				return record.NullValue
			}
			return a
		}
	case "iif":
		nargs(3, 3)
		return func(en *env) Value {
			if t, null := record.Truth(args[0](en)); t && !null {
				return args[1](en)
			}
			return args[2](en)
		}
	case "min", "max":
		nargs(2, -1)
		wantMax := f.Name == "max"
		return func(en *env) Value {
			best := args[0](en)
			if best.IsNull() {
				return best
			}
			for _, a := range args[1:] {
				v := a(en)
				if v.IsNull() {
					return v
				}
				c := record.Compare(v, best)
				if (wantMax && c > 0) || (!wantMax && c < 0) {
					best = v
				}
			}
			return best
		}
	case "length":
		nargs(1, 1)
		return func(en *env) Value {
			v := args[0](en)
			switch v.K {
			case record.Null:
				return v
			case record.Blob:
				return record.IntV(int64(len(v.S)))
			}
			return record.IntV(int64(utf8.RuneCountInString(v.String())))
		}
	case "lower", "upper":
		nargs(1, 1)
		up := f.Name == "upper"
		return func(en *env) Value {
			v := args[0](en)
			if v.IsNull() {
				return v
			}
			if up {
				return record.TextV(strings.ToUpper(v.String()))
			}
			return record.TextV(strings.ToLower(v.String()))
		}
	case "typeof":
		nargs(1, 1)
		return func(en *env) Value {
			switch args[0](en).K {
			case record.Null:
				return record.TextV("null")
			case record.Int:
				return record.TextV("integer")
			case record.Real:
				return record.TextV("real")
			case record.Text:
				return record.TextV("text")
			}
			return record.TextV("blob")
		}
	case "substr", "substring":
		nargs(2, 3)
		return func(en *env) Value {
			v := args[0](en)
			if v.IsNull() {
				return v
			}
			s := []rune(v.String())
			st := args[1](en)
			if st.IsNull() {
				return record.NullValue
			}
			start := record.ToInt(st)
			n := int64(len(s)) + 1
			if len(args) == 3 {
				l := args[2](en)
				if l.IsNull() {
					return record.NullValue
				}
				n = record.ToInt(l)
			}
			if start < 0 {
				start = int64(len(s)) + start + 1
			} else if start == 0 {
				start = 1
				if len(args) == 3 {
					n--
				}
			}
			if n < 0 {
				start += n
				n = -n
			}
			b := start - 1
			e := b + n
			if b < 0 {
				b = 0
			}
			if e > int64(len(s)) {
				e = int64(len(s))
			}
			if b >= e {
				return record.TextV("")
			}
			return record.TextV(string(s[b:e]))
		}
	case "instr":
		nargs(2, 2)
		return func(en *env) Value {
			a, b := args[0](en), args[1](en)
			if a.IsNull() || b.IsNull() {
				return record.NullValue
			}
			i := strings.Index(a.String(), b.String())
			if i < 0 {
				return record.IntV(0)
			}
			return record.IntV(int64(utf8.RuneCountInString(a.String()[:i]) + 1))
		}
	case "replace":
		nargs(3, 3)
		return func(en *env) Value {
			a, b, c := args[0](en), args[1](en), args[2](en)
			if a.IsNull() || b.IsNull() || c.IsNull() {
				return record.NullValue
			}
			if b.String() == "" {
				return record.TextV(a.String())
			}
			return record.TextV(strings.ReplaceAll(a.String(), b.String(), c.String()))
		}
	case "trim", "ltrim", "rtrim":
		nargs(1, 2)
		name := f.Name
		return func(en *env) Value {
			v := args[0](en)
			if v.IsNull() {
				return v
			}
			cut := " "
			if len(args) == 2 {
				c := args[1](en)
				if c.IsNull() {
					return record.NullValue
				}
				cut = c.String()
			}
			s := v.String()
			switch name {
			case "ltrim":
				s = strings.TrimLeft(s, cut)
			case "rtrim":
				s = strings.TrimRight(s, cut)
			default:
				s = strings.Trim(s, cut)
			}
			return record.TextV(s)
		}
	case "round":
		nargs(1, 2)
		return func(en *env) Value {
			v := args[0](en)
			if v.IsNull() {
				return v
			}
			d := int64(0)
			if len(args) == 2 {
				dv := args[1](en)
				if dv.IsNull() {
					return record.NullValue
				}
				d = record.ToInt(dv)
			}
			if d < 0 {
				d = 0
			}
			x := record.ToFloat(v)
			p := math.Pow(10, float64(d))
			r := math.Round(x*p) / p
			if math.IsInf(x*p, 0) {
				r = x
			}
			return record.RealV(r)
		}
	case "hex":
		nargs(1, 1)
		return func(en *env) Value {
			v := args[0](en)
			if v.IsNull() {
				return record.TextV("")
			}
			return record.TextV(strings.ToUpper(fmt.Sprintf("%x", v.String())))
		}
	case "quote":
		nargs(1, 1)
		return func(en *env) Value {
			v := args[0](en)
			switch v.K {
			case record.Null:
				return record.TextV("NULL")
			case record.Text:
				return record.TextV("'" + strings.ReplaceAll(v.S, "'", "''") + "'")
			case record.Blob:
				return record.TextV(fmt.Sprintf("X'%X'", v.S))
			}
			return record.TextV(v.String())
		}
	case "sign":
		nargs(1, 1)
		return func(en *env) Value {
			v := args[0](en)
			if v.IsNull() {
				return v
			}
			x := record.ToFloat(v)
			switch {
			case x > 0:
				return record.IntV(1)
			case x < 0:
				return record.IntV(-1)
			}
			return record.IntV(0)
		}
	}
	fail("no such function: %s", f.Name)
	return nil
}

// ------------------------------------------------------------ aggregates

type aggState struct {
	count    int64
	isum     int64
	fsum     float64
	isReal   bool
	overflow bool
	best     Value
	have     bool
	sb       strings.Builder
	sep      string
	seen     map[string]bool
}

func (c *aggCall) step(st *aggState, en *env) {
	if c.star {
		st.count++
		return
	}
	v := c.args[0](en)
	if c.name == "group_concat" && len(c.args) == 2 {
		s := c.args[1](en)
		if !s.IsNull() {
			st.sep = s.String()
		} else {
			st.sep = ""
		}
	}
	if v.IsNull() {
		return
	}
	if c.distinct {
		if st.seen == nil {
			st.seen = map[string]bool{}
		}
		k := string(record.EncodeKey(nil, v))
		if st.seen[k] {
			return
		}
		st.seen[k] = true
	}
	switch c.name {
	case "count":
		st.count++
	case "sum", "total", "avg":
		st.count++
		n := record.ToNumeric(v)
		if n.K == record.Int && !st.isReal {
			s := st.isum + n.I
			if (st.isum >= 0) == (n.I >= 0) && (s >= 0) != (st.isum >= 0) {
				st.overflow = true
			}
			st.isum = s
		} else {
			st.isReal = true
		}
		st.fsum += record.ToFloat(n)
	case "min", "max":
		if !st.have {
			st.best, st.have = v, true
			return
		}
		cmp := record.Compare(v, st.best)
		if (c.name == "min" && cmp < 0) || (c.name == "max" && cmp > 0) {
			st.best = v
		}
	case "group_concat":
		if st.have {
			if len(c.args) == 2 {
				st.sb.WriteString(st.sep)
			} else {
				st.sb.WriteString(",")
			}
		}
		st.have = true
		st.sb.WriteString(v.String())
	}
}

func (c *aggCall) final(st *aggState) Value {
	switch c.name {
	case "count":
		return record.IntV(st.count)
	case "sum":
		if st.count == 0 {
			return record.NullValue
		}
		if !st.isReal {
			if st.overflow {
				fail("integer overflow")
			}
			return record.IntV(st.isum)
		}
		return record.RealV(st.fsum)
	case "total":
		return record.RealV(st.fsum)
	case "avg":
		if st.count == 0 {
			return record.NullValue
		}
		return record.RealV(st.fsum / float64(st.count))
	case "min", "max":
		if !st.have {
			return record.NullValue
		}
		return st.best
	case "group_concat":
		if !st.have {
			return record.NullValue
		}
		return record.TextV(st.sb.String())
	}
	return record.NullValue
}
