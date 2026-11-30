package dnsprov

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"slices"
	"strings"
	"time"
)

// RFC2136 is any DNS server that takes dynamic updates signed with a TSIG
// key (RFC 2136, RFC 8945): BIND, Knot, PowerDNS, NSD behind a primary,
// and the hosting providers that offer a TSIG key. It is the one provider
// that needs no company's API: a primary server of the operator's own is
// enough.
//
// Reads are plain queries to the same server, which must answer for the
// zone with authority; the update goes over TCP, signed, and the answer's
// signature is checked, so a forged "done" is not believed.
type RFC2136 struct {
	// Server is host:port of the primary (port 53 when left out).
	Server string
	// ZoneList are the zones the key may update.
	ZoneList []string
	// KeyName, Algorithm ("hmac-sha256" when empty) and Secret (base64)
	// are the TSIG key.
	KeyName   string
	Algorithm string
	Secret    string
	// Timeout per exchange; 10s when zero.
	Timeout time.Duration
	// Now is the clock TSIG signs with; time.Now when nil.
	Now func() time.Time
}

func (c *RFC2136) Name() string { return "RFC 2136" }

// Zones are the configured ones: the protocol has no way to list them.
func (c *RFC2136) Zones(context.Context) ([]string, error) {
	out := make([]string, 0, len(c.ZoneList))
	for _, z := range c.ZoneList {
		if z = clean(z); z != "" {
			out = append(out, z)
		}
	}
	return out, nil
}

func (c *RFC2136) server() string {
	s := strings.TrimSpace(c.Server)
	if _, _, err := net.SplitHostPort(s); err != nil {
		s = net.JoinHostPort(strings.Trim(s, "[]"), "53")
	}
	return s
}

func (c *RFC2136) timeout() time.Duration {
	if c.Timeout > 0 {
		return c.Timeout
	}
	return 10 * time.Second
}

// algorithms are the TSIG algorithms by their wire names.
var algorithms = map[string]func() hash.Hash{
	"hmac-sha256": sha256.New,
	"hmac-sha512": sha512.New,
	"hmac-sha384": sha512.New384,
	"hmac-sha224": sha256.New224,
	"hmac-sha1":   sha1.New,
}

func (c *RFC2136) algorithm() (string, func() hash.Hash, error) {
	a := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(c.Algorithm), "."))
	if a == "" {
		a = "hmac-sha256"
	}
	h, ok := algorithms[a]
	if !ok {
		return "", nil, fmt.Errorf("rfc2136: algorithm %q is not one of hmac-sha256, hmac-sha512, hmac-sha384, hmac-sha224, hmac-sha1", c.Algorithm)
	}
	return a, h, nil
}

func (c *RFC2136) secret() ([]byte, error) {
	s, err := base64.StdEncoding.DecodeString(strings.TrimSpace(c.Secret))
	if err != nil || len(s) == 0 {
		return nil, errors.New("rfc2136: the TSIG secret is not base64")
	}
	return s, nil
}

func newID() uint16 {
	var b [2]byte
	_, _ = rand.Read(b[:])
	return binary.BigEndian.Uint16(b[:])
}

