// Package pager manages fixed-size pages on disk with a write-ahead log.
//
// Durability model (same shape as SQLite's WAL mode):
//   - A transaction modifies private copies of pages (the dirty set).
//   - Commit appends every dirty page to the WAL as a frame; the last frame
//     carries a commit marker. Frames are checksummed in a chain, so a torn
//     write or a stale frame from an earlier WAL generation is detected.
//     The WAL is fsynced before Commit returns.
//   - Readers look in the dirty set, then the WAL index (latest committed
//     frame per page), then the main database file.
//   - A checkpoint copies the latest frame of each page into the database
//     file, fsyncs it, and only then resets the WAL with a new salt.
//   - Recovery on open replays committed frames and ignores everything after
//     the last valid commit frame.
package pager

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sort"
)

const (
	DefaultPageSize = 4096
	headerMagic     = "STRATADB"
	MetaSlots       = 16
	metaOffset      = 32
)

var ErrNoTxn = errors.New("pager: no active transaction")

// Options control pager behaviour.
type Options struct {
	PageSize        int
	NoSync          bool // skip fsync (benchmarks / test suites only)
	CheckpointPages int  // checkpoint once the WAL holds this many frames
	CacheSize       int  // clean pages kept in memory
}

// Pager owns the database file and its WAL.
type Pager struct {
	db, wal File
	opt     Options
	ps      int

	cache map[uint32][]byte // committed page images

	walIdx    map[uint32]int64 // pgno -> offset of page data of latest committed frame
	walEnd    int64            // append position (end of last committed frame)
	walFrames int
	salt1     uint32
	salt2     uint32
	chainCRC  uint32 // running checksum at walEnd

	inTxn bool
	dirty map[uint32][]byte

	// gen changes whenever page content may change (Write, rollbacks), so
	// layers above can cache things derived from page bytes.
	gen uint64

	// statement-level undo (savepoint) inside a transaction
	stmtActive bool
	stmtUndo   map[uint32]undoEntry
}

type undoEntry struct {
	buf      []byte
	wasDirty bool
}

// Open opens (creating if needed) a database backed by the given files.
func Open(db, wal File, opt Options) (*Pager, error) {
	if opt.PageSize == 0 {
		opt.PageSize = DefaultPageSize
	}
	if opt.CheckpointPages == 0 {
		opt.CheckpointPages = 1000
	}
	if opt.CacheSize == 0 {
		opt.CacheSize = 4096
	}
	p := &Pager{db: db, wal: wal, opt: opt, ps: opt.PageSize,
		cache: map[uint32][]byte{}, walIdx: map[uint32]int64{}}
	if err := p.recover(); err != nil {
		return nil, err
	}
	// Fold whatever recovery found into the main file so we start clean.
	if err := p.Checkpoint(); err != nil {
		return nil, err
	}
	h, err := p.Get(0)
	if err != nil {
		return nil, err
	}
	if string(h[:8]) != headerMagic {
		// brand new database
		if err := p.Begin(); err != nil {
			return nil, err
		}
		h, _ := p.Write(0)
		copy(h, headerMagic)
		binary.LittleEndian.PutUint32(h[8:], uint32(p.ps))
		binary.LittleEndian.PutUint32(h[12:], 1) // page count
		if err := p.Commit(); err != nil {
			return nil, err
		}
	} else if int(binary.LittleEndian.Uint32(h[8:])) != p.ps {
		return nil, fmt.Errorf("pager: page size mismatch")
	}
	return p, nil
}

// OpenPath opens a database at path (WAL at path+"-wal").
func OpenPath(path string, opt Options) (*Pager, error) {
	db, err := OpenOSFile(path)
	if err != nil {
		return nil, err
	}
	wal, err := OpenOSFile(path + "-wal")
	if err != nil {
		db.Close()
		return nil, err
	}
	return Open(db, wal, opt)
}

func (p *Pager) PageSize() int { return p.ps }

// Gen identifies the current state of page contents; it changes whenever a
// page may have been modified.
func (p *Pager) Gen() uint64 { return p.gen }

// ---------------------------------------------------------------- WAL format

const (
	walMagic     = 0x57414c31 // "WAL1"
	walHdrSize   = 32
	frameHdrSize = 24
)

func (p *Pager) frameSize() int64 { return int64(frameHdrSize + p.ps) }

func crcUpdate(crc uint32, b []byte) uint32 { return crc32c(crc, b) }

