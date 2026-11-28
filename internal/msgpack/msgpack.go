package msgpack

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sort"
)

var (
	ErrTruncated   = errors.New("msgpack: truncated input")
	ErrUnsupported = errors.New("msgpack: unsupported type")
	ErrMaxDepth    = errors.New("msgpack: max nesting depth exceeded")
)

const maxDepth = 64

// Marshal encodes a Go value into MessagePack binary format.
func Marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	if err := encodeValue(&buf, v, 0); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func encodeValue(buf *bytes.Buffer, v any, depth int) error {
	if depth > maxDepth {
		return ErrMaxDepth
	}
	if v == nil {
		buf.WriteByte(0xc0)
		return nil
	}

	switch val := v.(type) {
	case bool:
		if val {
			buf.WriteByte(0xc3)
		} else {
			buf.WriteByte(0xc2)
		}
		return nil
	case int:
		return encodeInt(buf, int64(val))
	case int8:
		return encodeInt(buf, int64(val))
	case int16:
		return encodeInt(buf, int64(val))
	case int32:
		return encodeInt(buf, int64(val))
	case int64:
		return encodeInt(buf, val)
	case uint:
		return encodeUint(buf, uint64(val))
	case uint8:
		return encodeUint(buf, uint64(val))
	case uint16:
		return encodeUint(buf, uint64(val))
	case uint32:
		return encodeUint(buf, uint64(val))
	case uint64:
		return encodeUint(buf, val)
	case float32:
		buf.WriteByte(0xca)
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], math.Float32bits(val))
		buf.Write(b[:])
		return nil
	case float64:
		buf.WriteByte(0xcb)
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], math.Float64bits(val))
		buf.Write(b[:])
		return nil
	case string:
		return encodeString(buf, val)
	case []byte:
		return encodeBytes(buf, val)
	case []any:
		return encodeArrayHeaderAndBody(buf, len(val), func(i int) any { return val[i] }, depth)
	case []string:
		return encodeArrayHeaderAndBody(buf, len(val), func(i int) any { return val[i] }, depth)
	case map[string]any:
		return encodeStringMap(buf, val, depth)
	default:
		rv := reflect.ValueOf(v)
		switch rv.Kind() {
		case reflect.Pointer:
			if rv.IsNil() {
				buf.WriteByte(0xc0)
				return nil
			}
			return encodeValue(buf, rv.Elem().Interface(), depth+1)
		case reflect.Slice, reflect.Array:
			n := rv.Len()
			return encodeArrayHeaderAndBody(buf, n, func(i int) any { return rv.Index(i).Interface() }, depth)
		case reflect.Map:
			if rv.Type().Key().Kind() == reflect.String {
				m := make(map[string]any, rv.Len())
				iter := rv.MapRange()
				for iter.Next() {
					m[iter.Key().String()] = iter.Value().Interface()
				}
				return encodeStringMap(buf, m, depth)
			}
		}
		return fmt.Errorf("%w: %T", ErrUnsupported, v)
	}
}

func encodeInt(buf *bytes.Buffer, n int64) error {
	if n >= 0 {
		return encodeUint(buf, uint64(n))
	}
	if n >= -32 {
		buf.WriteByte(byte(int8(n)))
		return nil
	}
	if n >= math.MinInt8 {
		buf.WriteByte(0xd0)
		buf.WriteByte(byte(int8(n)))
		return nil
	}
	if n >= math.MinInt16 {
		buf.WriteByte(0xd1)
		var b [2]byte
		binary.BigEndian.PutUint16(b[:], uint16(int16(n)))
		buf.Write(b[:])
		return nil
	}
	if n >= math.MinInt32 {
		buf.WriteByte(0xd2)
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], uint32(int32(n)))
		buf.Write(b[:])
		return nil
	}
	buf.WriteByte(0xd3)
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(n))
	buf.Write(b[:])
	return nil
}

