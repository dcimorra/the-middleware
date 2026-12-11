package esphome

import (
	"encoding/binary"
	"errors"
	"math"
)

// The few protobuf wire rules the native API needs, by hand: varints,
// fixed32 (keys and floats), and length-delimited strings, bytes and nested
// messages. Field numbers come from ESPHome's api.proto; each message that
// is built or read here names the ones it uses.

const (
	wireVarint  = 0
	wireFixed64 = 1
	wireBytes   = 2
	wireFixed32 = 5
)

type pbuf []byte

func (b *pbuf) tag(field, wire int) { *b = binary.AppendUvarint(*b, uint64(field)<<3|uint64(wire)) }

func (b *pbuf) uint(field int, v uint64) {
	if v == 0 {
		return // proto3: the zero value is no field
	}
	b.tag(field, wireVarint)
	*b = binary.AppendUvarint(*b, v)
}

func (b *pbuf) bool(field int, v bool) {
	if v {
		b.uint(field, 1)
	}
}

// sint is zigzag, for sint32 fields.
func (b *pbuf) sint(field int, v int64) { b.uint(field, uint64(v<<1^v>>63)) }

func (b *pbuf) fixed32(field int, v uint32) {
	b.tag(field, wireFixed32)
	*b = binary.LittleEndian.AppendUint32(*b, v)
}

func (b *pbuf) float(field int, v float32) {
	if v == 0 {
		return
	}
	b.fixed32(field, math.Float32bits(v))
}

func (b *pbuf) bytes(field int, v []byte) {
	if len(v) == 0 {
		return
	}
	b.tag(field, wireBytes)
	*b = binary.AppendUvarint(*b, uint64(len(v)))
	*b = append(*b, v...)
}

func (b *pbuf) str(field int, v string) { b.bytes(field, []byte(v)) }

// field is one field read from a message.
type field struct {
	num  int
	wire int
	v    uint64 // varint and fixed values
	data []byte // length-delimited values
}

func (f field) str() string    { return string(f.data) }
func (f field) f32() float32   { return math.Float32frombits(uint32(f.v)) }
func (f field) sint() int64    { return int64(f.v>>1) ^ -int64(f.v&1) }
func (f field) boolean() bool  { return f.v != 0 }
func (f field) u32() uint32    { return uint32(f.v) }
func (f field) isBytes() bool  { return f.wire == wireBytes }
func (f field) isScalar() bool { return f.wire != wireBytes }

var errPB = errors.New("esphome: malformed message")

// fields splits a message into its fields, in order.
func fields(msg []byte) ([]field, error) {
	var out []field
	for len(msg) > 0 {
		key, n := binary.Uvarint(msg)
		if n <= 0 {
			return nil, errPB
		}
		msg = msg[n:]
		f := field{num: int(key >> 3), wire: int(key & 7)}
		switch f.wire {
		case wireVarint:
			v, n := binary.Uvarint(msg)
			if n <= 0 {
				return nil, errPB
			}
			f.v, msg = v, msg[n:]
		case wireFixed64:
			if len(msg) < 8 {
				return nil, errPB
			}
			f.v, msg = binary.LittleEndian.Uint64(msg), msg[8:]
		case wireFixed32:
			if len(msg) < 4 {
				return nil, errPB
			}
			f.v, msg = uint64(binary.LittleEndian.Uint32(msg)), msg[4:]
		case wireBytes:
			l, n := binary.Uvarint(msg)
			if n <= 0 || uint64(len(msg)-n) < l {
				return nil, errPB
			}
			f.data, msg = msg[n:n+int(l)], msg[n+int(l):]
		default:
			return nil, errPB
		}
		out = append(out, f)
	}
	return out, nil
}
