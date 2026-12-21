package pager

import (
	"io"
	"os"
	"sync"
)

// File is the minimal file interface the pager needs. It exists so tests can
// swap in an in-memory file that simulates losing unsynced writes on a crash.
type File interface {
	ReadAt(p []byte, off int64) (int, error)
	WriteAt(p []byte, off int64) (int, error)
	Sync() error
	Truncate(size int64) error
	Size() (int64, error)
	Close() error
}

// OSFile wraps *os.File.
type OSFile struct{ f *os.File }

func OpenOSFile(path string) (*OSFile, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	return &OSFile{f: f}, nil
}

func (o *OSFile) ReadAt(p []byte, off int64) (int, error)  { return o.f.ReadAt(p, off) }
func (o *OSFile) WriteAt(p []byte, off int64) (int, error) { return o.f.WriteAt(p, off) }
func (o *OSFile) Sync() error                              { return o.f.Sync() }
func (o *OSFile) Truncate(n int64) error                   { return o.f.Truncate(n) }
func (o *OSFile) Close() error                             { return o.f.Close() }
func (o *OSFile) Size() (int64, error) {
	st, err := o.f.Stat()
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

// MemFile is an in-memory File that models a disk with a volatile write
// cache. It keeps the durable image (synced) and a log of writes since the
// last Sync. CrashRandom rebuilds the file as a power cut would leave it: the
// synced image plus an arbitrary subset of the later writes, at sector
// granularity, so writes can be torn and reordered.
type MemFile struct {
	mu      sync.Mutex
	data    []byte
	synced  []byte
	pending []pendingOp
	// DropSyncs makes Sync a no-op, as if the machine died before the
	// fsync reached the disk.
	DropSyncs bool
	// Disk is the power state shared by every file on the same machine.
	Disk *Disk
}

// Disk is shared by the files of one simulated machine so a power cut hits
// all of them at the same instant.
type Disk struct {
	// Ops counts mutating calls (writes, syncs, truncates) across files.
	Ops int
	// DieAt, if > 0, cuts the power once Ops reaches it.
	DieAt int
	// Dead makes every mutation a silent no-op: the power is gone, the
	// process just has not noticed yet.
	Dead bool
}

type pendingOp struct {
	off      int64
	data     []byte
	truncate bool
	size     int64
}

func NewMemFile() *MemFile { return &MemFile{Disk: &Disk{}} }

// NewMemFileOn creates a file on an existing simulated disk.
func NewMemFileOn(d *Disk) *MemFile { return &MemFile{Disk: d} }

func (m *MemFile) tick() bool {
	d := m.Disk
	if d.Dead {
		return true
	}
	d.Ops++
	if d.DieAt > 0 && d.Ops >= d.DieAt {
		d.Dead = true
	}
	return d.Dead
}

func (m *MemFile) ReadAt(p []byte, off int64) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if off >= int64(len(m.data)) {
		return 0, io.EOF
	}
	n := copy(p, m.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func grow(b []byte, n int64) []byte {
	if n <= int64(len(b)) {
		return b
	}
	if n <= int64(cap(b)) {
		old := len(b)
		b = b[:n]
		for i := old; i < len(b); i++ {
			b[i] = 0
		}
		return b
	}
	nb := make([]byte, n, n+n/2)
	copy(nb, b)
	return nb
}

func (m *MemFile) WriteAt(p []byte, off int64) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tick() {
		return len(p), nil
	}
	m.data = grow(m.data, off+int64(len(p)))
	copy(m.data[off:], p)
	m.pending = append(m.pending, pendingOp{off: off, data: append([]byte(nil), p...)})
	return len(p), nil
}

func (m *MemFile) Sync() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tick() || m.DropSyncs {
		return nil
	}
	// Apply only what changed since the last sync.
	for _, op := range m.pending {
		if op.truncate {
			if op.size < int64(len(m.synced)) {
				m.synced = m.synced[:op.size]
			} else {
				m.synced = grow(m.synced, op.size)
			}
			continue
		}
		m.synced = grow(m.synced, op.off+int64(len(op.data)))
		copy(m.synced[op.off:], op.data)
	}
	m.pending = nil
	return nil
}

func (m *MemFile) Truncate(n int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tick() {
		return nil
	}
	if n < int64(len(m.data)) {
		m.data = m.data[:n]
	} else {
		m.data = grow(m.data, n)
	}
	m.pending = append(m.pending, pendingOp{truncate: true, size: n})
	return nil
}

func (m *MemFile) Size() (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return int64(len(m.data)), nil
}

func (m *MemFile) Close() error { return nil }

// Crash keeps exactly the synced image plus the first keepUnsynced bytes of
// unsynced appended data (a torn tail).
func (m *MemFile) Crash(keepUnsynced int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := append([]byte(nil), m.synced...)
	if keepUnsynced > 0 && len(m.data) > len(m.synced) {
		keep := len(m.synced) + keepUnsynced
		if keep > len(m.data) {
			keep = len(m.data)
		}
		out = append(out, m.data[len(m.synced):keep]...)
	}
	m.reset(out)
}

// SectorSize is the granularity at which unsynced writes survive or vanish.
const SectorSize = 512

// CrashRandom simulates a power cut: every unsynced write survives sector by
// sector with probability p (independently), and each unsynced truncate
// takes effect with probability p.
func (m *MemFile) CrashRandom(p float64, rnd func() float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := append([]byte(nil), m.synced...)
	for _, op := range m.pending {
		if op.truncate {
			if rnd() < p && op.size < int64(len(out)) {
				out = out[:op.size]
			}
			continue
		}
		for s := int64(0); s < int64(len(op.data)); s += SectorSize {
			e := s + SectorSize
			if e > int64(len(op.data)) {
				e = int64(len(op.data))
			}
			if rnd() < p {
				out = grow(out, op.off+e)
				copy(out[op.off+s:], op.data[s:e])
			}
		}
	}
	m.reset(out)
}

func (m *MemFile) reset(img []byte) {
	m.data = img
	m.synced = append([]byte(nil), img...)
	m.pending = nil
	m.DropSyncs = false
}

// PowerOn clears a power cut (call after CrashRandom on every file).
func (d *Disk) PowerOn() { d.Dead, d.DieAt = false, 0 }

// Clone copies the durable state (for saving a failing case).
func (m *MemFile) Bytes() []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]byte(nil), m.data...)
}

// Clone copies the file onto another simulated disk (used to verify a
// crashed image without disturbing it).
func (m *MemFile) Clone(d *Disk) *MemFile {
	m.mu.Lock()
	defer m.mu.Unlock()
	return &MemFile{Disk: d, data: append([]byte(nil), m.data...), synced: append([]byte(nil), m.data...)}
}
