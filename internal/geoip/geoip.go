// Package geoip tells the country of an address on its own, from a table
// of address ranges kept on disk. Before it, the country came only from
// Cloudflare's CF-IPCountry header, and a site whose name was not proxied
// by Cloudflare (grey cloud, the door on 443 reached directly, a tunnel
// with no zone headers) had no country at all: every country rule of the
// WAF, of access and of security matched nothing, and an allow list by
// country let nobody in. The edge still wins when it speaks (internal/edge
// asks here only when it does not); this is the house's own answer.
//
// The table is DB-IP's "IP to Country Lite" (db-ip.com, CC BY 4.0, which
// asks for attribution: the panel credits it beside the country rules),
// downloaded once a month by Updater. It is not compiled in: a table that
// changes every month would be a binary blob in every commit of a public
// repository, and an installation that cannot reach the internet can drop
// the same file in by hand (see Updater).
package geoip

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

// Table is a parsed list of ranges, sorted and with neighbours of the same
// country merged. It is read by every request and never changed once
// built; a new month is a new Table swapped in whole.
type Table struct {
	v4 []range4
	v6 []range6
	// Month is the edition, "2026-11", from the file's name or its state.
	Month string
	// Loaded is when this table was put in place.
	Loaded time.Time
}

type range4 struct {
	start, end uint32
	cc         [2]byte
}

// range6 keeps an address as two halves so a comparison is two integer
// compares, not a 16-byte loop, on a path every request crosses.
type range6 struct {
	startHi, startLo, endHi, endLo uint64
	cc                             [2]byte
}

// Ranges is how many ranges the table holds after merging.
func (t *Table) Ranges() int {
	if t == nil {
		return 0
	}
	return len(t.v4) + len(t.v6)
}

// ErrEmpty is a file that held no range: a truncated download, an HTML
// error page saved as the table. It is never swapped in, because an empty
// table would silently switch every country rule off.
var ErrEmpty = errors.New("geoip: the file holds no address range")