func (p *Pager) writeWalHeader(ckpt uint32) error {
	var h [walHdrSize]byte
	binary.LittleEndian.PutUint32(h[0:], walMagic)
	binary.LittleEndian.PutUint32(h[4:], 1)
	binary.LittleEndian.PutUint32(h[8:], uint32(p.ps))
	binary.LittleEndian.PutUint32(h[12:], ckpt)
	binary.LittleEndian.PutUint32(h[16:], p.salt1)
	binary.LittleEndian.PutUint32(h[20:], p.salt2)
	binary.LittleEndian.PutUint32(h[24:], crcUpdate(0, h[:24]))
	if _, err := p.wal.WriteAt(h[:], 0); err != nil {
		return err
	}
	p.chainCRC = crcUpdate(0, h[:24])
	p.walEnd = walHdrSize
	p.walFrames = 0
	return nil
}

// recover reads the WAL and rebuilds the index of committed frames.
func (p *Pager) recover() error {
	size, err := p.wal.Size()
	if err != nil {
		return err
	}
	var h [walHdrSize]byte
	valid := false
	if size >= walHdrSize {
		if _, err := p.wal.ReadAt(h[:], 0); err != nil && err != io.EOF {
			return err
		}
		valid = binary.LittleEndian.Uint32(h[0:]) == walMagic &&
			int(binary.LittleEndian.Uint32(h[8:])) == p.ps &&
			binary.LittleEndian.Uint32(h[24:]) == crcUpdate(0, h[:24])
	}
	if !valid {
		p.salt1, p.salt2 = 1, randU32()
		if err := p.writeWalHeader(1); err != nil {
			return err
		}
		if err := p.wal.Truncate(walHdrSize); err != nil {
			return err
		}
		return p.sync(p.wal)
	}
	p.salt1 = binary.LittleEndian.Uint32(h[16:])
	p.salt2 = binary.LittleEndian.Uint32(h[20:])
	crc := crcUpdate(0, h[:24])
	off := int64(walHdrSize)
	pending := map[uint32]int64{}
	frames := 0
	lastGoodEnd, lastGoodCRC := off, crc
	buf := make([]byte, p.frameSize())
	for off+p.frameSize() <= size {
		if _, err := p.wal.ReadAt(buf, off); err != nil {
			break
		}
		pgno := binary.LittleEndian.Uint32(buf[0:])
		commit := binary.LittleEndian.Uint32(buf[4:])
		s1 := binary.LittleEndian.Uint32(buf[8:])
		s2 := binary.LittleEndian.Uint32(buf[12:])
		sum := binary.LittleEndian.Uint32(buf[16:])
		if s1 != p.salt1 || s2 != p.salt2 {
			break
		}
		c := crcUpdate(crc, buf[:16])
		c = crcUpdate(c, buf[frameHdrSize:])
		if c != sum {
			break
		}
		crc = c
		pending[pgno] = off + frameHdrSize
		frames++
		off += p.frameSize()
		if commit != 0 {
			for k, v := range pending {
				p.walIdx[k] = v
			}
			pending = map[uint32]int64{}
			lastGoodEnd, lastGoodCRC = off, crc
			p.walFrames = frames
		}
	}
	p.walEnd, p.chainCRC = lastGoodEnd, lastGoodCRC
	if size > p.walEnd {
		// Drop the torn or uncommitted tail so it can never be stitched onto
		// frames we append later.
		if err := p.wal.Truncate(p.walEnd); err != nil {
			return err
		}
		return p.sync(p.wal)
	}
	return nil
}

// Checkpoint copies committed WAL frames into the database file and resets
// the WAL. Must not be called inside a transaction.
func (p *Pager) Checkpoint() error {
	if p.inTxn {
		return errors.New("pager: checkpoint inside transaction")
	}
	if len(p.walIdx) == 0 && p.walEnd == walHdrSize {
		return nil
	}
	pgnos := make([]uint32, 0, len(p.walIdx))
	for k := range p.walIdx {
		pgnos = append(pgnos, k)
	}
	sort.Slice(pgnos, func(i, j int) bool { return pgnos[i] < pgnos[j] })
	buf := make([]byte, p.ps)
	for _, pg := range pgnos {
		if _, err := p.wal.ReadAt(buf, p.walIdx[pg]); err != nil {
			return err
		}
		if _, err := p.db.WriteAt(buf, int64(pg)*int64(p.ps)); err != nil {
			return err
		}
	}
	if err := p.sync(p.db); err != nil {
		return err
	}
	// The database file is durable; now start a new WAL generation.
	ckpt := p.salt1 + 1
	p.salt1, p.salt2 = ckpt, randU32()
	if err := p.writeWalHeader(ckpt); err != nil {
		return err
	}
	if err := p.wal.Truncate(walHdrSize); err != nil {
		return err
	}
	if err := p.sync(p.wal); err != nil {
		return err
	}
	p.walIdx = map[uint32]int64{}
	return nil
}

