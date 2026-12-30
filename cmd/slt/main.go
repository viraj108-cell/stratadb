// Command slt runs sqllogictest files against stratadb and reports a pass
// rate. It follows the record format of SQLite's sqllogictest:
// https://sqlite.org/sqllogictest/doc/trunk/about.wiki
//
//	slt [-v] [-fail-log file] file.test...
package main

import (
	"bufio"
	"crypto/md5"
	"encoding/hex"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/viraj108-cell/stratadb/internal/engine"
	"github.com/viraj108-cell/stratadb/internal/pager"
	"github.com/viraj108-cell/stratadb/internal/record"
)

// The engine identifies as "sqlite" for skipif/onlyif purposes because it
// implements SQLite's dialect and value semantics.
const dialect = "sqlite"

type record_ struct {
	kind      string // "statement" or "query"
	expectOK  bool
	types     string
	sortMode  string
	label     string
	sql       string
	expected  []string
	line      int
	hashCount int
	hash      string
}

type stats struct {
	queries, queriesPassed, stmts, stmtsPassed, skipped int
}

func main() {
	verbose := flag.Bool("v", false, "print each failure")
	failLog := flag.String("fail-log", "", "write failing records to this file")
	maxFail := flag.Int("max-failures", -1, "exit 1 if more queries+statements than this fail (-1: never)")
	flag.Parse()
	var flog *os.File
	if *failLog != "" {
		f, err := os.Create(*failLog)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		flog = f
		defer f.Close()
	}
	var total stats
	start := time.Now()
	for _, path := range flag.Args() {
		st := runFile(path, *verbose, flog)
		fmt.Printf("%-40s queries %5d/%-5d  statements %5d/%-5d  skipped %d\n",
			filepath.Base(path), st.queriesPassed, st.queries, st.stmtsPassed, st.stmts, st.skipped)
		total.queries += st.queries
		total.queriesPassed += st.queriesPassed
		total.stmts += st.stmts
		total.stmtsPassed += st.stmtsPassed
		total.skipped += st.skipped
	}
	pct := func(a, b int) float64 {
		if b == 0 {
			return 0
		}
		return 100 * float64(a) / float64(b)
	}
	fmt.Printf("\nTOTAL queries %d/%d (%.2f%%)  statements %d/%d (%.2f%%)  skipped %d  in %s\n",
		total.queriesPassed, total.queries, pct(total.queriesPassed, total.queries),
		total.stmtsPassed, total.stmts, pct(total.stmtsPassed, total.stmts), total.skipped,
		time.Since(start).Round(time.Millisecond))
	failed := (total.queries - total.queriesPassed) + (total.stmts - total.stmtsPassed)
	if *maxFail >= 0 && failed > *maxFail {
		fmt.Printf("FAIL: %d failures, at most %d allowed\n", failed, *maxFail)
		os.Exit(1)
	}
}

func parseFile(path string) ([]record_, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<26)
	var lines []string
	for sc.Scan() {
		lines = append(lines, strings.TrimRight(sc.Text(), "\r"))
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	var recs []record_
	hashThreshold := 0
	skip := false
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		switch f[0] {
		case "skipif":
			if len(f) > 1 && f[1] == dialect {
				skip = true
			}
			continue
		case "onlyif":
			if len(f) > 1 && f[1] != dialect {
				skip = true
			}
			continue
		case "halt":
			if !skip {
				return recs, nil
			}
			skip = false
			continue
		case "hash-threshold":
			fmt.Sscan(f[1], &hashThreshold)
			continue
		case "statement", "query":
		default:
			return nil, fmt.Errorf("%s:%d: unknown record %q", path, i+1, f[0])
		}
		r := record_{kind: f[0], line: i + 1}
		if f[0] == "statement" {
			r.expectOK = len(f) > 1 && f[1] == "ok"
		} else {
			if len(f) > 1 {
				r.types = f[1]
			}
			r.sortMode = "nosort"
			if len(f) > 2 {
				r.sortMode = f[2]
			}
			if len(f) > 3 {
				r.label = f[3]
			}
		}
		// SQL until blank line or "----"
		var sqlLines []string
		i++
		for i < len(lines) && strings.TrimSpace(lines[i]) != "" && lines[i] != "----" {
			sqlLines = append(sqlLines, lines[i])
			i++
		}
		r.sql = strings.Join(sqlLines, "\n")
		if i < len(lines) && lines[i] == "----" {
			i++
			for i < len(lines) && strings.TrimSpace(lines[i]) != "" {
				r.expected = append(r.expected, strings.TrimSpace(lines[i]))
				i++
			}
			if len(r.expected) == 1 && strings.Contains(r.expected[0], " values hashing to ") {
				fmt.Sscanf(r.expected[0], "%d values hashing to %s", &r.hashCount, &r.hash)
				r.expected = nil
			} else {
				// rows may be written one value per line or space separated
				var vals []string
				for _, l := range r.expected {
					if r.types != "" && len(r.types) > 1 && strings.Count(l, " ")+1 == len(r.types) && !strings.Contains(r.types, "T") {
						vals = append(vals, strings.Fields(l)...)
					} else {
						vals = append(vals, l)
					}
				}
				r.expected = vals
			}
		}
		if skip {
			skip = false
			r.kind = "skip"
		}
		_ = hashThreshold
		recs = append(recs, r)
	}
	return recs, nil
}

