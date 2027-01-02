package main

/*
#cgo LDFLAGS: -lsqlite3
#include <sqlite3.h>
#include <stdlib.h>
*/
import "C"

import (
	"errors"
	"unsafe"
)

// lite is a minimal binding to the system SQLite library, enough to run the
// same SQL text through SQLite that the benchmark runs through stratadb.
type lite struct{ db *C.sqlite3 }

func openLite(path string) (*lite, error) {
	cp := C.CString(path)
	defer C.free(unsafe.Pointer(cp))
	var db *C.sqlite3
	if rc := C.sqlite3_open(cp, &db); rc != C.SQLITE_OK {
		return nil, errors.New("sqlite3_open failed")
	}
	return &lite{db: db}, nil
}

func (l *lite) exec(sql string) error {
	cs := C.CString(sql)
	defer C.free(unsafe.Pointer(cs))
	var msg *C.char
	if rc := C.sqlite3_exec(l.db, cs, nil, nil, &msg); rc != C.SQLITE_OK {
		err := errors.New(C.GoString(msg))
		C.sqlite3_free(unsafe.Pointer(msg))
		return err
	}
	return nil
}

// query prepares, steps and reads every column into Go values (stratadb
// materialises its results too, so both sides do comparable work).
func (l *lite) query(sql string) (int, error) {
	cs := C.CString(sql)
	defer C.free(unsafe.Pointer(cs))
	var st *C.sqlite3_stmt
	if rc := C.sqlite3_prepare_v2(l.db, cs, -1, &st, nil); rc != C.SQLITE_OK {
		return 0, errors.New(C.GoString(C.sqlite3_errmsg(l.db)))
	}
	defer C.sqlite3_finalize(st)
	n := 0
	for {
		rc := C.sqlite3_step(st)
		if rc == C.SQLITE_DONE {
			return n, nil
		}
		if rc != C.SQLITE_ROW {
			return n, errors.New(C.GoString(C.sqlite3_errmsg(l.db)))
		}
		cols := int(C.sqlite3_column_count(st))
		row := make([]any, cols)
		for i := 0; i < cols; i++ {
			switch C.sqlite3_column_type(st, C.int(i)) {
			case C.SQLITE_INTEGER:
				row[i] = int64(C.sqlite3_column_int64(st, C.int(i)))
			case C.SQLITE_FLOAT:
				row[i] = float64(C.sqlite3_column_double(st, C.int(i)))
			case C.SQLITE_TEXT:
				row[i] = C.GoString((*C.char)(unsafe.Pointer(C.sqlite3_column_text(st, C.int(i)))))
			}
		}
		_ = row
		n++
	}
}

func (l *lite) close() { C.sqlite3_close(l.db) }

func liteVersion() string { return C.GoString(C.sqlite3_libversion()) }