func (p *Pager) sync(f File) error {
	if p.opt.NoSync {
		return nil
	}
	return f.Sync()
}

// ------------------------------------------------------------- page access

// Get returns a page for reading. The caller must not modify it.
func (p *Pager) Get(pgno uint32) ([]byte, error) {
	if p.inTxn {
		if b, ok := p.dirty[pgno]; ok {
			return b, nil
		}
	}
	if b, ok := p.cache[pgno]; ok {
		return b, nil
	}
	b := make([]byte, p.ps)
	if off, ok := p.walIdx[pgno]; ok {
		if _, err := p.wal.ReadAt(b, off); err != nil {
			return nil, err
		}
	} else {
		n, err := p.db.ReadAt(b, int64(pgno)*int64(p.ps))
		if err != nil && err != io.EOF {
			return nil, err
		}
		_ = n // short read past EOF leaves zeros
	}
	p.putCache(pgno, b)
	return b, nil
}

func (p *Pager) putCache(pgno uint32, b []byte) {
	if len(p.cache) >= p.opt.CacheSize {
		n := 0
		for k := range p.cache { // evict an arbitrary ~1/8 of the cache
			delete(p.cache, k)
			n++
			if n > p.opt.CacheSize/8 {
				break
			}
		}
	}
	p.cache[pgno] = b
}

// Write returns a writable copy of the page, adding it to the dirty set.
func (p *Pager) Write(pgno uint32) ([]byte, error) {
	if !p.inTxn {
		return nil, ErrNoTxn
	}
	p.gen++
	if b, ok := p.dirty[pgno]; ok {
		p.recordUndo(pgno, b, true)
		return b, nil
	}
	src, err := p.Get(pgno)
	if err != nil {
		return nil, err
	}
	b := append([]byte(nil), src...)
	p.recordUndo(pgno, nil, false)
	p.dirty[pgno] = b
	return b, nil
}

func (p *Pager) recordUndo(pgno uint32, cur []byte, wasDirty bool) {
	if !p.stmtActive {
		return
	}
	if _, ok := p.stmtUndo[pgno]; ok {
		return
	}
	e := undoEntry{wasDirty: wasDirty}
	if wasDirty {
		e.buf = append([]byte(nil), cur...)
	}
	p.stmtUndo[pgno] = e
}

// BeginStmt starts a statement savepoint inside the current transaction.
func (p *Pager) BeginStmt() {
	p.stmtActive = true
	p.stmtUndo = map[uint32]undoEntry{}
}

// EndStmt keeps the statement's changes.
func (p *Pager) EndStmt() {
	p.stmtActive = false
	p.stmtUndo = nil
}

// RollbackStmt undoes every page change made since BeginStmt.
func (p *Pager) RollbackStmt() {
	if len(p.stmtUndo) > 0 {
		p.gen++
	}
	for pg, e := range p.stmtUndo {
		if e.wasDirty {
			copy(p.dirty[pg], e.buf)
		} else {
			delete(p.dirty, pg)
		}
	}
	p.EndStmt()
}

// ------------------------------------------------------------- header data

func (p *Pager) header() []byte {
	h, err := p.Get(0)
	if err != nil {
		panic(err)
	}
	return h
}

func (p *Pager) PageCount() uint32 { return binary.LittleEndian.Uint32(p.header()[12:]) }

// Meta reads one of the user metadata slots stored in the header page.
func (p *Pager) Meta(i int) uint32 {
	return binary.LittleEndian.Uint32(p.header()[metaOffset+4*i:])
}

func (p *Pager) SetMeta(i int, v uint32) error {
	h, err := p.Write(0)
	if err != nil {
		return err
	}
	binary.LittleEndian.PutUint32(h[metaOffset+4*i:], v)
	return nil
}

// Allocate returns a zeroed page, reusing the freelist when possible.
func (p *Pager) Allocate() (uint32, []byte, error) {
	h, err := p.Write(0)
	if err != nil {
		return 0, nil, err
	}
	free := binary.LittleEndian.Uint32(h[16:])
	if free != 0 {
		fp, err := p.Write(free)
		if err != nil {
			return 0, nil, err
		}
		next := binary.LittleEndian.Uint32(fp[0:])
		binary.LittleEndian.PutUint32(h[16:], next)
		binary.LittleEndian.PutUint32(h[20:], binary.LittleEndian.Uint32(h[20:])-1)
		for i := range fp {
			fp[i] = 0
		}
		return free, fp, nil
	}
	n := binary.LittleEndian.Uint32(h[12:])
	binary.LittleEndian.PutUint32(h[12:], n+1)
	p.gen++
	b := make([]byte, p.ps)
	p.recordUndo(n, nil, false)
	p.dirty[n] = b
	return n, b, nil
}

