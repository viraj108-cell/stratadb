package sql

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/viraj108-cell/stratadb/internal/record"
)

type parser struct {
	toks   []token
	i      int
	src    string
	params int
}

// Parse parses a single statement (a trailing semicolon is allowed).
func Parse(src string) (Stmt, error) {
	stmts, err := ParseAll(src)
	if err != nil {
		return nil, err
	}
	if len(stmts) != 1 {
		return nil, fmt.Errorf("expected one statement, got %d", len(stmts))
	}
	return stmts[0], nil
}

// ParseAll parses a semicolon-separated script.
func ParseAll(src string) (stmts []Stmt, err error) {
	toks, err := lex(src)
	if err != nil {
		return nil, err
	}
	p := &parser{toks: toks, src: src}
	defer func() {
		if r := recover(); r != nil {
			if pe, ok := r.(parseError); ok {
				err = pe
				return
			}
			panic(r)
		}
	}()
	for {
		for p.isOp(";") {
			p.i++
		}
		if p.peek().kind == tEOF {
			break
		}
		stmts = append(stmts, p.statement())
		if !p.isOp(";") && p.peek().kind != tEOF {
			p.fail("unexpected %q after statement", p.peek().text)
		}
	}
	return stmts, nil
}

type parseError struct{ msg string }

func (e parseError) Error() string { return e.msg }

func (p *parser) fail(f string, a ...any) {
	near := ""
	if t := p.peek(); t.kind != tEOF {
		near = fmt.Sprintf(" near %q", t.text)
	}
	panic(parseError{"syntax error" + near + ": " + fmt.Sprintf(f, a...)})
}

func (p *parser) peek() token { return p.toks[p.i] }
func (p *parser) peekAt(n int) token {
	if p.i+n < len(p.toks) {
		return p.toks[p.i+n]
	}
	return p.toks[len(p.toks)-1]
}
func (p *parser) next() token { t := p.toks[p.i]; p.i++; return t }

func (p *parser) isKw(k string) bool { t := p.peek(); return t.kind == tKeyword && t.text == k }
func (p *parser) isOp(o string) bool { t := p.peek(); return t.kind == tOp && t.text == o }

func (p *parser) acceptKw(ks ...string) bool {
	for j, k := range ks {
		t := p.peekAt(j)
		if t.kind != tKeyword || t.text != k {
			return false
		}
	}
	p.i += len(ks)
	return true
}

func (p *parser) acceptOp(o string) bool {
	if p.isOp(o) {
		p.i++
		return true
	}
	return false
}

func (p *parser) expectKw(k string) {
	if !p.acceptKw(k) {
		p.fail("expected %s", k)
	}
}

func (p *parser) expectOp(o string) {
	if !p.acceptOp(o) {
		p.fail("expected %q", o)
	}
}

// Keywords SQLite lets you use as plain identifiers.
var softKeywords = map[string]bool{"KEY": true, "TEMP": true, "TEMPORARY": true, "IGNORE": true,
	"ABORT": true, "FAIL": true, "CONFLICT": true, "REPLACE": true, "REINDEX": true, "VIEW": true,
	"TRANSACTION": true, "AUTOINCREMENT": true, "BEGIN": true, "ASC": true, "DESC": true}

func (p *parser) isIdent() bool {
	t := p.peek()
	return t.kind == tIdent || (t.kind == tKeyword && softKeywords[t.text])
}

func (p *parser) ident() string {
	if !p.isIdent() {
		p.fail("expected identifier")
	}
	return p.next().text
}

// ------------------------------------------------------------ statements