func runFile(path string, verbose bool, flog *os.File) stats {
	var st stats
	recs, err := parseFile(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return st
	}
	dir, _ := os.MkdirTemp("", "slt")
	defer os.RemoveAll(dir)
	db, err := engine.Open(filepath.Join(dir, "test.db"), pager.Options{NoSync: true, CheckpointPages: 4000})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return st
	}
	defer db.Close()
	labels := map[string]string{}
	report := func(r record_, msg string) {
		if verbose {
			fmt.Printf("FAIL %s:%d: %s\n", filepath.Base(path), r.line, msg)
		}
		if flog != nil {
			fmt.Fprintf(flog, "=== %s:%d\n%s\n--- %s\n\n", path, r.line, r.sql, msg)
		}
	}
	for _, r := range recs {
		switch r.kind {
		case "skip":
			st.skipped++
		case "statement":
			st.stmts++
			_, err := db.Exec(r.sql)
			if (err == nil) == r.expectOK {
				st.stmtsPassed++
			} else if err != nil {
				report(r, "statement failed: "+err.Error())
			} else {
				report(r, "statement should have failed")
			}
		case "query":
			st.queries++
			res, err := db.Exec(r.sql)
			if err != nil {
				report(r, "query error: "+err.Error())
				continue
			}
			vals, ok := formatResult(res, r.types)
			if !ok {
				report(r, fmt.Sprintf("expected %d columns, got %d", len(r.types), len(res.Columns)))
				continue
			}
			sortValues(vals, r.sortMode, len(r.types))
			got := hashValues(vals)
			var want string
			switch {
			case r.hash != "":
				want = r.hash
				if len(vals) != r.hashCount {
					report(r, fmt.Sprintf("expected %d values, got %d", r.hashCount, len(vals)))
					continue
				}
			case r.expected != nil:
				want = hashValues(r.expected)
			default:
				want = "" // no expected output: only check label consistency
			}
			if r.label != "" {
				if prev, ok := labels[r.label]; ok {
					if prev != got {
						report(r, "result differs from earlier query with label "+r.label)
						continue
					}
				} else {
					labels[r.label] = got
				}
			}
			if want != "" && want != got {
				msg := "wrong result"
				if r.expected != nil {
					msg = fmt.Sprintf("wrong result\n  want: %s\n  got:  %s", trunc(strings.Join(r.expected, " ")), trunc(strings.Join(vals, " ")))
				}
				report(r, msg)
				continue
			}
			st.queriesPassed++
		}
	}
	return st
}

func trunc(s string) string {
	if len(s) > 300 {
		return s[:300] + "..."
	}
	return s
}

// formatResult renders values the way sqllogictest's reference harness does.
func formatResult(res *engine.Result, types string) ([]string, bool) {
	if len(res.Columns) != len(types) {
		return nil, false
	}
	var out []string
	for _, row := range res.Rows {
		for i, v := range row {
			out = append(out, formatValue(v, types[i]))
		}
	}
	return out, true
}

func formatValue(v record.Value, t byte) string {
	if v.IsNull() {
		return "NULL"
	}
	switch t {
	case 'I':
		switch v.K {
		case record.Int:
			return fmt.Sprint(v.I)
		case record.Real:
			return fmt.Sprint(record.ToInt(v))
		default:
			return fmt.Sprint(record.ToInt(v))
		}
	case 'R':
		return sqliteFixed(record.ToFloat(v), 3)
	default:
		s := v.String()
		if s == "" {
			return "(empty)"
		}
		b := []byte(s)
		for i, c := range b {
			if c < ' ' || c > '~' {
				b[i] = '@'
			}
		}
		return string(b)
	}
}

func sortValues(vals []string, mode string, ncols int) {
	switch mode {
	case "valuesort":
		sort.Strings(vals)
	case "rowsort":
		if ncols == 0 {
			return
		}
		rows := make([][]string, 0, len(vals)/ncols)
		for i := 0; i+ncols <= len(vals); i += ncols {
			rows = append(rows, vals[i:i+ncols:i+ncols])
		}
		sort.SliceStable(rows, func(a, b int) bool {
			for k := 0; k < ncols; k++ {
				if rows[a][k] != rows[b][k] {
					return rows[a][k] < rows[b][k]
				}
			}
			return false
		})
		var out []string
		for _, r := range rows {
			out = append(out, r...)
		}
		copy(vals, out)
	}
}

func hashValues(vals []string) string {
	h := md5.New()
	for _, v := range vals {
		h.Write([]byte(v))
		h.Write([]byte("\n"))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// sqliteFixed mimics sqlite3_snprintf("%.Nf"): SQLite's printf never emits
// more than 16 significant digits and pads the rest with zeros.
func sqliteFixed(f float64, prec int) string {
	if math.IsNaN(f) || math.IsInf(f, 0) || math.Abs(f) < 1e12 {
		return strconv.FormatFloat(f, 'f', prec, 64)
	}
	e := strconv.FormatFloat(f, 'e', 15, 64) // d.ddddddddddddddde±XX
	neg := strings.HasPrefix(e, "-")
	e = strings.TrimPrefix(e, "-")
	mant, expS, _ := strings.Cut(e, "e")
	exp, _ := strconv.Atoi(expS)
	digits := strings.Replace(mant, ".", "", 1)
	intLen := exp + 1
	var intPart, frac string
	if intLen >= len(digits) {
		intPart = digits + strings.Repeat("0", intLen-len(digits))
		frac = strings.Repeat("0", prec)
	} else {
		intPart = digits[:intLen]
		frac = digits[intLen:]
		if len(frac) > prec {
			// fall back to normal rounding when the value has fractional digits
			return strconv.FormatFloat(f, 'f', prec, 64)
		}
		frac += strings.Repeat("0", prec-len(frac))
	}
	s := intPart
	if prec > 0 {
		s += "." + frac
	}
	if neg {
		s = "-" + s
	}
	return s
}