// Parse reads "start,end,CC" lines (DB-IP's CSV; a tab or a semicolon
// works too), gzip-compressed or not. Lines it cannot read are skipped,
// not fatal: one odd line must not cost a month of countries. ZZ, DB-IP's
// "reserved", is dropped, so a private address answers "" like any
// address the table does not know.
func Parse(r io.Reader) (*Table, error) {
	br := bufio.NewReaderSize(r, 1<<16)
	if head, _ := br.Peek(2); len(head) == 2 && head[0] == 0x1f && head[1] == 0x8b {
		zr, err := gzip.NewReader(br)
		if err != nil {
			return nil, fmt.Errorf("geoip: %w", err)
		}
		defer zr.Close()
		br = bufio.NewReaderSize(zr, 1<<16)
	}
	t := &Table{}
	sc := bufio.NewScanner(br)
	sc.Buffer(make([]byte, 0, 4096), 1<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 || line[0] == '#' {
			continue
		}
		f := splitFields(line)
		if len(f) < 3 {
			continue
		}
		cc := strings.ToUpper(strings.Trim(strings.TrimSpace(f[2]), `"`))
		if len(cc) != 2 || cc == "ZZ" || !isAlpha2(cc) {
			continue
		}
		a, err1 := netip.ParseAddr(strings.Trim(strings.TrimSpace(f[0]), `"`))
		b, err2 := netip.ParseAddr(strings.Trim(strings.TrimSpace(f[1]), `"`))
		if err1 != nil || err2 != nil {
			continue
		}
		a, b = a.Unmap(), b.Unmap()
		if a.Is4() != b.Is4() || b.Less(a) {
			continue
		}
		code := [2]byte{cc[0], cc[1]}
		if a.Is4() {
			t.v4 = append(t.v4, range4{start: u32(a), end: u32(b), cc: code})
		} else {
			ah, al := u128(a)
			bh, bl := u128(b)
			t.v6 = append(t.v6, range6{startHi: ah, startLo: al, endHi: bh, endLo: bl, cc: code})
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("geoip: %w", err)
	}
	t.v4 = merge4(t.v4)
	t.v6 = merge6(t.v6)
	if t.Ranges() == 0 {
		return nil, ErrEmpty
	}
	return t, nil
}

func splitFields(line []byte) []string {
	sep := byte(',')
	switch {
	case bytes.IndexByte(line, ',') >= 0:
	case bytes.IndexByte(line, '\t') >= 0:
		sep = '\t'
	case bytes.IndexByte(line, ';') >= 0:
		sep = ';'
	}
	return strings.Split(string(line), string(sep))
}

func isAlpha2(s string) bool {
	return s[0] >= 'A' && s[0] <= 'Z' && s[1] >= 'A' && s[1] <= 'Z'
}

func u32(a netip.Addr) uint32 {
	b := a.As4()
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
}

func u128(a netip.Addr) (hi, lo uint64) {
	b := a.As16()
	for i := 0; i < 8; i++ {
		hi = hi<<8 | uint64(b[i])
		lo = lo<<8 | uint64(b[8+i])
	}
	return hi, lo
}

// merge4 sorts and joins touching ranges of one country. DB-IP's file is
// sorted already; sorting again costs little and makes a hand-made file
// in any order work.
func merge4(in []range4) []range4 {
	sort.Slice(in, func(i, j int) bool { return in[i].start < in[j].start })
	out := in[:0]
	for _, r := range in {
		if n := len(out); n > 0 {
			last := &out[n-1]
			if r.start <= last.end {
				// Overlap: the first range keeps what it has. A table
				// is meant to have none; this only keeps Lookup's binary
				// search honest when one does.
				if r.end > last.end {
					r.start = last.end + 1
				} else {
					continue
				}
			}
			if last.cc == r.cc && last.end != ^uint32(0) && last.end+1 == r.start {
				last.end = r.end
				continue
			}
		}
		out = append(out, r)
	}
	return out
}

func less6(ah, al, bh, bl uint64) bool { return ah < bh || (ah == bh && al < bl) }

func merge6(in []range6) []range6 {
	sort.Slice(in, func(i, j int) bool { return less6(in[i].startHi, in[i].startLo, in[j].startHi, in[j].startLo) })
	out := in[:0]
	for _, r := range in {
		if n := len(out); n > 0 {
			last := &out[n-1]
			if !less6(last.endHi, last.endLo, r.startHi, r.startLo) {
				if less6(last.endHi, last.endLo, r.endHi, r.endLo) {
					r.startHi, r.startLo = inc128(last.endHi, last.endLo)
				} else {
					continue
				}
			}
			if nh, nl := inc128(last.endHi, last.endLo); last.cc == r.cc && nh == r.startHi && nl == r.startLo && !(last.endHi == ^uint64(0) && last.endLo == ^uint64(0)) {
				last.endHi, last.endLo = r.endHi, r.endLo
				continue
			}
		}
		out = append(out, r)
	}
	return out
}

func inc128(hi, lo uint64) (uint64, uint64) {
	lo++
	if lo == 0 {
		hi++
	}
	return hi, lo
}

// Lookup is the country of a, upper case, or "" when the table does not
// know it (private, reserved, not yet allocated).
func (t *Table) Lookup(a netip.Addr) string {
	if t == nil || !a.IsValid() {
		return ""
	}
	a = a.Unmap()
	if a.Is4() {
		x := u32(a)
		i := sort.Search(len(t.v4), func(i int) bool { return t.v4[i].end >= x })
		if i < len(t.v4) && t.v4[i].start <= x {
			return string(t.v4[i].cc[:])
		}
		return ""
	}
	h, l := u128(a)
	i := sort.Search(len(t.v6), func(i int) bool { return !less6(t.v6[i].endHi, t.v6[i].endLo, h, l) })
	if i < len(t.v6) && !less6(h, l, t.v6[i].startHi, t.v6[i].startLo) {
		return string(t.v6[i].cc[:])
	}
	return ""
}

// current is read by every request and written once a month, hence an
// atomic pointer and no lock (the same shape as internal/edge's ranges).
var current atomic.Pointer[Table]

// Use puts t in place for Country. A nil t forgets the table.
func Use(t *Table) { current.Store(t) }

// Current is the table in use, or nil before one is loaded.
func Current() *Table { return current.Load() }

// Country is the country of ip by the table in use, or "" with no table
// or for an address it does not know.
func Country(ip net.IP) string {
	t := current.Load()
	if t == nil || ip == nil {
		return ""
	}
	a, ok := netip.AddrFromSlice(ip)
	if !ok {
		return ""
	}
	return t.Lookup(a)
}