func (p *parser) statement() Stmt {
	switch {
	case p.isKw("SELECT"), p.isKw("VALUES"):
		return p.selectStmt()
	case p.isOp("("):
		return p.selectStmt()
	case p.isKw("CREATE"):
		return p.create(p.peek().pos)
	case p.isKw("INSERT"), p.isKw("REPLACE"):
		return p.insert()
	case p.isKw("UPDATE"):
		return p.update()
	case p.isKw("DELETE"):
		return p.delete()
	case p.isKw("DROP"):
		return p.drop()
	case p.acceptKw("BEGIN"):
		p.acceptKw("TRANSACTION")
		return &Begin{}
	case p.acceptKw("COMMIT"), p.acceptKw("END"):
		p.acceptKw("TRANSACTION")
		return &Commit{}
	case p.acceptKw("ROLLBACK"):
		p.acceptKw("TRANSACTION")
		return &Rollback{}
	case p.acceptKw("REINDEX"):
		r := &Reindex{}
		if p.isIdent() {
			r.Name = p.qualName()
		}
		return r
	}
	p.fail("unknown statement")
	return nil
}

func (p *parser) isWord(w string) bool {
	t := p.peek()
	return (t.kind == tIdent || t.kind == tKeyword) && strings.EqualFold(t.text, w)
}

func (p *parser) acceptWord(w string) bool {
	if p.isWord(w) {
		p.i++
		return true
	}
	return false
}

func (p *parser) create(start int) Stmt {
	p.expectKw("CREATE")
	unique := p.acceptKw("UNIQUE")
	p.acceptKw("TEMP")
	p.acceptKw("TEMPORARY")
	if !unique && p.acceptWord("TRIGGER") {
		return p.createTrigger(start)
	}
	switch {
	case p.acceptKw("TABLE"):
		return p.createTable()
	case p.acceptKw("INDEX"):
		ci := &CreateIndex{Unique: unique}
		if p.acceptKw("IF", "NOT", "EXISTS") {
			ci.IfNotExists = true
		}
		ci.Name = p.qualName()
		p.expectKw("ON")
		ci.Table = p.qualName()
		p.expectOp("(")
		for {
			c := IndexCol{Name: p.ident()}
			if p.acceptKw("COLLATE") {
				p.ident()
			}
			if p.acceptKw("DESC") {
				c.Desc = true
			} else {
				p.acceptKw("ASC")
			}
			ci.Cols = append(ci.Cols, c)
			if !p.acceptOp(",") {
				break
			}
		}
		p.expectOp(")")
		if p.acceptKw("WHERE") {
			p.fail("partial indexes are not supported")
		}
		return ci
	case p.acceptKw("VIEW"):
		cv := &CreateView{}
		if p.acceptKw("IF", "NOT", "EXISTS") {
			cv.IfNotExists = true
		}
		cv.Name = p.qualName()
		p.expectKw("AS")
		start := p.peek().pos
		cv.Select = p.selectStmt()
		cv.Text = strings.TrimSpace(p.src[start:p.peek().pos])
		return cv
	}
	p.fail("expected TABLE, INDEX or VIEW")
	return nil
}

func (p *parser) createTrigger(start int) Stmt {
	ct := &CreateTrigger{Timing: "BEFORE"}
	if p.acceptKw("IF", "NOT", "EXISTS") {
		ct.IfNotExists = true
	}
	ct.Name = p.qualName()
	switch {
	case p.acceptWord("BEFORE"):
	case p.acceptWord("AFTER"):
		ct.Timing = "AFTER"
	case p.acceptWord("INSTEAD"):
		if !p.acceptWord("OF") {
			p.fail("expected OF after INSTEAD")
		}
		ct.Timing = "INSTEAD OF"
	}
	switch {
	case p.acceptKw("INSERT"):
		ct.Event = "INSERT"
	case p.acceptKw("DELETE"):
		ct.Event = "DELETE"
	case p.acceptKw("UPDATE"):
		ct.Event = "UPDATE"
		if p.acceptWord("OF") {
			for {
				ct.Cols = append(ct.Cols, p.ident())
				if !p.acceptOp(",") {
					break
				}
			}
		}
	default:
		p.fail("expected INSERT, UPDATE or DELETE")
	}
	p.expectKw("ON")
	ct.Table = p.qualName()
	if p.acceptWord("FOR") {
		if !p.acceptWord("EACH") || !p.acceptWord("ROW") {
			p.fail("expected FOR EACH ROW")
		}
	}
	if p.acceptKw("WHEN") {
		ct.When = p.expr()
	}
	p.expectKw("BEGIN")
	for !p.isKw("END") {
		switch {
		case p.isKw("INSERT"), p.isKw("REPLACE"):
			ct.Body = append(ct.Body, p.insert())
		case p.isKw("UPDATE"):
			ct.Body = append(ct.Body, p.update())
		case p.isKw("DELETE"):
			ct.Body = append(ct.Body, p.delete())
		case p.isKw("SELECT"), p.isKw("VALUES"):
			ct.Body = append(ct.Body, p.selectStmt())
		default:
			p.fail("only INSERT, UPDATE, DELETE and SELECT are allowed in a trigger")
		}
		p.expectOp(";")
	}
	if len(ct.Body) == 0 {
		p.fail("empty trigger body")
	}
	p.expectKw("END")
	ct.Text = p.src[start : p.toks[p.i-1].pos+3]
	return ct
}