func encodeUint(buf *bytes.Buffer, n uint64) error {
	if n <= 0x7f {
		buf.WriteByte(byte(n))
		return nil
	}
	if n <= math.MaxUint8 {
		buf.WriteByte(0xcc)
		buf.WriteByte(byte(n))
		return nil
	}
	if n <= math.MaxUint16 {
		buf.WriteByte(0xcd)
		var b [2]byte
		binary.BigEndian.PutUint16(b[:], uint16(n))
		buf.Write(b[:])
		return nil
	}
	if n <= math.MaxUint32 {
		buf.WriteByte(0xce)
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], uint32(n))
		buf.Write(b[:])
		return nil
	}
	buf.WriteByte(0xcf)
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], n)
	buf.Write(b[:])
	return nil
}

func encodeString(buf *bytes.Buffer, s string) error {
	n := len(s)
	if n <= 31 {
		buf.WriteByte(0xa0 | byte(n))
	} else if n <= math.MaxUint8 {
		buf.WriteByte(0xd9)
		buf.WriteByte(byte(n))
	} else if n <= math.MaxUint16 {
		buf.WriteByte(0xda)
		var b [2]byte
		binary.BigEndian.PutUint16(b[:], uint16(n))
		buf.Write(b[:])
	} else {
		buf.WriteByte(0xdb)
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], uint32(n))
		buf.Write(b[:])
	}
	buf.WriteString(s)
	return nil
}

func encodeBytes(buf *bytes.Buffer, p []byte) error {
	n := len(p)
	if n <= math.MaxUint8 {
		buf.WriteByte(0xc4)
		buf.WriteByte(byte(n))
	} else if n <= math.MaxUint16 {
		buf.WriteByte(0xc5)
		var b [2]byte
		binary.BigEndian.PutUint16(b[:], uint16(n))
		buf.Write(b[:])
	} else {
		buf.WriteByte(0xc6)
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], uint32(n))
		buf.Write(b[:])
	}
	buf.Write(p)
	return nil
}

func encodeArrayHeaderAndBody(buf *bytes.Buffer, n int, at func(int) any, depth int) error {
	if n <= 15 {
		buf.WriteByte(0x90 | byte(n))
	} else if n <= math.MaxUint16 {
		buf.WriteByte(0xdc)
		var b [2]byte
		binary.BigEndian.PutUint16(b[:], uint16(n))
		buf.Write(b[:])
	} else {
		buf.WriteByte(0xdd)
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], uint32(n))
		buf.Write(b[:])
	}
	for i := 0; i < n; i++ {
		if err := encodeValue(buf, at(i), depth+1); err != nil {
			return err
		}
	}
	return nil
}

func encodeStringMap(buf *bytes.Buffer, m map[string]any, depth int) error {
	n := len(m)
	if n <= 15 {
		buf.WriteByte(0x80 | byte(n))
	} else if n <= math.MaxUint16 {
		buf.WriteByte(0xde)
		var b [2]byte
		binary.BigEndian.PutUint16(b[:], uint16(n))
		buf.Write(b[:])
	} else {
		buf.WriteByte(0xdf)
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], uint32(n))
		buf.Write(b[:])
	}
	// Deterministic key ordering for reproducible output.
	keys := make([]string, 0, n)
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if err := encodeString(buf, k); err != nil {
			return err
		}
		if err := encodeValue(buf, m[k], depth+1); err != nil {
			return err
		}
	}
	return nil
}

// Unmarshal decodes a MessagePack payload into standard Go values
// (nil, bool, int64, uint64, float64, string, []byte, []any, map[string]any).
func Unmarshal(data []byte) (any, error) {
	d := decoder{data: data}
	val, err := d.decode(0)
	if err != nil {
		return nil, err
	}
	return val, nil
}

type decoder struct {
	data []byte
	pos  int
}

func (d *decoder) readByte() (byte, error) {
	if d.pos >= len(d.data) {
		return 0, ErrTruncated
	}
	b := d.data[d.pos]
	d.pos++
	return b, nil
}

func (d *decoder) readBytes(n int) ([]byte, error) {
	if n < 0 || d.pos+n > len(d.data) {
		return nil, ErrTruncated
	}
	s := d.data[d.pos : d.pos+n]
	d.pos += n
	return s, nil
}

