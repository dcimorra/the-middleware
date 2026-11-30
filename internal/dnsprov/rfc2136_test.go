package dnsprov

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeServer is a primary that answers queries with authority and takes
// updates signed with one TSIG key, as BIND does: wrong key, NOTAUTH
// unsigned; right key, the update applied whole and the answer signed.
type fakeServer struct {
	t      *testing.T
	key    string
	secret []byte
	mu     sync.Mutex
	sets   map[string][]string // "name TYPE" → values
	addr   string
	tamper bool // sign answers with another secret
}

func startFake(t *testing.T) *fakeServer {
	t.Helper()
	s := &fakeServer{t: t, key: "house-key", secret: []byte("0123456789abcdef0123456789abcdef"), sets: map[string][]string{}}
	var tl net.Listener
	var ul net.PacketConn
	for i := 0; ; i++ {
		var err error
		tl, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		ul, err = net.ListenPacket("udp", tl.Addr().String())
		if err == nil {
			break
		}
		tl.Close()
		if i > 20 {
			t.Fatal(err)
		}
	}
	s.addr = tl.Addr().String()
	t.Cleanup(func() { tl.Close(); ul.Close() })
	go func() {
		buf := make([]byte, 65535)
		for {
			n, from, err := ul.ReadFrom(buf)
			if err != nil {
				return
			}
			_, _ = ul.WriteTo(s.answer(slices.Clone(buf[:n])), from)
		}
	}()
	go func() {
		for {
			c, err := tl.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				var l [2]byte
				if _, err := io.ReadFull(c, l[:]); err != nil {
					return
				}
				msg := make([]byte, binary.BigEndian.Uint16(l[:]))
				if _, err := io.ReadFull(c, msg); err != nil {
					return
				}
				out := s.answer(msg)
				_, _ = c.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(out))), out...))
			}()
		}
	}()
	return s
}

func (s *fakeServer) client() *RFC2136 {
	return &RFC2136{Server: s.addr, ZoneList: []string{"example.com"}, KeyName: s.key, Secret: base64.StdEncoding.EncodeToString(s.secret), Timeout: 3 * time.Second}
}

var codeNames = map[uint16]string{typeA: "A", typeAAAA: "AAAA", typeCNAME: "CNAME", typeTXT: "TXT"}

func (s *fakeServer) answer(msg []byte) []byte {
	h, rrs, err := readRRs(msg)
	if err != nil {
		s.t.Errorf("fake: %v", err)
		return nil
	}
	if (h.Flags>>11)&0xF == 0 {
		name, off, _ := readName(msg, 12)
		typ := binary.BigEndian.Uint16(msg[off:])
		s.mu.Lock()
		vals := s.sets[name+" "+codeNames[typ]]
		s.mu.Unlock()
		out := header{ID: h.ID, Flags: 0x8000 | 0x0400, QD: 1, AN: uint16(len(vals))}.append(nil)
		out = append(out, msg[12:off+4]...)
		for _, v := range vals {
			d, _ := rdata(typ, v)
			out, _ = appendRR(out, name, typ, classIN, 300, d)
		}
		return out
	}
	reply := func(rc int, mac []byte) []byte {
		out := header{ID: h.ID, Flags: 0x8000 | 5<<11 | uint16(rc)}.append(nil)
		if mac == nil {
			return out
		}
		secret := s.secret
		if s.tamper {
			secret = []byte("not the key")
		}
		signed, _, _ := sign(out, s.key, "hmac-sha256", sha256.New, secret, time.Now(), mac)
		return signed
	}
	if err := verify(msg, s.key, sha256.New, s.secret, nil); err != nil {
		return reply(9, nil)
	}
	tsig := rrs[len(rrs)-1]
	_, off, _ := readName(msg, tsig.Off)
	macLen := int(binary.BigEndian.Uint16(msg[off+8:]))
	mac := msg[off+10 : off+10+macLen]
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range rrs[:h.AN] {
		if r.Type == 255 && r.Class == classANY {
			found := false
			for k := range s.sets {
				found = found || strings.HasPrefix(k, r.Name+" ")
			}
			if !found {
				return reply(3, mac)
			}
		}
	}
	for _, r := range rrs[h.AN : h.AN+h.NS] {
		k := r.Name + " " + codeNames[r.Type]
		switch r.Class {
		case classANY:
			delete(s.sets, k)
		case classIN:
			v, _ := readRdata(msg, r.Type, r.Off, r.Len)
			s.sets[k] = append(s.sets[k], v)
		}
	}
	return reply(0, mac)
}