func (p *parser) qualName() string {
	n := p.ident()
	if p.acceptOp(".") { // schema.name: ignore schema
		n = p.ident()
	}
	return n
}

func (p *parser) createTable() Stmt {
	ct := &CreateTable{}
	if p.acceptKw("IF", "NOT", "EXISTS") {
		ct.IfNotExists = true
	}
	ct.Name = p.qualName()
	p.expectOp("(")
	for {
		if p.isKw("PRIMARY") || p.isKw("UNIQUE") || p.isKw("CONSTRAINT") {
			p.tableConstraint(ct)
		} else {
			ct.Cols = append(ct.Cols, p.columnDef())
		}
		if !p.acceptOp(",") {
			break
		}
	}
	p.expectOp(")")
	return ct
}

func (p *parser) tableConstraint(ct *CreateTable) {
	if p.acceptKw("PRIMARY", "KEY") {
		ct.PrimaryKey = p.nameList()
	} else if p.acceptKw("UNIQUE") {
		ct.Uniques = append(ct.Uniques, p.nameList())
	} else {
		p.fail("unsupported table constraint")
	}
	p.conflictClause()
}

func (p *parser) nameList() []string {
	p.expectOp("(")
	var out []string
	for {
		out = append(out, p.ident())
		p.acceptKw("ASC")
		p.acceptKw("DESC")
		if !p.acceptOp(",") {
			break
		}
	}
	p.expectOp(")")
	return out
}

func (p *parser) conflictClause() {
	if p.acceptKw("ON", "CONFLICT") {
		p.next()
	}
}

func (p *parser) columnDef() ColumnDef {
	cd := ColumnDef{Name: p.ident()}
	var typ []string
	for p.isIdent() && !p.isKw("ASC") && !p.isKw("DESC") {
		typ = append(typ, p.next().text)
	}
	if p.acceptOp("(") {
		depth := 1
		var b strings.Builder
		for depth > 0 {
			t := p.next()
			if t.kind == tEOF {
				p.fail("unterminated type")
			}
			if t.kind == tOp && t.text == "(" {
				depth++
			}
			if t.kind == tOp && t.text == ")" {
				depth--
				if depth == 0 {
					break
				}
			}
			b.WriteString(t.text)
		}
		typ = append(typ, "("+b.String()+")")
	}
	cd.Type = strings.Join(typ, " ")
	for {
		switch {
		case p.acceptKw("PRIMARY", "KEY"):
			cd.PrimaryKey = true
			p.acceptKw("ASC")
			p.acceptKw("DESC")
			p.conflictClause()
			p.acceptKw("AUTOINCREMENT")
		case p.acceptKw("NOT", "NULL"):
			cd.NotNull = true
			p.conflictClause()
		case p.acceptKw("NULL"):
		case p.acceptKw("UNIQUE"):
			cd.Unique = true
			p.conflictClause()
		case p.acceptKw("DEFAULT"):
			if p.acceptOp("(") {
				cd.Default = p.expr()
				p.expectOp(")")
			} else {
				cd.Default = p.unary()
			}
		case p.acceptKw("COLLATE"):
			p.ident()
		case p.acceptKw("CONSTRAINT"):
			p.ident()
		default:
			return cd
		}
	}
}

