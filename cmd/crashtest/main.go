// Command crashtest checks that stratadb survives crashes without losing
// committed data or corrupting itself.
//
// Kill mode (default): a child process runs random transactions against a
// database file and the parent SIGKILLs it at a random moment. The parent
// then opens a copy of the files (which runs WAL recovery), checks the
// structural integrity of every tree, and checks that the table holds
// exactly the state after the last acknowledged commit, or after the one
// that was in flight (it may have reached the WAL before the kill).
//
// Power-loss mode (-mode powerloss): the same workload runs in-process on a
// simulated disk. At a random I/O operation the "power" is cut: from then on
// nothing reaches the disk, and of the writes that were issued but never
// fsynced, a random subset survives at 512-byte sector granularity (torn and
// reordered writes). That is stricter than a process kill, which keeps the
// OS page cache.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/viraj108-cell/stratadb/internal/engine"
	"github.com/viraj108-cell/stratadb/internal/pager"
	"github.com/viraj108-cell/stratadb/internal/record"
)

const schema = `CREATE TABLE kv(id INTEGER PRIMARY KEY, k TEXT UNIQUE, v TEXT, n INTEGER);
CREATE INDEX kv_n ON kv(n);`

type row struct {
	k, v string
	n    int64
}

type model map[int64]row

func (m model) clone() model {
	c := make(model, len(m))
	for k, v := range m {
		c[k] = v
	}
	return c
}

