package dnsprov

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"strings"
)

// The DNS wire format, as much of it as a query and an update need: names
// written uncompressed, and read with compression pointers followed.
// Written against RFC 1035, 2136 and 8945 with no library, as the rest of
// the core is.

// DNS record types and classes used here.
const (
	typeA     = 1
	typeCNAME = 5
	typeSOA   = 6
	typeTXT   = 16
	typeAAAA  = 28
	typeTSIG  = 250
	classIN   = 1
	classNONE = 254
	classANY  = 255
)

var typeCodes = map[string]uint16{"A": typeA, "AAAA": typeAAAA, "CNAME": typeCNAME, "TXT": typeTXT, "SOA": typeSOA}

func typeCode(typ string) (uint16, error) {
	c, ok := typeCodes[strings.ToUpper(typ)]
	if !ok {
		return 0, fmt.Errorf("dns: record type %q is not supported", typ)
	}
	return c, nil
}

// appendName writes name in wire form, lower-case and uncompressed (TSIG
// signs names in canonical form, and an update is small enough).
func appendName(b []byte, name string) ([]byte, error) {
	name = clean(name)
	if name != "" {
		for _, l := range strings.Split(name, ".") {
			if l == "" || len(l) > 63 {
				return nil, fmt.Errorf("dns: %q is not a name", name)
			}
			b = append(b, byte(len(l)))
			b = append(b, l...)
		}
	}
	return append(b, 0), nil
}

// readName reads a possibly compressed name at off, returning it and the
// offset after it in the message.
func readName(msg []byte, off int) (string, int, error) {
	var labels []string
	end := -1
	for jumps := 0; ; {
		if off >= len(msg) {
			return "", 0, errors.New("dns: name runs past the message")
		}
		l := int(msg[off])
		switch {
		case l == 0:
			if end < 0 {
				end = off + 1
			}
			return strings.Join(labels, "."), end, nil
		case l&0xC0 == 0xC0:
			if off+1 >= len(msg) {
				return "", 0, errors.New("dns: bad pointer")
			}
			if end < 0 {
				end = off + 2
			}
			if jumps++; jumps > 64 {
				return "", 0, errors.New("dns: pointer loop")
			}
			off = int(binary.BigEndian.Uint16(msg[off:]) & 0x3FFF)
		default:
			if off+1+l > len(msg) {
				return "", 0, errors.New("dns: label runs past the message")
			}
			labels = append(labels, strings.ToLower(string(msg[off+1:off+1+l])))
			off += 1 + l
		}
	}
}

// rdata is a value in presentation form as the record's data.
func rdata(typ uint16, value string) ([]byte, error) {
	switch typ {
	case typeA, typeAAAA:
		a, err := netip.ParseAddr(value)
		if err != nil || (typ == typeA) != a.Unmap().Is4() {
			return nil, fmt.Errorf("dns: %q is not an address for this record", value)
		}
		if typ == typeA {
			v := a.Unmap().As4()
			return v[:], nil
		}
		v := a.As16()
		return v[:], nil
	case typeCNAME:
		return appendName(nil, value)
	case typeTXT:
		// A TXT is strings of at most 255 bytes; a longer value is split,
		// and read back joined.
		var b []byte
		s := []byte(value)
		for len(s) > 255 {
			b = append(append(b, 255), s[:255]...)
			s = s[255:]
		}
		return append(append(b, byte(len(s))), s...), nil
	}
	return nil, fmt.Errorf("dns: cannot write type %d", typ)
}

