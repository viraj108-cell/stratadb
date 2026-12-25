// Package record defines SQL values with SQLite semantics and their on-disk
// encodings.
package record

import (
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
	"strings"
)

type Kind uint8

const (
	Null Kind = iota
	Int
	Real
	Text
	Blob
)

// Value is a dynamically typed SQL value.
type Value struct {
	K Kind
	I int64
	F float64
	S string // Text or Blob bytes
}

var NullValue = Value{}

func IntV(i int64) Value    { return Value{K: Int, I: i} }
func RealV(f float64) Value { return Value{K: Real, F: f} }
func TextV(s string) Value  { return Value{K: Text, S: s} }
func BoolV(b bool) Value {
	if b {
		return IntV(1)
	}
	return IntV(0)
}

func (v Value) IsNull() bool { return v.K == Null }

func (v Value) String() string {
	switch v.K {
	case Null:
		return "NULL"
	case Int:
		return strconv.FormatInt(v.I, 10)
	case Real:
		return FormatReal(v.F)
	default:
		return v.S
	}
}

// FormatReal mimics SQLite's text conversion of a REAL ("%!.15g").
func FormatReal(f float64) string {
	if math.IsInf(f, 1) {
		return "Inf"
	}
	if math.IsInf(f, -1) {
		return "-Inf"
	}
	s := strconv.FormatFloat(f, 'g', 15, 64)
	if !strings.ContainsAny(s, ".eEnN") {
		s += ".0"
	}
	if i := strings.Index(s, "e"); i >= 0 {
		mant, exp := s[:i], s[i+1:]
		if !strings.Contains(mant, ".") {
			mant += ".0"
		}
		if exp[0] == '+' {
			exp = exp[1:]
		}
		exp = strings.TrimLeft(exp, "0")
		if strings.HasPrefix(exp, "-") {
			exp = "-" + strings.TrimLeft(exp[1:], "0")
		} else {
			exp = "+" + exp
		}
		s = mant + "e" + exp
	}
	return s
}

// ------------------------------------------------------------ conversions

// numericPrefix parses the longest numeric prefix of s, as SQLite does when
// text is used in arithmetic. ok reports whether the whole string was numeric.
func numericPrefix(s string) (Value, bool) {
	t := strings.TrimSpace(s)
	if t == "" {
		return IntV(0), false
	}
	if i, err := strconv.ParseInt(t, 10, 64); err == nil {
		return IntV(i), true
	}
	if f, err := strconv.ParseFloat(t, 64); err == nil && !strings.ContainsAny(t, "xXnNiI_") {
		return RealV(f), true
	}
	// longest valid prefix
	end := 0
	i := 0
	if i < len(t) && (t[i] == '+' || t[i] == '-') {
		i++
	}
	digits := false
	for i < len(t) && t[i] >= '0' && t[i] <= '9' {
		i++
		digits = true
		end = i
	}
	isReal := false
	if i < len(t) && t[i] == '.' {
		i++
		for i < len(t) && t[i] >= '0' && t[i] <= '9' {
			i++
			digits = true
			end = i
			isReal = true
		}
	}
	if digits && i < len(t) && (t[i] == 'e' || t[i] == 'E') {
		j := i + 1
		if j < len(t) && (t[j] == '+' || t[j] == '-') {
			j++
		}
		if j < len(t) && t[j] >= '0' && t[j] <= '9' {
			for j < len(t) && t[j] >= '0' && t[j] <= '9' {
				j++
			}
			end = j
			isReal = true
		}
	}
	if !digits {
		return IntV(0), false
	}
	p := t[:end]
	if !isReal {
		if i, err := strconv.ParseInt(p, 10, 64); err == nil {
			return IntV(i), false
		}
	}
	f, _ := strconv.ParseFloat(p, 64)
	return RealV(f), false
}

// ToNumeric converts a value for use in arithmetic.
func ToNumeric(v Value) Value {
	switch v.K {
	case Int, Real, Null:
		return v
	default:
		n, _ := numericPrefix(v.S)
		return n
	}
}

// ToFloat returns v as float64 (after numeric conversion).
func ToFloat(v Value) float64 {
	n := ToNumeric(v)
	if n.K == Int {
		return float64(n.I)
	}
	return n.F
}

// ToInt returns v as int64 (after numeric conversion, truncating reals).
func ToInt(v Value) int64 {
	n := ToNumeric(v)
	if n.K == Int {
		return n.I
	}
	return realToInt(n.F)
}

func realToInt(f float64) int64 {
	if math.IsNaN(f) {
		return 0
	}
	if f >= 9.223372036854775807e18 {
		return math.MaxInt64
	}
	if f <= -9.223372036854775808e18 {
		return math.MinInt64
	}
	return int64(f)
}