func (p *parser) insert() Stmt {
	ins := &Insert{}
	if p.acceptKw("REPLACE") {
		ins.OrWhat = "REPLACE"
	} else {
		p.expectKw("INSERT")
		if p.acceptKw("OR") {
			ins.OrWhat = p.next().text
		}
	}
	p.expectKw("INTO")
	ins.Table = p.qualName()
	if p.acceptOp("(") {
		for {
			ins.Cols = append(ins.Cols, p.ident())
			if !p.acceptOp(",") {
				break
			}
		}
		p.expectOp(")")
	}
	if p.acceptKw("VALUES") {
		for {
			p.expectOp("(")
			ins.Rows = append(ins.Rows, p.exprList())
			p.expectOp(")")
			if !p.acceptOp(",") {
				break
			}
		}
	} else if p.acceptKw("DEFAULT", "VALUES") {
		ins.Rows = [][]Expr{{}}
	} else {
		ins.Select = p.selectStmt()
	}
	return ins
}

func (p *parser) update() Stmt {
	p.expectKw("UPDATE")
	if p.acceptKw("OR") {
		p.next()
	}
	u := &Update{Table: p.qualName()}
	p.expectKw("SET")
	for {
		col := p.ident()
		p.expectOp("=")
		u.Set = append(u.Set, Assignment{Col: col, Expr: p.expr()})
		if !p.acceptOp(",") {
			break
		}
	}
	if p.acceptKw("WHERE") {
		u.Where = p.expr()
	}
	return u
}

func (p *parser) delete() Stmt {
	p.expectKw("DELETE")
	p.expectKw("FROM")
	d := &Delete{Table: p.qualName()}
	if p.acceptKw("WHERE") {
		d.Where = p.expr()
	}
	return d
}

func (p *parser) drop() Stmt {
	p.expectKw("DROP")
	d := &Drop{}
	switch {
	case p.acceptKw("TABLE"):
		d.What = "TABLE"
	case p.acceptKw("INDEX"):
		d.What = "INDEX"
	case p.acceptKw("VIEW"):
		d.What = "VIEW"
	case p.acceptWord("TRIGGER"):
		d.What = "TRIGGER"
	default:
		p.fail("expected TABLE, INDEX, VIEW or TRIGGER")
	}
	if p.acceptKw("IF", "EXISTS") {
		d.IfExists = true
	}
	d.Name = p.qualName()
	return d
}

// ------------------------------------------------------------ SELECT

func (p *parser) selectStmt() *Select {
	s := &Select{Core: p.selectCore()}
	for {
		var op string
		switch {
		case p.acceptKw("UNION", "ALL"):
			op = "UNION ALL"
		case p.acceptKw("UNION"):
			op = "UNION"
		case p.acceptKw("INTERSECT"):
			op = "INTERSECT"
		case p.acceptKw("EXCEPT"):
			op = "EXCEPT"
		}
		if op == "" {
			break
		}
		s.Compound = append(s.Compound, CompoundPart{Op: op, Core: p.selectCore()})
	}
	if p.acceptKw("ORDER", "BY") {
		s.OrderBy = p.orderTerms()
	}
	if p.acceptKw("LIMIT") {
		s.Limit = p.expr()
		if p.acceptKw("OFFSET") {
			s.Offset = p.expr()
		} else if p.acceptOp(",") {
			s.Offset, s.Limit = s.Limit, p.expr()
		}
	}
	return s
}

