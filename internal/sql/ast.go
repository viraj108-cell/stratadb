// Package sql contains the lexer, AST and recursive-descent parser.
package sql

import "github.com/viraj108-cell/stratadb/internal/record"

type Stmt interface{ stmt() }

type ColumnDef struct {
	Name       string
	Type       string
	PrimaryKey bool
	NotNull    bool
	Unique     bool
	Default    Expr
}

type CreateTable struct {
	Name        string
	IfNotExists bool
	Cols        []ColumnDef
	PrimaryKey  []string // table-level PRIMARY KEY(...)
	Uniques     [][]string
}

type IndexCol struct {
	Name string
	Desc bool
}

type CreateIndex struct {
	Name        string
	Table       string
	Unique      bool
	IfNotExists bool
	Cols        []IndexCol
}

type CreateView struct {
	Name        string
	IfNotExists bool
	Select      *Select
	Text        string // original SELECT text
}

// SQLText renders the statement for storage in the schema.
func (c *CreateView) SQLText() string { return "CREATE VIEW \"" + c.Name + "\" AS " + c.Text }

type Drop struct {
	What     string // TABLE, INDEX, VIEW
	Name     string
	IfExists bool
}

type Insert struct {
	Table  string
	Cols   []string
	Rows   [][]Expr // VALUES
	Select *Select  // or INSERT ... SELECT
	OrWhat string   // REPLACE / IGNORE
}

type Update struct {
	Table string
	Set   []Assignment
	Where Expr
}

type Assignment struct {
	Col  string
	Expr Expr
}

type Delete struct {
	Table string
	Where Expr
}

type Begin struct{}
type Commit struct{}
type Rollback struct{}
type Noop struct{}

// CreateTrigger is CREATE TRIGGER ... BEGIN ... END.
type CreateTrigger struct {
	Name        string
	IfNotExists bool
	Timing      string   // BEFORE, AFTER, INSTEAD OF
	Event       string   // INSERT, UPDATE, DELETE
	Cols        []string // UPDATE OF cols
	Table       string
	When        Expr
	Body        []Stmt
	Text        string // original statement text
}

// Reindex rebuilds one index, every index of a table, or all indexes.
type Reindex struct{ Name string }

// Select is a full SELECT statement including compound parts.
type Select struct {
	Core     *SelectCore
	Compound []CompoundPart
	OrderBy  []OrderTerm
	Limit    Expr
	Offset   Expr
}

type CompoundPart struct {
	Op   string // UNION, UNION ALL, INTERSECT, EXCEPT
	Core *SelectCore
}

type SelectCore struct {
	Distinct bool
	Cols     []ResultCol
	From     []FromItem
	Where    Expr
	GroupBy  []Expr
	Having   Expr
	Values   [][]Expr // VALUES (...) used as a select core
}

type ResultCol struct {
	Star      bool
	TableStar string // t.*
	Expr      Expr
	Alias     string
}

// FromItem is one entry of the FROM clause. JoinOp describes how it joins to
// the items before it ("" for the first or for a comma).
type FromItem struct {
	Table    string
	Subquery *Select
	Alias    string
	JoinOp   string // "", "INNER", "LEFT", "CROSS"
	On       Expr
	Using    []string
	Natural  bool
}

type OrderTerm struct {
	Expr Expr
	Desc bool
}

func (*CreateTable) stmt()   {}
func (*CreateIndex) stmt()   {}
func (*CreateView) stmt()    {}
func (*Drop) stmt()          {}
func (*Insert) stmt()        {}
func (*Update) stmt()        {}
func (*Delete) stmt()        {}
func (*Select) stmt()        {}
func (*Begin) stmt()         {}
func (*Commit) stmt()        {}
func (*Rollback) stmt()      {}
func (*Noop) stmt()          {}
func (*CreateTrigger) stmt() {}
func (*Reindex) stmt()       {}

// ------------------------------------------------------------ expressions

type Expr interface{ expr() }

type Literal struct{ V record.Value }

type ColumnRef struct {
	Table string
	Name  string
}

type Unary struct {
	Op string // "-", "+", "NOT", "~"
	X  Expr
}

type Binary struct {
	Op   string // + - * / % || = != < <= > >= AND OR IS ISNOT & | << >>
	L, R Expr
}

type Between struct {
	X, Lo, Hi Expr
	Not       bool
}

type InList struct {
	X    Expr
	List []Expr
	Sub  *Select
	Not  bool
}

type IsNull struct {
	X   Expr
	Not bool
}

type Like struct {
	X, Pattern, Escape Expr
	Not                bool
	Glob               bool
}

type Exists struct {
	Sub *Select
	Not bool
}

type Subquery struct{ Sub *Select }

type Case struct {
	Operand Expr
	Whens   []When
	Else    Expr
}

type When struct{ Cond, Then Expr }

type Cast struct {
	X    Expr
	Type string
}

type FuncCall struct {
	Name     string // lower-case
	Args     []Expr
	Star     bool
	Distinct bool
}

type Collate struct {
	X    Expr
	Name string
}

type Param struct{ N int }

// Raise is RAISE(IGNORE | ROLLBACK, msg | ABORT, msg | FAIL, msg).
type Raise struct {
	Action string
	Msg    string
}

func (*Literal) expr()   {}
func (*ColumnRef) expr() {}
func (*Unary) expr()     {}
func (*Binary) expr()    {}
func (*Between) expr()   {}
func (*InList) expr()    {}
func (*IsNull) expr()    {}
func (*Like) expr()      {}
func (*Exists) expr()    {}
func (*Subquery) expr()  {}
func (*Case) expr()      {}
func (*Cast) expr()      {}
func (*FuncCall) expr()  {}
func (*Collate) expr()   {}
func (*Param) expr()     {}
func (*Raise) expr()     {}