// Get asks the server for name's record set of typ.
func (c *RFC2136) Get(ctx context.Context, zone, name, typ string) ([]string, error) {
	code, err := typeCode(typ)
	if err != nil {
		return nil, err
	}
	id := newID()
	q := header{ID: id, QD: 1}.append(nil)
	if q, err = appendName(q, name); err != nil {
		return nil, err
	}
	q = binary.BigEndian.AppendUint16(q, code)
	q = binary.BigEndian.AppendUint16(q, classIN)
	resp, err := c.exchange(ctx, q)
	if err != nil {
		return nil, err
	}
	h, rrs, err := readRRs(resp)
	if err != nil {
		return nil, err
	}
	if h.ID != id {
		return nil, errors.New("rfc2136: the answer is for another question")
	}
	switch rcode(h) {
	case 0, 3: // NXDOMAIN: no such name, so no records.
	default:
		return nil, fmt.Errorf("rfc2136: %s answered %s for %s %s", c.server(), rcodeName(rcode(h)), clean(name), typ)
	}
	// Without the AA bit the server is not the zone's primary (or not
	// for this zone), and its answer may be a cache's.
	if h.Flags&0x0400 == 0 {
		return nil, fmt.Errorf("rfc2136: %s does not answer for %s with authority: is it the zone's primary?", c.server(), zone)
	}
	var out []string
	for _, r := range rrs[:min(len(rrs), int(h.AN))] {
		if r.Type != code || r.Name != clean(name) {
			continue
		}
		v, err := readRdata(resp, r.Type, r.Off, r.Len)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out, nil
}

// Set replaces the record set: one update that deletes it and adds each
// value, applied by the server as a whole or not at all.
func (c *RFC2136) Set(ctx context.Context, zone, name, typ string, values []string, ttl int) error {
	code, err := typeCode(typ)
	if err != nil {
		return err
	}
	var upd []byte
	n := 1
	if upd, err = appendRR(upd, name, code, classANY, 0, nil); err != nil {
		return err
	}
	for _, v := range values {
		data, err := rdata(code, v)
		if err != nil {
			return err
		}
		if upd, err = appendRR(upd, name, code, classIN, uint32(ttl), data); err != nil {
			return err
		}
		n++
	}
	return c.update(ctx, zone, nil, 0, upd, n)
}

// Probe proves the key without changing anything: an update whose
// prerequisite (a made-up name exists) cannot hold. A server that took
// the key answers NXDOMAIN; one that did not, NOTAUTH or REFUSED.
func (c *RFC2136) Probe(ctx context.Context, zone string) error {
	// The prerequisite "name is in use" is type ANY, class ANY.
	pre, err := appendRR(nil, fmt.Sprintf("mw-probe-%x.%s", newID(), clean(zone)), 255, classANY, 0, nil)
	if err != nil {
		return err
	}
	err = c.update(ctx, zone, pre, 1, nil, 0)
	var re *rcodeError
	if errors.As(err, &re) && re.code == 3 {
		return nil
	}
	if err == nil {
		return errors.New("rfc2136: the server applied an update whose prerequisite cannot hold")
	}
	return err
}

type rcodeError struct {
	code int
	msg  string
}

func (e *rcodeError) Error() string { return e.msg }

// update sends an UPDATE for zone with prerequisite and update sections
// already written, signed, and checks the signed answer.
func (c *RFC2136) update(ctx context.Context, zone string, pre []byte, npre int, upd []byte, nupd int) error {
	alg, newHash, err := c.algorithm()
	if err != nil {
		return err
	}
	secret, err := c.secret()
	if err != nil {
		return err
	}
	id := newID()
	// Opcode 5 (UPDATE); the zone section is the question section.
	msg := header{ID: id, Flags: 5 << 11, QD: 1, AN: uint16(npre), NS: uint16(nupd)}.append(nil)
	if msg, err = appendName(msg, zone); err != nil {
		return err
	}
	msg = binary.BigEndian.AppendUint16(msg, typeSOA)
	msg = binary.BigEndian.AppendUint16(msg, classIN)
	msg = append(append(msg, pre...), upd...)
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	signed, mac, err := sign(msg, c.KeyName, alg, newHash, secret, now(), nil)
	if err != nil {
		return err
	}
	resp, err := c.exchangeTCP(ctx, signed)
	if err != nil {
		return err
	}
	h, err := readHeader(resp)
	if err != nil {
		return err
	}
	if h.ID != id {
		return errors.New("rfc2136: the answer is for another update")
	}
	// A server that refuses the key answers unsigned (NOTAUTH, BADKEY):
	// that answer is reported as it is, since nothing was changed.
	if verr := verify(resp, c.KeyName, newHash, secret, mac); verr != nil && rcode(h) == 0 {
		return fmt.Errorf("rfc2136: the answer's signature does not hold: %w", verr)
	}
	if rc := rcode(h); rc != 0 {
		hint := ""
		if rc == 9 || rc == 5 {
			hint = " (is the key allowed to update this zone, and are the name, algorithm and secret the server's?)"
		}
		return &rcodeError{code: rc, msg: fmt.Sprintf("rfc2136: %s answered %s for the update of %s%s", c.server(), rcodeName(rc), clean(zone), hint)}
	}
	return nil
}

// sign appends a TSIG record to msg and returns it with the MAC. prior is
// the request's MAC when signing an answer (verify uses it).
func sign(msg []byte, keyName, alg string, newHash func() hash.Hash, secret []byte, now time.Time, prior []byte) ([]byte, []byte, error) {
	mac := hmac.New(newHash, secret)
	if prior != nil {
		_ = binary.Write(mac, binary.BigEndian, uint16(len(prior)))
		mac.Write(prior)
	}
	mac.Write(msg)
	vars, err := tsigVariables(keyName, alg, uint64(now.Unix()), 300, 0, nil)
	if err != nil {
		return nil, nil, err
	}
	mac.Write(vars)
	sum := mac.Sum(nil)
	var data []byte
	if data, err = appendName(data, alg); err != nil {
		return nil, nil, err
	}
	data = appendTime(data, uint64(now.Unix()))
	data = binary.BigEndian.AppendUint16(data, 300)
	data = binary.BigEndian.AppendUint16(data, uint16(len(sum)))
	data = append(data, sum...)
	data = append(data, msg[0], msg[1]) // original id
	data = binary.BigEndian.AppendUint16(data, 0)
	data = binary.BigEndian.AppendUint16(data, 0)
	out := slices.Clone(msg)
	if out, err = appendRR(out, keyName, typeTSIG, classANY, 0, data); err != nil {
		return nil, nil, err
	}
	binary.BigEndian.PutUint16(out[10:], binary.BigEndian.Uint16(out[10:])+1)
	return out, sum, nil
}

func appendTime(b []byte, t uint64) []byte {
	return append(b, byte(t>>40), byte(t>>32), byte(t>>24), byte(t>>16), byte(t>>8), byte(t))
}

// tsigVariables are what the MAC covers after the message (RFC 8945 4.3.3).
func tsigVariables(keyName, alg string, signed uint64, fudge, errCode uint16, other []byte) ([]byte, error) {
	b, err := appendName(nil, keyName)
	if err != nil {
		return nil, err
	}
	b = binary.BigEndian.AppendUint16(b, classANY)
	b = binary.BigEndian.AppendUint32(b, 0)
	if b, err = appendName(b, alg); err != nil {
		return nil, err
	}
	b = appendTime(b, signed)
	b = binary.BigEndian.AppendUint16(b, fudge)
	b = binary.BigEndian.AppendUint16(b, errCode)
	b = binary.BigEndian.AppendUint16(b, uint16(len(other)))
	return append(b, other...), nil
}

// verify checks a message's TSIG: an answer's against the request's MAC
// (prior), a request's with prior nil.
func verify(resp []byte, keyName string, newHash func() hash.Hash, secret, prior []byte) error {
	h, rrs, err := readRRs(resp)
	if err != nil {
		return err
	}
	if len(rrs) == 0 || rrs[len(rrs)-1].Type != typeTSIG {
		return errors.New("the answer is not signed")
	}
	t := rrs[len(rrs)-1]
	if t.Name != clean(keyName) {
		return errors.New("the answer is signed with another key")
	}
	alg, off, err := readName(resp, t.Off)
	if err != nil {
		return err
	}
	end := t.Off + t.Len
	if off+10 > end {
		return errors.New("bad TSIG")
	}
	var signed uint64
	for _, x := range resp[off : off+6] {
		signed = signed<<8 | uint64(x)
	}
	fudge := binary.BigEndian.Uint16(resp[off+6:])
	macLen := int(binary.BigEndian.Uint16(resp[off+8:]))
	off += 10
	if off+macLen+6 > end {
		return errors.New("bad TSIG")
	}
	got := resp[off : off+macLen]
	off += macLen
	origID := resp[off : off+2]
	errCode := binary.BigEndian.Uint16(resp[off+2:])
	otherLen := int(binary.BigEndian.Uint16(resp[off+4:]))
	if off+6+otherLen > end {
		return errors.New("bad TSIG")
	}
	other := resp[off+6 : off+6+otherLen]
	// The message as it was before the TSIG went on: without the record,
	// one fewer additional, and the original id.
	plain := slices.Clone(resp[:t.Start])
	copy(plain[0:2], origID)
	binary.BigEndian.PutUint16(plain[10:], h.AR-1)
	vars, err := tsigVariables(keyName, alg, signed, fudge, errCode, other)
	if err != nil {
		return err
	}
	mac := hmac.New(newHash, secret)
	if prior != nil {
		_ = binary.Write(mac, binary.BigEndian, uint16(len(prior)))
		mac.Write(prior)
	}
	mac.Write(plain)
	mac.Write(vars)
	if !hmac.Equal(mac.Sum(nil), got) {
		return errors.New("the MAC does not match")
	}
	if errCode != 0 {
		return fmt.Errorf("the server's TSIG error %d", errCode)
	}
	return nil
}

// exchange sends a query over UDP, and again over TCP when the answer was
// cut (TC).
func (c *RFC2136) exchange(ctx context.Context, q []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout())
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "udp", c.server())
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	if _, err := conn.Write(q); err != nil {
		return nil, err
	}
	buf := make([]byte, 65535)
	n, err := conn.Read(buf)
	if err != nil {
		return nil, fmt.Errorf("rfc2136: %s did not answer: %w", c.server(), err)
	}
	if n >= 4 && buf[2]&0x02 != 0 {
		return c.exchangeTCP(ctx, q)
	}
	return buf[:n], nil
}

// exchangeTCP sends one message over TCP, length-prefixed.
func (c *RFC2136) exchangeTCP(ctx context.Context, msg []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout())
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", c.server())
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	out := binary.BigEndian.AppendUint16(nil, uint16(len(msg)))
	if _, err := conn.Write(append(out, msg...)); err != nil {
		return nil, err
	}
	var l [2]byte
	if _, err := io.ReadFull(conn, l[:]); err != nil {
		return nil, fmt.Errorf("rfc2136: %s did not answer: %w", c.server(), err)
	}
	resp := make([]byte, binary.BigEndian.Uint16(l[:]))
	if _, err := io.ReadFull(conn, resp); err != nil {
		return nil, err
	}
	return resp, nil
}
