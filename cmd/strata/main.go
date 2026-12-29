// Command strata is a small interactive shell for a stratadb database.
//
//	strata path/to/file.db
package main

import (
	"bufio"
	"fmt"
	"os"
	"strings"

	"github.com/viraj108-cell/stratadb/internal/engine"
	"github.com/viraj108-cell/stratadb/internal/pager"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: strata FILE")
		os.Exit(2)
	}
	db, err := engine.Open(os.Args[1], pager.Options{})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer db.Close()
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 1<<24)
	var buf strings.Builder
	prompt := func() {
		if buf.Len() == 0 {
			fmt.Print("strata> ")
		} else {
			fmt.Print("   ...> ")
		}
	}
	prompt()
	for in.Scan() {
		line := in.Text()
		if buf.Len() == 0 {
			switch strings.TrimSpace(line) {
			case ".quit", ".exit":
				return
			case ".check":
				if err := db.CheckIntegrity(); err != nil {
					fmt.Println("integrity check failed:", err)
				} else {
					fmt.Println("ok")
				}
				prompt()
				continue
			}
		}
		buf.WriteString(line)
		buf.WriteString("\n")
		if !strings.HasSuffix(strings.TrimSpace(line), ";") {
			prompt()
			continue
		}
		res, err := db.Exec(buf.String())
		buf.Reset()
		if err != nil {
			fmt.Println("error:", err)
		} else if len(res.Columns) > 0 {
			fmt.Println(strings.Join(res.Columns, "|"))
			for _, r := range res.Rows {
				vals := make([]string, len(r))
				for i, v := range r {
					vals[i] = v.String()
				}
				fmt.Println(strings.Join(vals, "|"))
			}
		}
		prompt()
	}
}