// readRdata is the record's data at msg[off:off+n] in presentation form.
func readRdata(msg []byte, typ uint16, off, n int) (string, error) {
	data := msg[off : off+n]
	switch typ {
	case typeA:
		if n != 4 {
			return "", errors.New("dns: bad A")
		}
		return netip.AddrFrom4([4]byte(data)).String(), nil
	case typeAAAA:
		if n != 16 {
			return "", errors.New("dns: bad AAAA")
		}
		return netip.AddrFrom16([16]byte(data)).String(), nil
	case typeCNAME, typeSOA:
		// For a SOA, its primary's name: asked only to see the server
		// answers for the zone.
		name, _, err := readName(msg, off)
		return name, err
	case typeTXT:
		var sb strings.Builder
		for i := 0; i < len(data); {
			l := int(data[i])
			if i+1+l > len(data) {
				return "", errors.New("dns: bad TXT")
			}
			sb.Write(data[i+1 : i+1+l])
			i += 1 + l
		}
		return sb.String(), nil
	}
	return "", fmt.Errorf("dns: cannot read type %d", typ)
}

// appendRR writes one resource record.
func appendRR(b []byte, name string, typ, class uint16, ttl uint32, data []byte) ([]byte, error) {
	b, err := appendName(b, name)
	if err != nil {
		return nil, err
	}
	b = binary.BigEndian.AppendUint16(b, typ)
	b = binary.BigEndian.AppendUint16(b, class)
	b = binary.BigEndian.AppendUint32(b, ttl)
	b = binary.BigEndian.AppendUint16(b, uint16(len(data)))
	return append(b, data...), nil
}

// header is a message's fixed twelve bytes.
type header struct {
	ID             uint16
	Flags          uint16
	QD, AN, NS, AR uint16
}

func (h header) append(b []byte) []byte {
	for _, v := range []uint16{h.ID, h.Flags, h.QD, h.AN, h.NS, h.AR} {
		b = binary.BigEndian.AppendUint16(b, v)
	}
	return b
}

func readHeader(msg []byte) (header, error) {
	if len(msg) < 12 {
		return header{}, errors.New("dns: short message")
	}
	u := func(i int) uint16 { return binary.BigEndian.Uint16(msg[i:]) }
	return header{u(0), u(2), u(4), u(6), u(8), u(10)}, nil
}

func rcode(h header) int { return int(h.Flags & 0xF) }

// rr is one record read from a message.
type rr struct {
	Name       string
	Type       uint16
	Class      uint16
	TTL        uint32
	Off, Len   int // where its data is in the message
	Start, End int // where the whole record is
}

// readRRs reads every record of a message after its question section.
func readRRs(msg []byte) (header, []rr, error) {
	h, err := readHeader(msg)
	if err != nil {
		return h, nil, err
	}
	off := 12
	for i := 0; i < int(h.QD); i++ {
		if _, off, err = readName(msg, off); err != nil {
			return h, nil, err
		}
		off += 4
	}
	total := int(h.AN) + int(h.NS) + int(h.AR)
	out := make([]rr, 0, total)
	for i := 0; i < total; i++ {
		start := off
		var r rr
		if r.Name, off, err = readName(msg, off); err != nil {
			return h, nil, err
		}
		if off+10 > len(msg) {
			return h, nil, errors.New("dns: record runs past the message")
		}
		r.Type = binary.BigEndian.Uint16(msg[off:])
		r.Class = binary.BigEndian.Uint16(msg[off+2:])
		r.TTL = binary.BigEndian.Uint32(msg[off+4:])
		r.Len = int(binary.BigEndian.Uint16(msg[off+8:]))
		r.Off = off + 10
		off = r.Off + r.Len
		if off > len(msg) {
			return h, nil, errors.New("dns: record data runs past the message")
		}
		r.Start, r.End = start, off
		out = append(out, r)
	}
	return h, out, nil
}

var rcodeNames = map[int]string{1: "FORMERR", 2: "SERVFAIL", 3: "NXDOMAIN", 4: "NOTIMP", 5: "REFUSED", 6: "YXDOMAIN", 7: "YXRRSET", 8: "NXRRSET", 9: "NOTAUTH", 10: "NOTZONE"}

func rcodeName(c int) string {
	if n, ok := rcodeNames[c]; ok {
		return n
	}
	return fmt.Sprintf("rcode %d", c)
}