func (p *parser) orderTerms() []OrderTerm {
	var out []OrderTerm
	for {
		t := OrderTerm{Expr: p.expr()}
		if p.acceptKw("DESC") {
			t.Desc = true
		} else {
			p.acceptKw("ASC")
		}
		out = append(out, t)
		if !p.acceptOp(",") {
			return out
		}
	}
}

func (p *parser) selectCore() *SelectCore {
	if p.isOp("(") {
		// parenthesised select in a compound: not standard SQLite but harmless
		p.fail("unexpected '('")
	}
	c := &SelectCore{}
	if p.acceptKw("VALUES") {
		for {
			p.expectOp("(")
			c.Values = append(c.Values, p.exprList())
			p.expectOp(")")
			if !p.acceptOp(",") {
				break
			}
		}
		return c
	}
	p.expectKw("SELECT")
	if p.acceptKw("DISTINCT") {
		c.Distinct = true
	} else {
		p.acceptKw("ALL")
	}
	for {
		c.Cols = append(c.Cols, p.resultCol())
		if !p.acceptOp(",") {
			break
		}
	}
	if p.acceptKw("FROM") {
		c.From = p.fromClause()
	}
	if p.acceptKw("WHERE") {
		c.Where = p.expr()
	}
	if p.acceptKw("GROUP", "BY") {
		c.GroupBy = p.exprList()
		if p.acceptKw("HAVING") {
			c.Having = p.expr()
		}
	} else if p.acceptKw("HAVING") {
		c.Having = p.expr()
	}
	return c
}

func (p *parser) resultCol() ResultCol {
	if p.acceptOp("*") {
		return ResultCol{Star: true}
	}
	if p.isIdent() && p.peekAt(1).kind == tOp && p.peekAt(1).text == "." &&
		p.peekAt(2).kind == tOp && p.peekAt(2).text == "*" {
		t := p.ident()
		p.i += 2
		return ResultCol{TableStar: t}
	}
	rc := ResultCol{Expr: p.expr()}
	if p.acceptKw("AS") {
		if p.peek().kind == tString {
			rc.Alias = p.next().text
		} else {
			rc.Alias = p.ident()
		}
	} else if p.isIdent() {
		rc.Alias = p.ident()
	} else if p.peek().kind == tString {
		rc.Alias = p.next().text
	}
	return rc
}

func (p *parser) fromClause() []FromItem {
	var items []FromItem
	items = append(items, p.fromItems("")...)
	for {
		var op string
		natural := false
		switch {
		case p.acceptOp(","):
			op = ","
		default:
			if p.acceptKw("NATURAL") {
				natural = true
			}
			switch {
			case p.acceptKw("LEFT"):
				p.acceptKw("OUTER")
				p.expectKw("JOIN")
				op = "LEFT"
			case p.acceptKw("INNER", "JOIN"):
				op = "INNER"
			case p.acceptKw("CROSS", "JOIN"):
				op = "CROSS"
			case p.acceptKw("JOIN"):
				op = "INNER"
			}
		}
		if op == "" {
			if natural {
				p.fail("expected JOIN")
			}
			return items
		}
		jop := op
		if op == "," {
			jop = ""
		}
		group := p.fromItems(jop)
		it := &group[0]
		it.Natural = natural
		if op != "," {
			if p.acceptKw("ON") {
				on := p.expr()
				if len(group) > 1 {
					// ON for a parenthesised group applies once all of it is joined
					last := &group[len(group)-1]
					if last.On != nil {
						on = &Binary{Op: "AND", L: last.On, R: on}
					}
					last.On = on
				} else {
					it.On = on
				}
			} else if p.acceptKw("USING") {
				it.Using = p.nameList()
			}
		}
		items = append(items, group...)
	}
}

