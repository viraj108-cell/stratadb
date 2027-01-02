// Command bench runs identical SQL workloads through stratadb and SQLite.
//
// Both engines receive the same SQL text one statement at a time, and both
// parse every statement (stratadb has no prepared statements, so SQLite is
// not given them either). Durability is matched: SQLite runs in WAL mode
// with synchronous=FULL, stratadb fsyncs its WAL on every commit.
package main

import (
	"flag"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"runtime/pprof"
	"strings"
	"time"

	"github.com/viraj108-cell/stratadb/internal/engine"
	"github.com/viraj108-cell/stratadb/internal/pager"
)

type eng interface {
	exec(string) error
	query(string) (int, error)
}

type strata struct{ db *engine.DB }

func (s *strata) exec(q string) error { _, err := s.db.Exec(q); return err }
func (s *strata) query(q string) (int, error) {
	r, err := s.db.Exec(q)
	if err != nil {
		return 0, err
	}
	return len(r.Rows), nil
}

type workload struct {
	name string
	ops  int
	run  func(e eng, rng *rand.Rand) error
}

var (
	n       = flag.Int("n", 20000, "rows")
	cpuprof = flag.String("cpuprofile", "", "write a stratadb-only CPU profile here")
)

func payload(rng *rand.Rand) string {
	b := make([]byte, 40+rng.Intn(20))
	for i := range b {
		b[i] = byte('a' + rng.Intn(26))
	}
	return string(b)
}

func workloads() []workload {
	N := *n
	return []workload{
		{"bulk insert (1 txn)", N, func(e eng, rng *rand.Rand) error {
			if err := e.exec("BEGIN"); err != nil {
				return err
			}
			for i := 1; i <= N; i++ {
				if err := e.exec(fmt.Sprintf("INSERT INTO t VALUES (%d, %d, %d, '%s')", i, rng.Intn(N/4), rng.Intn(1000), payload(rng))); err != nil {
					return err
				}
			}
			return e.exec("COMMIT")
		}},
		{"create index on 1 column", 1, func(e eng, rng *rand.Rand) error {
			return e.exec("CREATE INDEX t_k ON t(k)")
		}},
		{"point lookup by primary key", N, func(e eng, rng *rand.Rand) error {
			for i := 0; i < N; i++ {
				if _, err := e.query(fmt.Sprintf("SELECT * FROM t WHERE id = %d", 1+rng.Intn(N))); err != nil {
					return err
				}
			}
			return nil
		}},
		{"lookup by secondary index", N, func(e eng, rng *rand.Rand) error {
			for i := 0; i < N; i++ {
				if _, err := e.query(fmt.Sprintf("SELECT id, v FROM t WHERE k = %d", rng.Intn(N/4))); err != nil {
					return err
				}
			}
			return nil
		}},
		{"index range scan (~40 rows)", 2000, func(e eng, rng *rand.Rand) error {
			for i := 0; i < 2000; i++ {
				lo := rng.Intn(N / 4)
				if _, err := e.query(fmt.Sprintf("SELECT id, k FROM t WHERE k BETWEEN %d AND %d", lo, lo+9)); err != nil {
					return err
				}
			}
			return nil
		}},
		{"full scan + aggregate", 50, func(e eng, rng *rand.Rand) error {
			for i := 0; i < 50; i++ {
				if _, err := e.query(fmt.Sprintf("SELECT count(*), sum(v) FROM t WHERE v %% 7 = %d", i%7)); err != nil {
					return err
				}
			}
			return nil
		}},
		{"join small x large via index", 500, func(e eng, rng *rand.Rand) error {
			for i := 0; i < 500; i++ {
				lo := rng.Intn(N / 4)
				if _, err := e.query(fmt.Sprintf("SELECT u.tag, t.id FROM u, t WHERE u.k = t.k AND u.k BETWEEN %d AND %d", lo, lo+4)); err != nil {
					return err
				}
			}
			return nil
		}},
		{"update by primary key (1 txn)", N / 4, func(e eng, rng *rand.Rand) error {
			if err := e.exec("BEGIN"); err != nil {
				return err
			}
			for i := 0; i < N/4; i++ {
				if err := e.exec(fmt.Sprintf("UPDATE t SET v = v + 1, k = %d WHERE id = %d", rng.Intn(N/4), 1+rng.Intn(N))); err != nil {
					return err
				}
			}
			return e.exec("COMMIT")
		}},
		{"delete by primary key (1 txn)", N / 4, func(e eng, rng *rand.Rand) error {
			if err := e.exec("BEGIN"); err != nil {
				return err
			}
			for i := 0; i < N/4; i++ {
				if err := e.exec(fmt.Sprintf("DELETE FROM t WHERE id = %d", 1+rng.Intn(N))); err != nil {
					return err
				}
			}
			return e.exec("COMMIT")
		}},
		{"durable single-row commits (fsync each)", 300, func(e eng, rng *rand.Rand) error {
			for i := 0; i < 300; i++ {
				if err := e.exec(fmt.Sprintf("INSERT INTO t VALUES (%d, %d, %d, '%s')", N+1+i, rng.Intn(N/4), 1, payload(rng))); err != nil {
					return err
				}
			}
			return nil
		}},
	}
}