func (d *decoder) readUint16() (uint16, error) {
	b, err := d.readBytes(2)
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint16(b), nil
}

func (d *decoder) readUint32() (uint32, error) {
	b, err := d.readBytes(4)
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint32(b), nil
}

func (d *decoder) readUint64() (uint64, error) {
	b, err := d.readBytes(8)
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint64(b), nil
}

func (d *decoder) decode(depth int) (any, error) {
	if depth > maxDepth {
		return nil, ErrMaxDepth
	}
	tag, err := d.readByte()
	if err != nil {
		return nil, err
	}

	// Positive fixint (0x00..0x7f)
	if tag <= 0x7f {
		return int64(tag), nil
	}
	// Fixmap (0x80..0x8f)
	if tag >= 0x80 && tag <= 0x8f {
		return d.decodeMap(int(tag&0x0f), depth)
	}
	// Fixarray (0x90..0x9f)
	if tag >= 0x90 && tag <= 0x9f {
		return d.decodeArray(int(tag&0x0f), depth)
	}
	// Fixstr (0xa0..0xbf)
	if tag >= 0xa0 && tag <= 0xbf {
		b, err := d.readBytes(int(tag & 0x1f))
		if err != nil {
			return nil, err
		}
		return string(b), nil
	}
	// Negative fixint (0xe0..0xff)
	if tag >= 0xe0 {
		return int64(int8(tag)), nil
	}

	switch tag {
	case 0xc0:
		return nil, nil
	case 0xc1:
		return nil, fmt.Errorf("msgpack: invalid tag 0xc1")
	case 0xc2:
		return false, nil
	case 0xc3:
		return true, nil
	case 0xc4:
		n, err := d.readByte()
		if err != nil {
			return nil, err
		}
		b, err := d.readBytes(int(n))
		if err != nil {
			return nil, err
		}
		out := make([]byte, len(b))
		copy(out, b)
		return out, nil
	case 0xc5:
		n, err := d.readUint16()
		if err != nil {
			return nil, err
		}
		b, err := d.readBytes(int(n))
		if err != nil {
			return nil, err
		}
		out := make([]byte, len(b))
		copy(out, b)
		return out, nil
	case 0xc6:
		n, err := d.readUint32()
		if err != nil {
			return nil, err
		}
		if n > uint32(len(d.data)-d.pos) {
			return nil, ErrTruncated
		}
		b, err := d.readBytes(int(n))
		if err != nil {
			return nil, err
		}
		out := make([]byte, len(b))
		copy(out, b)
		return out, nil
	case 0xc7: // ext8
		n, err := d.readByte()
		if err != nil {
			return nil, err
		}
		if _, err := d.readByte(); err != nil { // type
			return nil, err
		}
		b, err := d.readBytes(int(n))
		if err != nil {
			return nil, err
		}
		out := make([]byte, len(b))
		copy(out, b)
		return out, nil
	case 0xc8: // ext16
		n, err := d.readUint16()
		if err != nil {
			return nil, err
		}
		if _, err := d.readByte(); err != nil {
			return nil, err
		}
		b, err := d.readBytes(int(n))
		if err != nil {
			return nil, err
		}
		out := make([]byte, len(b))
		copy(out, b)
		return out, nil
	case 0xc9: // ext32
		n, err := d.readUint32()
		if err != nil {
			return nil, err
		}
		if _, err := d.readByte(); err != nil {
			return nil, err
		}
		if n > uint32(len(d.data)-d.pos) {
			return nil, ErrTruncated
		}
		b, err := d.readBytes(int(n))
		if err != nil {
			return nil, err
		}
		out := make([]byte, len(b))
		copy(out, b)
		return out, nil
	case 0xca:
		u, err := d.readUint32()
		if err != nil {
			return nil, err
		}
		return float64(math.Float32frombits(u)), nil
	case 0xcb:
		u, err := d.readUint64()
		if err != nil {
			return nil, err
		}
		return math.Float64frombits(u), nil
	case 0xcc:
		u, err := d.readByte()
		if err != nil {
			return nil, err
		}
		return int64(u), nil
	case 0xcd:
		u, err := d.readUint16()
		if err != nil {
			return nil, err
		}
		return int64(u), nil
	case 0xce:
		u, err := d.readUint32()
		if err != nil {
			return nil, err
		}
		return int64(u), nil
	case 0xcf:
		u, err := d.readUint64()
		if err != nil {
			return nil, err
		}
		if u <= math.MaxInt64 {
			return int64(u), nil
		}
		return u, nil
	case 0xd0:
		u, err := d.readByte()
		if err != nil {
			return nil, err
		}
		return int64(int8(u)), nil
	case 0xd1:
		u, err := d.readUint16()
		if err != nil {
			return nil, err
		}
		return int64(int16(u)), nil
	case 0xd2:
		u, err := d.readUint32()
		if err != nil {
			return nil, err
		}
		return int64(int32(u)), nil
	case 0xd3:
		u, err := d.readUint64()
		if err != nil {
			return nil, err
		}
		return int64(u), nil
	case 0xd4: // fixext1
		_, err := d.readBytes(2)
		return nil, err
	case 0xd5: // fixext2
		_, err := d.readBytes(3)
		return nil, err
	case 0xd6: // fixext4
		_, err := d.readBytes(5)
		return nil, err
	case 0xd7: // fixext8
		_, err := d.readBytes(9)
		return nil, err
	case 0xd8: // fixext16
		_, err := d.readBytes(17)
		return nil, err
	case 0xd9:
		n, err := d.readByte()
		if err != nil {
			return nil, err
		}
		b, err := d.readBytes(int(n))
		if err != nil {
			return nil, err
		}
		return string(b), nil
	case 0xda:
		n, err := d.readUint16()
		if err != nil {
			return nil, err
		}
		b, err := d.readBytes(int(n))
		if err != nil {
			return nil, err
		}
		return string(b), nil
	case 0xdb:
		n, err := d.readUint32()
		if err != nil {
			return nil, err
		}
		if n > uint32(len(d.data)-d.pos) {
			return nil, ErrTruncated
		}
		b, err := d.readBytes(int(n))
		if err != nil {
			return nil, err
		}
		return string(b), nil
	case 0xdc:
		n, err := d.readUint16()
		if err != nil {
			return nil, err
		}
		return d.decodeArray(int(n), depth)
	case 0xdd:
		n, err := d.readUint32()
		if err != nil {
			return nil, err
		}
		if n > uint32(len(d.data)-d.pos) {
			return nil, ErrTruncated
		}
		return d.decodeArray(int(n), depth)
	case 0xde:
		n, err := d.readUint16()
		if err != nil {
			return nil, err
		}
		return d.decodeMap(int(n), depth)
	case 0xdf:
		n, err := d.readUint32()
		if err != nil {
			return nil, err
		}
		if n > uint32(len(d.data)-d.pos) {
			return nil, ErrTruncated
		}
		return d.decodeMap(int(n), depth)
	default:
		return nil, fmt.Errorf("msgpack: unhandled tag 0x%02x", tag)
	}
}

func (d *decoder) decodeArray(n int, depth int) ([]any, error) {
	if n > len(d.data)-d.pos {
		return nil, ErrTruncated
	}
	arr := make([]any, n)
	for i := 0; i < n; i++ {
		v, err := d.decode(depth + 1)
		if err != nil {
			return nil, err
		}
		arr[i] = v
	}
	return arr, nil
}

func (d *decoder) decodeMap(n int, depth int) (map[string]any, error) {
	if n*2 > len(d.data)-d.pos {
		return nil, ErrTruncated
	}
	m := make(map[string]any, n)
	for i := 0; i < n; i++ {
		k, err := d.decode(depth + 1)
		if err != nil {
			return nil, err
		}
		v, err := d.decode(depth + 1)
		if err != nil {
			return nil, err
		}
		switch ks := k.(type) {
		case string:
			m[ks] = v
		default:
			m[fmt.Sprint(k)] = v
		}
	}
	return m, nil
}