// fromItems parses one FROM item, flattening a parenthesised join group
// such as "( a CROSS JOIN b )" into its members. That is only valid for
// inner joins, which is all the planner reorders anyway.
func (p *parser) fromItems(op string) []FromItem {
	if p.isOp("(") && !(p.peekAt(1).kind == tKeyword && (p.peekAt(1).text == "SELECT" || p.peekAt(1).text == "VALUES")) {
		p.next()
		group := p.fromClause()
		p.expectOp(")")
		for _, g := range group {
			if g.JoinOp == "LEFT" && op == "LEFT" {
				p.fail("nested LEFT JOIN groups are not supported")
			}
		}
		if op == "LEFT" && len(group) > 1 {
			p.fail("LEFT JOIN to a parenthesised join group is not supported")
		}
		group[0].JoinOp = op
		return group
	}
	return []FromItem{p.fromItem(op)}
}

func (p *parser) fromItem(op string) FromItem {
	it := FromItem{JoinOp: op}
	if p.acceptOp("(") {
		if p.isKw("SELECT") || p.isKw("VALUES") {
			it.Subquery = p.selectStmt()
			p.expectOp(")")
		} else {
			p.fail("parenthesised joins are not supported")
		}
	} else {
		it.Table = p.qualName()
	}
	if p.acceptKw("AS") {
		it.Alias = p.ident()
	} else if p.isIdent() && !strings.EqualFold(p.peek().text, "INDEXED") {
		it.Alias = p.ident()
	}
	// Index hints are accepted and ignored: the planner chooses for itself.
	if t := p.peek(); t.kind == tIdent && strings.EqualFold(t.text, "INDEXED") {
		p.next()
		p.expectKw("BY")
		p.ident()
	} else if p.isKw("NOT") && strings.EqualFold(p.peekAt(1).text, "INDEXED") {
		p.i += 2
	}
	return it
}

// ------------------------------------------------------------ expressions
//
// Precedence, lowest first: OR, AND, NOT, equality-like (= == != <> IS IN
// LIKE GLOB BETWEEN ISNULL NOTNULL), comparison (< <= > >=), bitwise
// (& | << >>), additive, multiplicative, concatenation (||), unary, COLLATE.

func (p *parser) exprList() []Expr {
	var out []Expr
	if p.isOp(")") {
		return out
	}
	for {
		out = append(out, p.expr())
		if !p.acceptOp(",") {
			return out
		}
	}
}

func (p *parser) expr() Expr { return p.orExpr() }

func (p *parser) orExpr() Expr {
	l := p.andExpr()
	for p.acceptKw("OR") {
		l = &Binary{Op: "OR", L: l, R: p.andExpr()}
	}
	return l
}

func (p *parser) andExpr() Expr {
	l := p.notExpr()
	for p.acceptKw("AND") {
		l = &Binary{Op: "AND", L: l, R: p.notExpr()}
	}
	return l
}

func (p *parser) notExpr() Expr {
	if p.acceptKw("NOT") {
		return &Unary{Op: "NOT", X: p.notExpr()}
	}
	return p.equality()
}

func (p *parser) equality() Expr {
	l := p.comparison()
	for {
		switch {
		case p.isOp("=") || p.isOp("=="):
			p.next()
			l = &Binary{Op: "=", L: l, R: p.comparison()}
		case p.isOp("!=") || p.isOp("<>"):
			p.next()
			l = &Binary{Op: "!=", L: l, R: p.comparison()}
		case p.isKw("IS"):
			p.next()
			if p.acceptKw("NOT") {
				l = &Binary{Op: "ISNOT", L: l, R: p.comparison()}
			} else {
				l = &Binary{Op: "IS", L: l, R: p.comparison()}
			}
		case p.acceptKw("ISNULL"):
			l = &IsNull{X: l}
		case p.acceptKw("NOTNULL"):
			l = &IsNull{X: l, Not: true}
		case p.isKw("NOT") && p.peekAt(1).kind == tKeyword && p.peekAt(1).text == "NULL":
			p.i += 2
			l = &IsNull{X: l, Not: true}
		default:
			not := false
			save := p.i
			if p.acceptKw("NOT") {
				not = true
			}
			switch {
			case p.acceptKw("IN"):
				l = p.inRest(l, not)
			case p.acceptKw("BETWEEN"):
				lo := p.comparison()
				p.expectKw("AND")
				hi := p.comparison()
				l = &Between{X: l, Lo: lo, Hi: hi, Not: not}
			case p.acceptKw("LIKE"):
				lk := &Like{X: l, Pattern: p.comparison(), Not: not}
				if p.acceptKw("ESCAPE") {
					lk.Escape = p.comparison()
				}
				l = lk
			case p.acceptKw("GLOB"):
				l = &Like{X: l, Pattern: p.comparison(), Not: not, Glob: true}
			default:
				p.i = save
				return l
			}
		}
	}
}