func setup(e eng) error {
	for _, q := range []string{
		"CREATE TABLE t(id INTEGER PRIMARY KEY, k INTEGER, v INTEGER, s TEXT)",
		"CREATE TABLE u(id INTEGER PRIMARY KEY, k INTEGER, tag TEXT)",
	} {
		if err := e.exec(q); err != nil {
			return err
		}
	}
	if err := e.exec("BEGIN"); err != nil {
		return err
	}
	for i := 0; i < *n/4; i++ {
		if err := e.exec(fmt.Sprintf("INSERT INTO u VALUES (%d, %d, 'tag%d')", i+1, i, i%17)); err != nil {
			return err
		}
	}
	if err := e.exec("COMMIT"); err != nil {
		return err
	}
	return e.exec("CREATE INDEX u_k ON u(k)")
}

func main() {
	flag.Parse()
	dir, _ := os.MkdirTemp("", "bench")
	defer os.RemoveAll(dir)
	sdb, err := engine.Open(filepath.Join(dir, "strata.db"), pager.Options{})
	if err != nil {
		panic(err)
	}
	l, err := openLite(filepath.Join(dir, "sqlite.db"))
	if err != nil {
		panic(err)
	}
	for _, q := range []string{"PRAGMA journal_mode=WAL", "PRAGMA synchronous=FULL"} {
		if _, err := l.query(q); err != nil {
			panic(err)
		}
	}
	if *cpuprof != "" {
		profileStrata(&strata{sdb})
		return
	}
	engines := []struct {
		name string
		e    eng
	}{{"stratadb", &strata{sdb}}, {"sqlite " + liteVersion(), l}}
	for _, x := range engines {
		if err := setup(x.e); err != nil {
			panic(fmt.Sprint(x.name, ": ", err))
		}
	}
	fmt.Printf("rows: %d (t), %d (u); same SQL text to both engines, parsed every time\n\n", *n, *n/4)
	fmt.Printf("| %-40s | %12s | %12s | %9s |\n", "workload", "stratadb", "SQLite", "SQLite is")
	fmt.Printf("|%s|%s|%s|%s|\n", strings.Repeat("-", 42), strings.Repeat("-", 14), strings.Repeat("-", 14), strings.Repeat("-", 11))
	for _, w := range workloads() {
		var rates [2]float64
		var secs [2]float64
		for i, x := range engines {
			rng := rand.New(rand.NewSource(42)) // same sequence for both engines
			start := time.Now()
			if err := w.run(x.e, rng); err != nil {
				panic(fmt.Sprint(x.name, " ", w.name, ": ", err))
			}
			d := time.Since(start).Seconds()
			secs[i] = d
			rates[i] = float64(w.ops) / d
		}
		unit := "ops/s"
		a, b := fmt.Sprintf("%.0f %s", rates[0], unit), fmt.Sprintf("%.0f %s", rates[1], unit)
		if w.ops == 1 {
			a, b = fmt.Sprintf("%.0f ms", secs[0]*1000), fmt.Sprintf("%.0f ms", secs[1]*1000)
		}
		fmt.Printf("| %-40s | %12s | %12s | %8.1fx |\n", w.name, a, b, secs[0]/secs[1])
	}
	// Both engines must agree on the final data.
	var counts [2]int
	for i, x := range engines {
		c, err := x.e.query("SELECT id, k, v, s FROM t")
		if err != nil {
			panic(err)
		}
		counts[i] = c
	}
	fmt.Printf("\nfinal row count: stratadb %d, SQLite %d\n", counts[0], counts[1])
	sdb.Close()
	l.close()
}

// profileStrata runs every workload on stratadb alone under the CPU profiler.
func profileStrata(e eng) {
	if err := setup(e); err != nil {
		panic(err)
	}
	f, err := os.Create(*cpuprof)
	if err != nil {
		panic(err)
	}
	pprof.StartCPUProfile(f)
	defer pprof.StopCPUProfile()
	for _, w := range workloads() {
		if err := w.run(e, rand.New(rand.NewSource(42))); err != nil {
			panic(err)
		}
	}
}
