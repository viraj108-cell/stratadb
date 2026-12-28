package engine

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/viraj108-cell/stratadb/internal/pager"
	"github.com/viraj108-cell/stratadb/internal/sql"
)

func open(t *testing.T) (*DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "t.db")
	db, err := Open(path, pager.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return db, path
}

func rows(t *testing.T, db *DB, q string) string {
	t.Helper()
	res, err := db.Exec(q)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	var out []string
	for _, r := range res.Rows {
		var vs []string
		for _, v := range r {
			vs = append(vs, v.String())
		}
		out = append(out, strings.Join(vs, ","))
	}
	return strings.Join(out, ";")
}

func TestBasicsAndPersistence(t *testing.T) {
	db, path := open(t)
	if _, err := db.Exec(`CREATE TABLE t(id INTEGER PRIMARY KEY, name TEXT UNIQUE, score INTEGER);
		CREATE INDEX t_score ON t(score);
		INSERT INTO t(name, score) VALUES ('a', 10), ('b', 20), ('c', 20), ('d', NULL);`); err != nil {
		t.Fatal(err)
	}
	if got := rows(t, db, "SELECT name FROM t WHERE score = 20 ORDER BY name"); got != "b;c" {
		t.Fatalf("got %q", got)
	}
	if _, err := db.Exec("INSERT INTO t(name, score) VALUES ('a', 1)"); err == nil {
		t.Fatal("expected UNIQUE violation")
	}
	if got := rows(t, db, "SELECT count(*), sum(score), avg(score) FROM t"); got != "4,50,16.6666666666667" {
		t.Fatalf("got %q", got)
	}
	db.Close()
	db2, err := Open(path, pager.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	if got := rows(t, db2, "SELECT id, name FROM t WHERE id >= 3 ORDER BY id"); got != "3,c;4,d" {
		t.Fatalf("after reopen got %q", got)
	}
	if err := db2.CheckIntegrity(); err != nil {
		t.Fatal(err)
	}
}

func TestTransactions(t *testing.T) {
	db, _ := open(t)
	defer db.Close()
	db.Exec("CREATE TABLE t(x INTEGER)")
	db.Exec("BEGIN")
	db.Exec("INSERT INTO t VALUES (1)")
	db.Exec("ROLLBACK")
	if got := rows(t, db, "SELECT count(*) FROM t"); got != "0" {
		t.Fatalf("rollback kept rows: %s", got)
	}
	// A failing statement inside a transaction undoes only itself.
	db.Exec("CREATE UNIQUE INDEX tx ON t(x)")
	db.Exec("BEGIN")
	db.Exec("INSERT INTO t VALUES (1)")
	if _, err := db.Exec("INSERT INTO t VALUES (2), (1)"); err == nil {
		t.Fatal("expected constraint error")
	}
	db.Exec("COMMIT")
	if got := rows(t, db, "SELECT x FROM t ORDER BY x"); got != "1" {
		t.Fatalf("statement rollback wrong: %s", got)
	}
}

func TestSemantics(t *testing.T) {
	db, _ := open(t)
	defer db.Close()
	db.Exec(`CREATE TABLE a(x INTEGER, y TEXT); INSERT INTO a VALUES (1,'one'),(2,'two'),(NULL,'none');
		CREATE TABLE b(x INTEGER, z INTEGER); INSERT INTO b VALUES (1,100),(3,300);`)
	cases := []struct{ q, want string }{
		{"SELECT 7/2, 7.0/2, 7%3, 1/0", "3,3.5,1,NULL"},
		{"SELECT NULL IN (SELECT x FROM b WHERE 0), 1 IN (1, NULL), 2 IN (1, NULL)", "0,1,NULL"},
		{"SELECT y FROM a WHERE x IS NULL", "none"},
		{"SELECT a.y, b.z FROM a LEFT JOIN b ON a.x = b.x ORDER BY a.y", "none,NULL;one,100;two,NULL"},
		{"SELECT x FROM a UNION SELECT x FROM b ORDER BY 1", "NULL;1;2;3"},
		{"SELECT x FROM a INTERSECT SELECT x FROM b", "1"},
		{"SELECT x FROM a EXCEPT SELECT x FROM b ORDER BY x", "NULL;2"},
		{"SELECT count(*) FROM a WHERE EXISTS (SELECT 1 FROM b WHERE b.x = a.x)", "1"},
		{"SELECT (SELECT max(z) FROM b WHERE b.x <= a.x) FROM a WHERE x = 2", "100"},
		{"SELECT CASE WHEN x > 1 THEN 'big' WHEN x = 1 THEN 'one' ELSE 'null' END FROM a ORDER BY x", "null;one;big"},
		{"SELECT y FROM a WHERE y LIKE 'T%' ORDER BY y", "two"},
		{"SELECT x, count(*) FROM (SELECT x FROM a UNION ALL SELECT x FROM b) GROUP BY x HAVING count(*) > 1", "1,2"},
		{"SELECT '10' = 10, '10' < 9, x = '1' FROM a WHERE x = 1", "0,0,1"},
	}
	for _, c := range cases {
		if got := rows(t, db, c.q); got != c.want {
			t.Errorf("%s\n got  %q\n want %q", c.q, got, c.want)
		}
	}
}

func TestPlannerUsesIndexes(t *testing.T) {
	db, _ := open(t)
	defer db.Close()
	db.Exec(`CREATE TABLE big(id INTEGER PRIMARY KEY, k INTEGER, v TEXT); CREATE INDEX big_k ON big(k);
		CREATE TABLE small(id INTEGER PRIMARY KEY, k INTEGER)`)
	db.Exec("BEGIN")
	for i := 0; i < 2000; i++ {
		db.Exec("INSERT INTO big(k, v) VALUES (" + itoa(i%500) + ", 'x')")
	}
	for i := 0; i < 5; i++ {
		db.Exec("INSERT INTO small(k) VALUES (" + itoa(i) + ")")
	}
	db.Exec("COMMIT")
	cases := map[string][]string{
		"SELECT * FROM big WHERE id = 5":                                   {"USING ROWID (=)"},
		"SELECT * FROM big WHERE k = 7":                                    {"USING INDEX big_k (1 eq)"},
		"SELECT * FROM big WHERE k BETWEEN 3 AND 9":                        {"USING INDEX big_k (0 eq + range)"},
		"SELECT * FROM big WHERE k IN (1,2,3)":                             {"USING INDEX big_k (IN)"},
		"SELECT * FROM small, big WHERE big.k = small.k":                   {"SCAN small", "USING INDEX big_k (1 eq)"},
		"SELECT * FROM big, small WHERE big.v = 'x' AND small.id = big.id": {"0: SCAN small", "1: SEARCH big USING ROWID (=)"},
	}
	for q, want := range cases {
		plan := explain(t, db, q)
		for _, w := range want {
			if !strings.Contains(plan, w) {
				t.Errorf("%s\nplan:\n%s\nmissing %q", q, plan, w)
			}
		}
	}
}

func explain(t *testing.T, db *DB, q string) string {
	st, err := sql.Parse(q)
	if err != nil {
		t.Fatal(err)
	}
	s := st.(*sql.Select)
	sc := &scope{db: db}
	db.buildSources(sc, s.Core.From, nil)
	var conjs []*conj
	for _, x := range splitAnd(s.Core.Where, nil) {
		sc.used = 0
		fn := sc.compile(x)
		conjs = append(conjs, &conj{x: x, fn: fn, mask: sc.used, leftOn: -1, sargs: sc.sargsFor(x)})
	}
	return sc.plan(conjs).Explain()
}

func itoa(i int) string { return strconv.Itoa(i) }

func TestTriggersPersist(t *testing.T) {
	db, path := open(t)
	if _, err := db.Exec(`CREATE TABLE t(x INTEGER); CREATE TABLE log(m TEXT);
		CREATE TRIGGER t1 AFTER INSERT ON t BEGIN INSERT INTO log VALUES ('one ' || new.x); END;
		CREATE TRIGGER t2 AFTER INSERT ON t BEGIN INSERT INTO log VALUES ('two ' || new.x); END;`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db2, err := Open(path, pager.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	if _, err := db2.Exec("INSERT INTO t VALUES (5)"); err != nil {
		t.Fatal(err)
	}
	// newest trigger fires first, and the order survives a reopen
	if got := rows(t, db2, "SELECT m FROM log ORDER BY rowid"); got != "two 5;one 5" {
		t.Fatalf("got %q", got)
	}
}