// Free puts a page on the freelist.
func (p *Pager) Free(pgno uint32) error {
	h, err := p.Write(0)
	if err != nil {
		return err
	}
	fp, err := p.Write(pgno)
	if err != nil {
		return err
	}
	for i := range fp {
		fp[i] = 0
	}
	binary.LittleEndian.PutUint32(fp[0:], binary.LittleEndian.Uint32(h[16:]))
	binary.LittleEndian.PutUint32(h[16:], pgno)
	binary.LittleEndian.PutUint32(h[20:], binary.LittleEndian.Uint32(h[20:])+1)
	return nil
}

// FreeList returns the pages currently on the freelist (for integrity checks).
func (p *Pager) FreeList() ([]uint32, error) {
	var out []uint32
	seen := map[uint32]bool{}
	pg := binary.LittleEndian.Uint32(p.header()[16:])
	for pg != 0 {
		if seen[pg] {
			return nil, fmt.Errorf("freelist cycle at page %d", pg)
		}
		seen[pg] = true
		out = append(out, pg)
		b, err := p.Get(pg)
		if err != nil {
			return nil, err
		}
		pg = binary.LittleEndian.Uint32(b[0:])
	}
	if want := binary.LittleEndian.Uint32(p.header()[20:]); int(want) != len(out) {
		return nil, fmt.Errorf("freelist count %d but %d pages linked", want, len(out))
	}
	return out, nil
}

// ------------------------------------------------------------ transactions

func (p *Pager) InTxn() bool { return p.inTxn }

func (p *Pager) Begin() error {
	if p.inTxn {
		return errors.New("pager: transaction already active")
	}
	p.inTxn = true
	p.dirty = map[uint32][]byte{}
	return nil
}

func (p *Pager) Rollback() {
	if len(p.dirty) > 0 {
		p.gen++
	}
	p.inTxn = false
	p.dirty = nil
	p.EndStmt()
}

// Commit makes the transaction durable by appending it to the WAL.
func (p *Pager) Commit() error {
	if !p.inTxn {
		return ErrNoTxn
	}
	if len(p.dirty) == 0 {
		p.Rollback()
		return nil
	}
	pgnos := make([]uint32, 0, len(p.dirty))
	for k := range p.dirty {
		pgnos = append(pgnos, k)
	}
	sort.Slice(pgnos, func(i, j int) bool { return pgnos[i] < pgnos[j] })
	fs := p.frameSize()
	out := make([]byte, int64(len(pgnos))*fs)
	crc := p.chainCRC
	pageCount := binary.LittleEndian.Uint32(p.dirtyOrCommitted(0)[12:])
	for i, pg := range pgnos {
		f := out[int64(i)*fs : int64(i+1)*fs]
		binary.LittleEndian.PutUint32(f[0:], pg)
		if i == len(pgnos)-1 {
			binary.LittleEndian.PutUint32(f[4:], pageCount)
		}
		binary.LittleEndian.PutUint32(f[8:], p.salt1)
		binary.LittleEndian.PutUint32(f[12:], p.salt2)
		copy(f[frameHdrSize:], p.dirty[pg])
		crc = crcUpdate(crc, f[:16])
		crc = crcUpdate(crc, f[frameHdrSize:])
		binary.LittleEndian.PutUint32(f[16:], crc)
	}
	if _, err := p.wal.WriteAt(out, p.walEnd); err != nil {
		p.Rollback()
		return err
	}
	if err := p.sync(p.wal); err != nil {
		p.Rollback()
		return err
	}
	for i, pg := range pgnos {
		p.walIdx[pg] = p.walEnd + int64(i)*fs + frameHdrSize
		p.putCache(pg, p.dirty[pg])
	}
	p.walEnd += int64(len(out))
	p.walFrames += len(pgnos)
	p.chainCRC = crc
	p.inTxn = false
	p.dirty = nil
	if p.walFrames >= p.opt.CheckpointPages {
		return p.Checkpoint()
	}
	return nil
}

func (p *Pager) dirtyOrCommitted(pg uint32) []byte {
	if b, ok := p.dirty[pg]; ok {
		return b
	}
	b, _ := p.Get(pg)
	return b
}

// Close checkpoints and closes the files.
func (p *Pager) Close() error {
	if p.inTxn {
		p.Rollback()
	}
	err := p.Checkpoint()
	p.db.Close()
	p.wal.Close()
	return err
}

// Abandon closes files without checkpointing (simulates a crash in tests).
func (p *Pager) Abandon() {
	p.db.Close()
	p.wal.Close()
}