func (p *parser) inRest(l Expr, not bool) Expr {
	in := &InList{X: l, Not: not}
	if p.acceptOp("(") {
		if p.isKw("SELECT") || p.isKw("VALUES") {
			in.Sub = p.selectStmt()
		} else {
			in.List = p.exprList()
		}
		p.expectOp(")")
		return in
	}
	// IN table-name
	name := p.qualName()
	in.Sub = &Select{Core: &SelectCore{Cols: []ResultCol{{Star: true}}, From: []FromItem{{Table: name}}}}
	return in
}

func (p *parser) comparison() Expr {
	l := p.bitwise()
	for {
		t := p.peek()
		if t.kind == tOp && (t.text == "<" || t.text == "<=" || t.text == ">" || t.text == ">=") {
			p.next()
			l = &Binary{Op: t.text, L: l, R: p.bitwise()}
			continue
		}
		return l
	}
}

func (p *parser) bitwise() Expr {
	l := p.additive()
	for {
		t := p.peek()
		if t.kind == tOp && (t.text == "&" || t.text == "|" || t.text == "<<" || t.text == ">>") {
			p.next()
			l = &Binary{Op: t.text, L: l, R: p.additive()}
			continue
		}
		return l
	}
}

func (p *parser) additive() Expr {
	l := p.multiplicative()
	for {
		t := p.peek()
		if t.kind == tOp && (t.text == "+" || t.text == "-") {
			p.next()
			l = &Binary{Op: t.text, L: l, R: p.multiplicative()}
			continue
		}
		return l
	}
}

func (p *parser) multiplicative() Expr {
	l := p.concat()
	for {
		t := p.peek()
		if t.kind == tOp && (t.text == "*" || t.text == "/" || t.text == "%") {
			p.next()
			l = &Binary{Op: t.text, L: l, R: p.concat()}
			continue
		}
		return l
	}
}

func (p *parser) concat() Expr {
	l := p.unary()
	for p.acceptOp("||") {
		l = &Binary{Op: "||", L: l, R: p.unary()}
	}
	return l
}

func (p *parser) unary() Expr {
	t := p.peek()
	if t.kind == tOp && (t.text == "-" || t.text == "+" || t.text == "~") {
		p.next()
		return &Unary{Op: t.text, X: p.unary()}
	}
	x := p.primary()
	for p.acceptKw("COLLATE") {
		x = &Collate{X: x, Name: p.ident()}
	}
	return x
}