// Truth implements SQL truthiness: returns (value, isNull).
func Truth(v Value) (bool, bool) {
	switch v.K {
	case Null:
		return false, true
	case Int:
		return v.I != 0, false
	case Real:
		return v.F != 0, false
	default:
		return ToFloat(v) != 0, false
	}
}

// ------------------------------------------------------------ affinity

type Affinity uint8

const (
	AffBlob Affinity = iota // "none"
	AffText
	AffNumeric
	AffInteger
	AffReal
)

// AffinityOf derives column affinity from a declared type, per SQLite rules.
func AffinityOf(decl string) Affinity {
	d := strings.ToUpper(decl)
	switch {
	case strings.Contains(d, "INT"):
		return AffInteger
	case strings.Contains(d, "CHAR"), strings.Contains(d, "CLOB"), strings.Contains(d, "TEXT"):
		return AffText
	case strings.Contains(d, "BLOB"), d == "":
		return AffBlob
	case strings.Contains(d, "REAL"), strings.Contains(d, "FLOA"), strings.Contains(d, "DOUB"):
		return AffReal
	default:
		return AffNumeric
	}
}

// ApplyAffinity converts a value being stored in (or compared against) a
// column of the given affinity.
func ApplyAffinity(v Value, a Affinity) Value {
	switch a {
	case AffText:
		if v.K == Int || v.K == Real {
			return TextV(v.String())
		}
	case AffNumeric, AffInteger, AffReal:
		if v.K == Text {
			n, ok := numericPrefix(v.S)
			if !ok {
				return v
			}
			v = n
		}
		if v.K == Real && a != AffReal {
			if v.F == math.Trunc(v.F) && math.Abs(v.F) < 9.2e18 {
				return IntV(int64(v.F))
			}
		}
		if v.K == Int && a == AffReal {
			return RealV(float64(v.I))
		}
	}
	return v
}

// ------------------------------------------------------------ comparison

func typeRank(k Kind) int {
	switch k {
	case Null:
		return 0
	case Int, Real:
		return 1
	case Text:
		return 2
	default:
		return 3
	}
}

// Compare orders values the way SQLite does with BINARY collation:
// NULL < numbers < text < blob. NULLs compare equal to each other here,
// which is what ORDER BY, DISTINCT and indexes need.
func Compare(a, b Value) int {
	ra, rb := typeRank(a.K), typeRank(b.K)
	if ra != rb {
		if ra < rb {
			return -1
		}
		return 1
	}
	switch ra {
	case 0:
		return 0
	case 1:
		if a.K == Int && b.K == Int {
			switch {
			case a.I < b.I:
				return -1
			case a.I > b.I:
				return 1
			}
			return 0
		}
		fa, fb := ToFloat(a), ToFloat(b)
		switch {
		case fa < fb:
			return -1
		case fa > fb:
			return 1
		}
		// equal as floats: break ties exactly for large ints
		if a.K == Int && b.K == Real {
			return cmpIntReal(a.I, b.F)
		}
		if a.K == Real && b.K == Int {
			return -cmpIntReal(b.I, a.F)
		}
		return 0
	default:
		return strings.Compare(a.S, b.S)
	}
}

func cmpIntReal(i int64, f float64) int {
	if f >= 9.223372036854775807e18 {
		return -1
	}
	if f < -9.223372036854775808e18 {
		return 1
	}
	fi := int64(f)
	switch {
	case i < fi:
		return -1
	case i > fi:
		return 1
	}
	frac := f - float64(fi)
	switch {
	case frac > 0:
		return -1
	case frac < 0:
		return 1
	}
	return 0
}

// ------------------------------------------------------------ row encoding

// EncodeRow serializes a row: per value a kind byte then payload.
func EncodeRow(vals []Value) []byte {
	out := make([]byte, 0, 16*len(vals))
	var tmp [binary.MaxVarintLen64]byte
	for _, v := range vals {
		out = append(out, byte(v.K))
		switch v.K {
		case Int:
			n := binary.PutVarint(tmp[:], v.I)
			out = append(out, tmp[:n]...)
		case Real:
			out = binary.LittleEndian.AppendUint64(out, math.Float64bits(v.F))
		case Text, Blob:
			n := binary.PutUvarint(tmp[:], uint64(len(v.S)))
			out = append(out, tmp[:n]...)
			out = append(out, v.S...)
		}
	}
	return out
}

func DecodeRow(b []byte) ([]Value, error) {
	out := make([]Value, 0, 8)
	return decodeRow(b, out)
}