func (m model) ids() []int64 {
	ids := make([]int64, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

// txn is one generated transaction: SQL to run and its effect on the model.
type txn struct {
	stmts    []string
	rollback bool
	apply    func(model)
}

// gen produces a deterministic transaction stream from a seed and the
// current model, so parent and child generate the same sequence.
type gen struct {
	rng    *rand.Rand
	nextID int64
	keyCtr int64
}

func newGen(seed int64, m model) *gen {
	g := &gen{rng: rand.New(rand.NewSource(seed))}
	for id := range m {
		if id >= g.nextID {
			g.nextID = id + 1
		}
	}
	if g.nextID == 0 {
		g.nextID = 1
	}
	g.keyCtr = seed * 1_000_000
	return g
}

func q(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func (g *gen) value() string {
	// Mostly small values, sometimes big enough to need overflow pages.
	n := g.rng.Intn(60)
	if g.rng.Intn(10) == 0 {
		n = 1000 + g.rng.Intn(9000)
	}
	b := make([]byte, n)
	for i := range b {
		b[i] = byte('a' + g.rng.Intn(26))
	}
	return string(b)
}

func (g *gen) next(m model) txn {
	work := m.clone()
	var t txn
	t.stmts = append(t.stmts, "BEGIN")
	if g.rng.Intn(25) == 0 {
		// schema churn: rebuild the secondary index
		t.stmts = append(t.stmts, "DROP INDEX kv_n", "CREATE INDEX kv_n ON kv(n)")
	}
	nops := 1 + g.rng.Intn(20)
	for i := 0; i < nops; i++ {
		ids := work.ids()
		op := g.rng.Intn(10)
		if len(ids) > 400 {
			op = 9 // keep the table bounded
		}
		switch {
		case op < 5 || len(ids) == 0: // insert
			id := g.nextID
			g.nextID++
			g.keyCtr++
			r := row{k: "k" + strconv.FormatInt(g.keyCtr, 10), v: g.value(), n: int64(g.rng.Intn(1000))}
			work[id] = r
			t.stmts = append(t.stmts, fmt.Sprintf("INSERT INTO kv(id,k,v,n) VALUES(%d,%s,%s,%d)", id, q(r.k), q(r.v), r.n))
		case op < 8: // update one row
			id := ids[g.rng.Intn(len(ids))]
			r := work[id]
			r.v, r.n = g.value(), int64(g.rng.Intn(1000))
			work[id] = r
			t.stmts = append(t.stmts, fmt.Sprintf("UPDATE kv SET v=%s, n=%d WHERE id=%d", q(r.v), r.n, id))
		default: // delete a range by n
			lo := int64(g.rng.Intn(1000))
			hi := lo + int64(g.rng.Intn(40))
			for _, id := range ids {
				if r := work[id]; r.n >= lo && r.n <= hi {
					delete(work, id)
				}
			}
			t.stmts = append(t.stmts, fmt.Sprintf("DELETE FROM kv WHERE n BETWEEN %d AND %d", lo, hi))
		}
	}
	if g.rng.Intn(10) == 0 {
		t.rollback = true
		t.stmts = append(t.stmts, "ROLLBACK")
		t.apply = func(model) {}
	} else {
		t.stmts = append(t.stmts, "COMMIT")
		t.apply = func(dst model) {
			for k := range dst {
				delete(dst, k)
			}
			for k, v := range work {
				dst[k] = v
			}
		}
	}
	return t
}

func readModel(db *engine.DB) (model, error) {
	res, err := db.Exec("SELECT id, k, v, n FROM kv")
	if err != nil {
		return nil, err
	}
	m := model{}
	for _, r := range res.Rows {
		m[r[0].I] = row{k: r[1].S, v: r[2].S, n: r[3].I}
	}
	return m, nil
}

func equal(a, b model) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func main() {
	mode := flag.String("mode", "kill", "kill or powerloss")
	iters := flag.Int("n", 1000, "number of crashes")
	dir := flag.String("dir", "", "working directory (kill mode)")
	seed := flag.Int64("seed", 1, "base seed")
	maxDelay := flag.Duration("max-delay", 40*time.Millisecond, "kill mode: longest time before the kill")
	child := flag.Bool("child", false, "internal: run as the workload child")
	flag.Parse()
	go watchdog()
	switch {
	case *child:
		runChild(*dir, *seed)
	case *mode == "kill":
		os.Exit(runKill(*dir, *iters, *seed, *maxDelay))
	case *mode == "powerloss":
		os.Exit(runPowerLoss(*iters, *seed))
	default:
		fmt.Fprintln(os.Stderr, "unknown mode")
		os.Exit(2)
	}
}

// ------------------------------------------------------------ kill mode

func runChild(dir string, seed int64) {
	db, err := engine.Open(filepath.Join(dir, "db"), pager.Options{})
	if err != nil {
		fmt.Fprintln(os.Stderr, "child open:", err)
		os.Exit(3)
	}
	m, err := readModel(db)
	if err != nil {
		fmt.Fprintln(os.Stderr, "child read:", err)
		os.Exit(3)
	}
	g := newGen(seed, m)
	out := os.Stdout
	fmt.Fprintln(out, "ready")
	for i := 1; ; i++ {
		t := g.next(m)
		for _, s := range t.stmts {
			if _, err := db.Exec(s); err != nil {
				fmt.Fprintf(os.Stderr, "child txn %d: %s: %v\n", i, s, err)
				os.Exit(4)
			}
		}
		t.apply(m)
		// Acknowledge only after COMMIT has returned.
		fmt.Fprintln(out, i)
	}
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func runKill(dir string, iters int, seed int64, maxDelay time.Duration) int {
	if dir == "" {
		d, err := os.MkdirTemp("", "crashtest")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		dir = d
	}
	self, _ := os.Executable()
	dbPath := filepath.Join(dir, "db")
	os.Remove(dbPath)
	os.Remove(dbPath + "-wal")
	db, err := engine.Open(dbPath, pager.Options{})
	if err == nil {
		_, err = db.Exec(schema)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "setup:", err)
		return 1
	}
	db.Close()
	m := model{}
	rng := rand.New(rand.NewSource(seed))
	var stats struct{ acked, inflightLanded, zeroAck, txns int }
	start := time.Now()
	for i := 0; i < iters; i++ {
		s := seed*1_000_003 + int64(i)
		cmd := exec.Command(self, "-child", "-dir", dir, "-seed", strconv.FormatInt(s, 10))
		stdout, _ := cmd.StdoutPipe()
		var stderr strings.Builder
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		acks := make(chan int, 1)
		go func() {
			last := 0
			sc := bufio.NewScanner(stdout)
			for sc.Scan() {
				if n, err := strconv.Atoi(sc.Text()); err == nil {
					last = n
				}
			}
			acks <- last
		}()
		time.Sleep(time.Duration(rng.Int63n(int64(maxDelay))))
		_ = cmd.Process.Signal(syscall.SIGKILL)
		werr := cmd.Wait()
		acked := <-acks
		if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && !ws.Signaled() {
			fmt.Fprintf(os.Stderr, "iteration %d: child exited on its own (%v): %s\n", i, werr, stderr.String())
			return 1
		}
		// Verify a copy so the original keeps its WAL: the next child then
		// has to run recovery itself, and may be killed in the middle of it.
		vdir := filepath.Join(dir, "verify")
		os.RemoveAll(vdir)
		os.MkdirAll(vdir, 0o755)
		if err := copyFile(dbPath, filepath.Join(vdir, "db")); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if err := copyFile(dbPath+"-wal", filepath.Join(vdir, "db-wal")); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		got, problem := verify(filepath.Join(vdir, "db"))
		if problem == "" {
			g := newGen(s, m)
			a := m.clone()
			for j := 0; j < acked; j++ {
				g.next(a).apply(a)
			}
			b := a.clone()
			g.next(b).apply(b)
			switch {
			case equal(got, a):
				m = a
			case equal(got, b):
				m = b
				stats.inflightLanded++
			default:
				problem = fmt.Sprintf("database holds %d rows, expected state after %d commits (%d rows) or %d (%d rows)",
					len(got), acked, len(a), acked+1, len(b))
			}
		}
		if problem != "" {
			keep := filepath.Join(dir, fmt.Sprintf("failure-%d", i))
			os.Rename(vdir, keep)
			fmt.Fprintf(os.Stderr, "FAIL iteration %d (seed %d, acked %d): %s\nfiles kept in %s\n", i, s, acked, problem, keep)
			return 1
		}
		stats.txns += acked
		if acked == 0 {
			stats.zeroAck++
		}
		if (i+1)%500 == 0 {
			fmt.Printf("%d kills ok (%d acknowledged txns, rows now %d) %s\n", i+1, stats.txns, len(m), time.Since(start).Round(time.Second))
		}
	}
	fmt.Printf("PASS kill mode: %d kills, 0 corruptions, 0 lost commits; %d acknowledged txns; in-flight txn was durable in %d runs; %d kills before the first commit\n",
		iters, stats.txns, stats.inflightLanded, stats.zeroAck)
	return 0
}

// verify opens a database (running recovery), checks integrity and returns
// the table contents, or a description of what is wrong.
func verify(path string) (model, string) {
	db, err := engine.Open(path, pager.Options{})
	if err != nil {
		return nil, "open failed: " + err.Error()
	}
	defer db.Close()
	if err := db.CheckIntegrity(); err != nil {
		return nil, "integrity: " + err.Error()
	}
	m, err := readModel(db)
	if err != nil {
		return nil, "read: " + err.Error()
	}
	// Cross-check through the index: every row must be reachable via kv_n.
	res, err := db.Exec("SELECT count(*) FROM kv WHERE n >= 0")
	if err != nil {
		return nil, "index query: " + err.Error()
	}
	if res.Rows[0][0].I != int64(len(m)) {
		return nil, fmt.Sprintf("index scan saw %d rows, table has %d", res.Rows[0][0].I, len(m))
	}
	return m, ""
}

// ------------------------------------------------------------ power-loss mode

func runPowerLoss(iters int, seed int64) int {
	rng := rand.New(rand.NewSource(seed))
	disk := &pager.Disk{}
	dbF, walF := pager.NewMemFileOn(disk), pager.NewMemFileOn(disk)
	opts := pager.Options{CheckpointPages: 64} // checkpoint often so cuts land inside them
	p, err := pager.Open(dbF, walF, opts)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	db, err := engine.OpenPager(p)
	if err == nil {
		_, err = db.Exec(schema)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "setup:", err)
		return 1
	}
	p.Close()
	m := model{}
	var stats struct{ txns, inflight, cutInOpen int }
	start := time.Now()
	for i := 0; i < iters; i++ {
		s := seed*1_000_003 + int64(i)
		// Cut the power after a random number of I/O operations.
		cut := 1 + rng.Intn(400)
		disk.DieAt = disk.Ops + cut
		dead := func() bool { return disk.Dead }
		committed := 0
		func() {
			defer func() { recover() }() // a dead disk can make the process fail in any way
			p, err := pager.Open(dbF, walF, opts)
			if err != nil || dead() {
				stats.cutInOpen++
				return
			}
			db, err := engine.OpenPager(p)
			if err != nil {
				stats.cutInOpen++
				return
			}
			g := newGen(s, m.clone())
			local := m.clone()
			for !dead() {
				t := g.next(local)
				for _, st := range t.stmts {
					if _, err := db.Exec(st); err != nil {
						if dead() {
							return
						}
						panic(fmt.Sprintf("workload error before power cut: %s: %v", st, err))
					}
					if dead() {
						break
					}
				}
				if dead() {
					return
				}
				t.apply(local)
				committed++
			}
		}()
		// Some unsynced writes reach the platter, some do not.
		pSurvive := []float64{0, 0.5, 1, rng.Float64()}[rng.Intn(4)]
		dbF.CrashRandom(pSurvive, rng.Float64)
		walF.CrashRandom(pSurvive, rng.Float64)
		disk.PowerOn()

		got, problem := verifyMem(dbF, walF)
		if problem == "" {
			g := newGen(s, m)
			a := m.clone()
			for j := 0; j < committed; j++ {
				g.next(a).apply(a)
			}
			b := a.clone()
			g.next(b).apply(b)
			switch {
			case equal(got, a):
				m = a
			case equal(got, b):
				m = b
				stats.inflight++
			default:
				problem = fmt.Sprintf("database holds %d rows, expected state after %d commits (%d rows) or %d (%d rows)",
					len(got), committed, len(a), committed+1, len(b))
			}
		}
		if problem != "" {
			os.WriteFile(fmt.Sprintf("powerloss-failure-%d.db", i), dbF.Bytes(), 0o644)
			os.WriteFile(fmt.Sprintf("powerloss-failure-%d.db-wal", i), walF.Bytes(), 0o644)
			fmt.Fprintf(os.Stderr, "FAIL power cut %d (seed %d, cut after %d ops, %d commits, survive p=%.2f): %s\n",
				i, s, cut, committed, pSurvive, problem)
			return 1
		}
		stats.txns += committed
		if os.Getenv("CT_TRACE") != "" {
			fmt.Printf("cut %d ok: cut=%d committed=%d rows=%d\n", i, cut, committed, len(m))
		}
		if (i+1)%1000 == 0 {
			fmt.Printf("%d power cuts ok (%d committed txns, rows now %d) %s\n", i+1, stats.txns, len(m), time.Since(start).Round(time.Second))
		}
	}
	fmt.Printf("PASS power-loss mode: %d power cuts, 0 corruptions, 0 lost commits; %d committed txns; in-flight txn survived %d times; %d cuts landed during open/recovery\n",
		iters, stats.txns, stats.inflight, stats.cutInOpen)
	return 0
}

func verifyMem(dbF, walF *pager.MemFile) (got model, problem string) {
	defer func() {
		if r := recover(); r != nil {
			problem = fmt.Sprintf("panic during verification: %v", r)
		}
	}()
	// Verify a clone, so the original keeps its WAL and the next
	// iteration's open has to run recovery (and may lose power during it).
	vd := &pager.Disk{}
	p, err := pager.Open(dbF.Clone(vd), walF.Clone(vd), pager.Options{CheckpointPages: 64})
	if err != nil {
		return nil, "open failed: " + err.Error()
	}
	db, err := engine.OpenPager(p)
	if err != nil {
		return nil, "open failed: " + err.Error()
	}
	if err := db.CheckIntegrity(); err != nil {
		return nil, "integrity: " + err.Error()
	}
	m, err := readModel(db)
	if err != nil {
		return nil, "read: " + err.Error()
	}
	if err := p.Close(); err != nil {
		return nil, "close: " + err.Error()
	}
	return m, ""
}

var _ = record.NullValue

// watchdog aborts with goroutine stacks if memory runs away, so a runaway
// loop on a corrupt structure is reported instead of OOM-killing the box.
func watchdog() {
	var ms runtime.MemStats
	for {
		time.Sleep(200 * time.Millisecond)
		runtime.ReadMemStats(&ms)
		if ms.HeapAlloc > 1<<30 {
			fmt.Fprintln(os.Stderr, "watchdog: heap over 1 GiB, dumping stacks")
			pprof.Lookup("goroutine").WriteTo(os.Stderr, 2)
			os.Exit(5)
		}
	}
}
