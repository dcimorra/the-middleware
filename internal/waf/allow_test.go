package waf

import (
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/dcimorra/the-middleware/internal/manifest"
)

// The case that asked for the list: an address flooding a site was
// blocked by its own trips. On the list with a note, the same flood is
// served, and the ban it already had is lifted the moment it is listed.
func TestAnAllowedAddressWithANoteFloodsWithoutABanAndLosesTheOldOne(t *testing.T) {
	w, _, _ := newTestWAF(t, t.TempDir(), nil)
	p := DefaultPolicy()
	p.Rate = &manifest.Rate{Requests: 60, Window: manifest.Duration(time.Minute), Burst: 5}
	p.Trips = 3
	if err := w.SetPolicy(p); err != nil {
		t.Fatal(err)
	}
	h := w.Wrap(okHandler())
	home := net.ParseIP("203.0.113.7")
	for i := 0; i < 100 && !w.IsBlocked(home); i++ {
		get(h, "shop.example", "203.0.113.7:1", nil)
	}
	if !w.IsBlocked(home) {
		t.Fatal("the flood was not blocked before the list; the test proves nothing")
	}
	unblocked := false
	w.OnUnblock = func(ip net.IP) { unblocked = ip.Equal(home) }

	p.Allow = []string{"203.0.113.7 # home"}
	if err := w.SetPolicy(p); err != nil {
		t.Fatal(err)
	}
	if w.IsBlocked(home) {
		t.Fatal("an address on the allow list is still banned")
	}
	if !unblocked {
		t.Fatal("the kernel was not told to let the address back in")
	}
	for i := 0; i < 500; i++ {
		if rec := get(h, "shop.example", "203.0.113.7:1", nil); rec.Code != 200 {
			t.Fatalf("an allowed address got %d on request %d", rec.Code, i)
		}
	}
	if w.IsBlocked(home) {
		t.Fatal("an allowed address was banned again")
	}
	if w.Strike(home, 1<<20, "exploit", "shop.example", "/") {
		t.Fatal("an allowed address was struck")
	}
}

func TestANoteIsNotPartOfTheAddress(t *testing.T) {
	for in, want := range map[string]string{
		"203.0.113.7 # home":        "203.0.113.7/32",
		"198.51.100.0/24#office":    "198.51.100.0/24",
		"  2001:db8::1   ":          "2001:db8::1/128",
		"2001:db8::/32 # the house": "2001:db8::/32",
	} {
		got, err := parsePrefix(in)
		if err != nil || got.String() != want {
			t.Errorf("%q: got %v, %v; want %s", in, got, err, want)
		}
	}
	if _, note := AllowEntry("203.0.113.7 # home"); note != "home" {
		t.Errorf("note = %q", note)
	}
	if err := (Policy{Allow: []string{"home # 203.0.113.7"}}).Validate(); err == nil {
		t.Error("a note where the address goes was accepted")
	}
}

// The house's own public address (a site fetching itself through
// Cloudflare comes back as the node) is never limited, and a ban it
// earned before it was known is lifted when it becomes known.
func TestTheHousesOwnAddressIsNeverBannedByItsOwnRateLimit(t *testing.T) {
	w, _, _ := newTestWAF(t, t.TempDir(), nil)
	p := DefaultPolicy()
	p.Rate = &manifest.Rate{Requests: 60, Window: manifest.Duration(time.Minute), Burst: 5}
	p.Trips = 3
	if err := w.SetPolicy(p); err != nil {
		t.Fatal(err)
	}
	h := w.Wrap(okHandler())
	node := net.ParseIP("198.51.100.20")
	for i := 0; i < 100 && !w.IsBlocked(node); i++ {
		get(h, "shop.example", "198.51.100.20:1", nil)
	}
	if !w.IsBlocked(node) {
		t.Fatal("the flood was not blocked; the test proves nothing")
	}
	w.SetHouse([]House{{IP: "198.51.100.20", Why: "this node"}, {IP: "nonsense"}, {IP: "198.51.100.20"}})
	if w.IsBlocked(node) {
		t.Fatal("the house's own address is still banned")
	}
	if got := w.House(); len(got) != 1 || got[0].IP != "198.51.100.20" || got[0].Why != "this node" {
		t.Fatalf("house = %+v", got)
	}
	for i := 0; i < 500; i++ {
		if rec := get(h, "shop.example", "198.51.100.20:1", nil); rec.Code != 200 {
			t.Fatalf("the house got %d on request %d", rec.Code, i)
		}
	}
	if !w.Allowed(netip.MustParseAddr("::ffff:198.51.100.20")) {
		t.Fatal("the mapped form of the house's address is not the house")
	}
	// The house moved: the old address is a visitor again.
	w.SetHouse(nil)
	if w.Allowed(netip.MustParseAddr("198.51.100.20")) {
		t.Fatal("an address the house no longer has is still allowed")
	}
}