func (p *parser) primary() Expr {
	t := p.peek()
	switch t.kind {
	case tNumber:
		p.next()
		return &Literal{V: parseNumber(t.text)}
	case tString:
		p.next()
		return &Literal{V: record.TextV(t.text)}
	case tBlob:
		p.next()
		b := make([]byte, len(t.text)/2)
		for k := range b {
			v, _ := strconv.ParseUint(t.text[2*k:2*k+2], 16, 8)
			b[k] = byte(v)
		}
		return &Literal{V: record.Value{K: record.Blob, S: string(b)}}
	case tParam:
		p.next()
		p.params++
		return &Param{N: p.params}
	case tOp:
		if t.text == "(" {
			p.next()
			if p.isKw("SELECT") || p.isKw("VALUES") {
				s := p.selectStmt()
				p.expectOp(")")
				return &Subquery{Sub: s}
			}
			e := p.expr()
			if p.isOp(",") {
				p.fail("row values are not supported")
			}
			p.expectOp(")")
			return e
		}
	case tKeyword:
		switch t.text {
		case "NULL":
			p.next()
			return &Literal{V: record.NullValue}
		case "CASE":
			return p.caseExpr()
		case "CAST":
			p.next()
			p.expectOp("(")
			x := p.expr()
			p.expectKw("AS")
			var typ []string
			for p.isIdent() {
				typ = append(typ, p.next().text)
			}
			if p.acceptOp("(") {
				for !p.acceptOp(")") {
					p.next()
				}
			}
			p.expectOp(")")
			return &Cast{X: x, Type: strings.Join(typ, " ")}
		case "EXISTS":
			p.next()
			p.expectOp("(")
			s := p.selectStmt()
			p.expectOp(")")
			return &Exists{Sub: s}
		case "NOT":
			if p.peekAt(1).kind == tKeyword && p.peekAt(1).text == "EXISTS" {
				p.i += 2
				p.expectOp("(")
				s := p.selectStmt()
				p.expectOp(")")
				return &Exists{Sub: s, Not: true}
			}
		}
	}
	if t.kind == tIdent && strings.EqualFold(t.text, "RAISE") && p.peekAt(1).kind == tOp && p.peekAt(1).text == "(" {
		p.i += 2
		r := &Raise{Action: strings.ToUpper(p.next().text)}
		switch r.Action {
		case "IGNORE":
		case "ROLLBACK", "ABORT", "FAIL":
			p.expectOp(",")
			if p.peek().kind != tString {
				p.fail("RAISE needs an error message")
			}
			r.Msg = p.next().text
		default:
			p.fail("RAISE needs IGNORE, ROLLBACK, ABORT or FAIL")
		}
		p.expectOp(")")
		return r
	}
	if p.isIdent() || (t.kind == tKeyword && (t.text == "REPLACE" || t.text == "LIKE" || t.text == "GLOB") &&
		p.peekAt(1).kind == tOp && p.peekAt(1).text == "(") {
		name := p.next().text
		if p.acceptOp("(") {
			fc := &FuncCall{Name: strings.ToLower(name)}
			if p.acceptOp("*") {
				fc.Star = true
			} else {
				if p.acceptKw("DISTINCT") {
					fc.Distinct = true
				} else {
					p.acceptKw("ALL")
				}
				fc.Args = p.exprList()
			}
			p.expectOp(")")
			return fc
		}
		if p.acceptOp(".") {
			col := p.ident()
			if p.acceptOp(".") { // schema.table.col
				return &ColumnRef{Table: col, Name: p.ident()}
			}
			return &ColumnRef{Table: name, Name: col}
		}
		return &ColumnRef{Name: name}
	}
	p.fail("expected expression")
	return nil
}

func (p *parser) caseExpr() Expr {
	p.expectKw("CASE")
	c := &Case{}
	if !p.isKw("WHEN") {
		c.Operand = p.expr()
	}
	for p.acceptKw("WHEN") {
		w := When{Cond: p.expr()}
		p.expectKw("THEN")
		w.Then = p.expr()
		c.Whens = append(c.Whens, w)
	}
	if len(c.Whens) == 0 {
		p.fail("CASE needs WHEN")
	}
	if p.acceptKw("ELSE") {
		c.Else = p.expr()
	}
	p.expectKw("END")
	return c
}

func parseNumber(s string) record.Value {
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		u, err := strconv.ParseUint(s[2:], 16, 64)
		if err == nil {
			return record.IntV(int64(u))
		}
	}
	if !strings.ContainsAny(s, ".eE") {
		if i, err := strconv.ParseInt(s, 10, 64); err == nil {
			return record.IntV(i)
		}
	}
	f, _ := strconv.ParseFloat(s, 64)
	return record.RealV(f)
}