// DecodeRowInto decodes into dst (which must be long enough) and returns
// how many values it held, avoiding an allocation per row.
func DecodeRowInto(dst []Value, b []byte) (int, error) {
	out, err := decodeRow(b, dst[:0:len(dst)])
	if err != nil {
		return 0, err
	}
	if len(out) > len(dst) {
		return 0, fmt.Errorf("record: row has %d values, expected at most %d", len(out), len(dst))
	}
	return len(out), nil
}

func decodeRow(b []byte, out []Value) ([]Value, error) {
	for len(b) > 0 {
		k := Kind(b[0])
		b = b[1:]
		switch k {
		case Null:
			out = append(out, NullValue)
		case Int:
			i, n := binary.Varint(b)
			if n <= 0 {
				return nil, fmt.Errorf("record: bad varint")
			}
			out = append(out, IntV(i))
			b = b[n:]
		case Real:
			if len(b) < 8 {
				return nil, fmt.Errorf("record: short real")
			}
			out = append(out, RealV(math.Float64frombits(binary.LittleEndian.Uint64(b))))
			b = b[8:]
		case Text, Blob:
			l, n := binary.Uvarint(b)
			if n <= 0 || uint64(len(b)-n) < l {
				return nil, fmt.Errorf("record: bad text length")
			}
			out = append(out, Value{K: k, S: string(b[n : n+int(l)])})
			b = b[n+int(l):]
		default:
			return nil, fmt.Errorf("record: bad kind %d", k)
		}
	}
	return out, nil
}

// ------------------------------------------------------------ key encoding

// EncodeKey produces a byte string whose bytewise order matches Compare
// order of the tuple of values (used for index and rowid keys).
func EncodeKey(dst []byte, vals ...Value) []byte {
	for _, v := range vals {
		switch v.K {
		case Null:
			dst = append(dst, 0x05)
		case Int, Real:
			dst = append(dst, 0x10)
			f := ToFloat(v)
			bits := math.Float64bits(f)
			if f >= 0 || (f == 0) {
				bits ^= 1 << 63
			} else {
				bits = ^bits
			}
			if f == 0 { // +0 and -0 must encode the same
				bits = 1 << 63
			}
			dst = binary.BigEndian.AppendUint64(dst, bits)
			// tiebreak for ints that collide as floats
			var exact int64
			if v.K == Int {
				exact = v.I - realToInt(f)
			}
			dst = binary.BigEndian.AppendUint64(dst, uint64(exact)^(1<<63))
		case Text:
			dst = append(dst, 0x20)
			dst = appendEscaped(dst, v.S)
		case Blob:
			dst = append(dst, 0x30)
			dst = appendEscaped(dst, v.S)
		}
	}
	return dst
}

func appendEscaped(dst []byte, s string) []byte {
	for i := 0; i < len(s); i++ {
		c := s[i]
		dst = append(dst, c)
		if c == 0 {
			dst = append(dst, 0xff)
		}
	}
	return append(dst, 0, 0)
}

// RowidKey encodes an int64 rowid as 8 order-preserving bytes.
func RowidKey(id int64) []byte {
	return binary.BigEndian.AppendUint64(nil, uint64(id)^(1<<63))
}

func RowidFromKey(k []byte) int64 {
	return int64(binary.BigEndian.Uint64(k) ^ (1 << 63))
}

// DecodeKeyValue decodes the first value of an EncodeKey byte string and
// returns it with the number of bytes consumed. Numbers come back as Real
// unless they are integral, in which case they come back as Int.
func DecodeKeyValue(b []byte) (Value, int) {
	switch b[0] {
	case 0x05:
		return NullValue, 1
	case 0x10:
		bits := binary.BigEndian.Uint64(b[1:9])
		if bits&(1<<63) != 0 {
			bits ^= 1 << 63
		} else {
			bits = ^bits
		}
		f := math.Float64frombits(bits)
		exact := int64(binary.BigEndian.Uint64(b[9:17]) ^ (1 << 63))
		if f == math.Trunc(f) && math.Abs(f) < 9.3e18 {
			return IntV(realToInt(f) + exact), 17
		}
		return RealV(f), 17
	default:
		kind := Text
		if b[0] == 0x30 {
			kind = Blob
		}
		var out []byte
		i := 1
		for i < len(b) {
			if b[i] == 0 {
				if i+1 < len(b) && b[i+1] == 0xff {
					out = append(out, 0)
					i += 2
					continue
				}
				i += 2
				break
			}
			out = append(out, b[i])
			i++
		}
		return Value{K: kind, S: string(out)}, i
	}
}

// RowidFromIndexKey extracts the trailing rowid of an index key.
func RowidFromIndexKey(k []byte) int64 {
	v, _ := DecodeKeyValue(k[len(k)-17:])
	return v.I
}