// The whole round: a name published, its neighbour's record left alone,
// a challenge added beside another and taken back, the name unpublished,
// all through a server that checks every signature.
func TestRFC2136PublishesThroughASignedServer(t *testing.T) {
	srv := startFake(t)
	srv.sets["www.example.com CNAME"] = []string{"old.example.net"}
	srv.sets["_acme-challenge.example.com TXT"] = []string{"someone else's"}
	n := &Names{P: srv.client()}
	ctx := context.Background()

	if err := srv.client().Probe(ctx, "example.com"); err != nil {
		t.Fatalf("probe with the right key: %v", err)
	}
	if f, err := n.Foreign(ctx, "www.example.com", "203.0.113.5"); err != nil || f != "CNAME old.example.net" {
		t.Fatalf("foreign: %q %v", f, err)
	}
	if err := n.Publish(ctx, "www.example.com", "ports", "203.0.113.5"); err != nil {
		t.Fatal(err)
	}
	if got := srv.sets["www.example.com A"]; !slices.Equal(got, []string{"203.0.113.5"}) || srv.sets["www.example.com CNAME"] != nil {
		t.Fatalf("after publish: %v", srv.sets)
	}
	if d, _ := n.Describe(ctx, "www.example.com"); d != "A 203.0.113.5" {
		t.Fatalf("describe: %q", d)
	}
	undo, err := n.SetTXT(ctx, "_acme-challenge.example.com", "token-1")
	if err != nil {
		t.Fatal(err)
	}
	if got := srv.sets["_acme-challenge.example.com TXT"]; len(got) != 2 {
		t.Fatalf("challenge: %v", got)
	}
	if err := undo(ctx); err != nil {
		t.Fatal(err)
	}
	if got := srv.sets["_acme-challenge.example.com TXT"]; !slices.Equal(got, []string{"someone else's"}) {
		t.Fatalf("cleanup took another value: %v", got)
	}
	if err := n.Unpublish(ctx, "www.example.com", "203.0.113.5"); err != nil {
		t.Fatal(err)
	}
	if _, ok := srv.sets["www.example.com A"]; ok {
		t.Fatalf("unpublish left the record: %v", srv.sets)
	}
	if ok, _ := n.Covers(ctx, "a.b.example.com"); !ok {
		t.Fatal("a name under the zone is not covered")
	}
	if ok, _ := n.Covers(ctx, "example.org"); ok {
		t.Fatal("another zone is covered")
	}
	if err := n.Publish(ctx, "www.example.com", "tunnel", ""); err != ErrNoTunnel {
		t.Fatalf("tunnel: %v", err)
	}
}

// A wrong secret changes nothing and says why; a forged answer to a good
// update is not believed.
func TestRFC2136RefusesAWrongKeyAndAForgedAnswer(t *testing.T) {
	srv := startFake(t)
	bad := srv.client()
	bad.Secret = base64.StdEncoding.EncodeToString([]byte("wrong"))
	err := bad.Set(context.Background(), "example.com", "x.example.com", "A", []string{"192.0.2.1"}, 300)
	if err == nil || !strings.Contains(err.Error(), "NOTAUTH") || len(srv.sets) != 0 {
		t.Fatalf("wrong key: %v, %v", err, srv.sets)
	}
	if err := bad.Probe(context.Background(), "example.com"); err == nil {
		t.Fatal("the probe took a wrong key")
	}
	srv.tamper = true
	err = srv.client().Set(context.Background(), "example.com", "x.example.com", "A", []string{"192.0.2.1"}, 300)
	if err == nil || !strings.Contains(err.Error(), "signature") {
		t.Fatalf("forged answer believed: %v", err)
	}
}

func TestLongTXTValuesSurviveTheWire(t *testing.T) {
	long := strings.Repeat("k", 600)
	d, err := rdata(typeTXT, long)
	if err != nil {
		t.Fatal(err)
	}
	back, err := readRdata(d, typeTXT, 0, len(d))
	if err != nil || back != long {
		t.Fatalf("got %d bytes, %v", len(back), err)
	}
}
