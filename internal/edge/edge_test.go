package edge

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/dcimorra/the-middleware/internal/geoip"
)

func from(remote string, h map[string]string) *http.Request {
	r := httptest.NewRequest("GET", "http://a.example/", nil)
	r.RemoteAddr = remote
	for k, v := range h {
		r.Header.Set(k, v)
	}
	return r
}

func TestADirectClientCannotNameItsOwnAddress(t *testing.T) {
	r := from("203.0.113.9:5000", map[string]string{"CF-Connecting-IP": "1.2.3.4", "X-Forwarded-For": "5.6.7.8", "CF-IPCountry": "ES"})
	if ip := ClientIP(r); ip.String() != "203.0.113.9" {
		t.Fatalf("believed a forged header: %s", ip)
	}
	if c := Country(r); c != "" {
		t.Fatalf("believed a forged country: %q", c)
	}
	out := r.Header.Clone()
	Scrub(r, out)
	if out.Get("CF-IPCountry") != "" || out.Get("X-Forwarded-For") != "" {
		t.Fatalf("forged edge headers reached the site: %v", out)
	}
	if out.Get("CF-Connecting-IP") != "203.0.113.9" || out.Get("X-Real-IP") != "203.0.113.9" {
		t.Fatalf("the site was not told the real address: %v", out)
	}
}

func TestTheTunnelIsBelievedAboutTheClient(t *testing.T) {
	r := from("127.0.0.1:5000", map[string]string{"CF-Connecting-IP": "198.51.100.4", "CF-IPCountry": "pt"})
	if ip := ClientIP(r); ip.String() != "198.51.100.4" {
		t.Fatalf("got %s", ip)
	}
	if c := Country(r); c != "PT" {
		t.Fatalf("got %q", c)
	}
	out := r.Header.Clone()
	Scrub(r, out)
	if out.Get("CF-IPCountry") != "pt" || out.Get("CF-Connecting-IP") != "198.51.100.4" {
		t.Fatalf("the edge's headers were lost: %v", out)
	}
}

func TestAForwardedProtoIsOnlyBelievedFromTheEdge(t *testing.T) {
	if HTTPS(from("203.0.113.9:1", map[string]string{"X-Forwarded-Proto": "https"})) {
		t.Fatal("a direct client made itself https")
	}
	if !HTTPS(from("127.0.0.1:1", map[string]string{"X-Forwarded-Proto": "https"})) {
		t.Fatal("the tunnel's https was ignored")
	}
}

func TestClientIPTrustsHeadersOnlyFromLoopback(t *testing.T) {
	cases := []struct {
		remote string
		hdr    map[string]string
		want   string
	}{
		{"203.0.113.1:1", nil, "203.0.113.1"},
		{"203.0.113.1:1", map[string]string{"X-Forwarded-For": "1.2.3.4"}, "203.0.113.1"},
		{"203.0.113.1:1", map[string]string{"CF-Connecting-IP": "1.2.3.4"}, "203.0.113.1"},
		{"127.0.0.1:1", map[string]string{"CF-Connecting-IP": "1.2.3.4"}, "1.2.3.4"},
		{"127.0.0.1:1", map[string]string{"X-Forwarded-For": "9.9.9.9, 1.2.3.4"}, "1.2.3.4"},
		{"127.0.0.1:1", map[string]string{"X-Forwarded-For": "9.9.9.9, 127.0.0.1"}, "9.9.9.9"},
		{"[::1]:1", map[string]string{"X-Forwarded-For": "2001:db8::5"}, "2001:db8::5"},
		{"127.0.0.1:1", nil, "127.0.0.1"},
	}
	for _, tc := range cases {
		r := httptest.NewRequest(http.MethodGet, "http://x/", nil)
		r.RemoteAddr = tc.remote
		for k, v := range tc.hdr {
			r.Header.Set(k, v)
		}
		if got := ClientIP(r).String(); got != tc.want {
			t.Errorf("%s %v: got %s, want %s", tc.remote, tc.hdr, got, tc.want)
		}
	}
}

func TestTheOrangeCloudIsBelievedAndNobodyElseOnThePortsDoor(t *testing.T) {
	cf := from("172.64.10.1:443", map[string]string{"CF-Connecting-IP": "198.51.100.4", "CF-IPCountry": "es"})
	if ip := ClientIP(cf); ip.String() != "198.51.100.4" || Country(cf) != "ES" {
		t.Fatalf("through Cloudflare: %s %s", ip, Country(cf))
	}
	direct := from("8.8.8.8:443", map[string]string{"CF-Connecting-IP": "198.51.100.4"})
	if ip := ClientIP(direct); ip.String() != "8.8.8.8" {
		t.Fatalf("a direct client named its address: %s", ip)
	}
}

func TestARangesFileReplacesTheListAndABadOneDoesNot(t *testing.T) {
	defer ranges.Store(ptr(parseRanges(cloudflareRanges)))
	dir := t.TempDir()
	bad := dir + "/bad.txt"
	os.WriteFile(bad, []byte("not a range\n"), 0o644)
	if _, used := Load(bad); used {
		t.Fatal("a file with no range replaced the list")
	}
	good := dir + "/good.txt"
	os.WriteFile(good, []byte("# ours\n192.0.2.0/24\n"), 0o644)
	if n, used := Load(good); !used || n != 1 {
		t.Fatalf("loaded %d, used %v", n, used)
	}
	if !Trusted(from("192.0.2.9:1", nil)) || Trusted(from("172.64.10.1:1", nil)) {
		t.Fatal("the file's list is not the one in force")
	}
}

// table puts a country table in use for one test.
func table(t *testing.T, csv string) {
	t.Helper()
	tb, err := geoip.Parse(strings.NewReader(csv))
	if err != nil {
		t.Fatal(err)
	}
	geoip.Use(tb)
	t.Cleanup(func() { geoip.Use(nil) })
}

func TestWithoutCloudflareTheHouseFindsTheCountryItself(t *testing.T) {
	table(t, "203.0.113.0,203.0.113.255,FR\n198.51.100.0,198.51.100.255,JP\n")
	// The door reached directly, no proxy in front: the forged header is
	// still not believed, but the address is looked up.
	r := from("203.0.113.9:5000", map[string]string{"CF-IPCountry": "ES"})
	if c := Country(r); c != "FR" {
		t.Fatalf("got %q, want the table's FR", c)
	}
	out := r.Header.Clone()
	Scrub(r, out)
	if out.Get("CF-IPCountry") != "FR" {
		t.Fatalf("the site was not told the country the house acted on: %v", out)
	}
	// Cloudflare speaking wins over the table.
	if c := Country(from("127.0.0.1:1", map[string]string{"CF-Connecting-IP": "198.51.100.4", "CF-IPCountry": "pt"})); c != "PT" {
		t.Fatalf("got %q, want Cloudflare's PT", c)
	}
	// Cloudflare not knowing (XX) is asked of the table, for the client
	// it names, not for the tunnel's loopback.
	if c := Country(from("127.0.0.1:1", map[string]string{"CF-Connecting-IP": "198.51.100.4", "CF-IPCountry": "XX"})); c != "JP" {
		t.Fatalf("got %q, want the table's JP", c)
	}
	// Neither knows: Cloudflare's XX stands, so a rule on XX still works.
	if c := Country(from("127.0.0.1:1", map[string]string{"CF-Connecting-IP": "192.0.2.1", "CF-IPCountry": "XX"})); c != "XX" {
		t.Fatalf("got %q", c)
	}
	if c := Country(from("192.0.2.1:1", nil)); c != "" {
		t.Fatalf("an address no one knows got %q", c)
	}
}

// configure puts a proxies setting in force for one test.
func configure(t *testing.T, cloudflare bool, proxies ...string) []string {
	t.Helper()
	t.Cleanup(func() { Configure(true, nil) })
	return Configure(cloudflare, proxies)
}

// A load balancer or another CDN in front of the house: its
// X-Forwarded-For is believed, but Cloudflare's headers that it passes on
// as the visitor wrote them are not, and never reach the site.
func TestAnotherProxyIsBelievedInForwardedForAndNotInCloudflaresHeaders(t *testing.T) {
	table(t, "198.51.100.0,198.51.100.255,JP\n")
	if bad := configure(t, true, "192.0.2.0/24", "2001:db8:1::7", "nonsense"); len(bad) != 1 || bad[0] != "nonsense" {
		t.Fatalf("bad entries: %v", bad)
	}
	r := from("192.0.2.10:1", map[string]string{"X-Forwarded-For": "198.51.100.4", "CF-Connecting-IP": "1.2.3.4", "CF-IPCountry": "ES", "CF-Region": "Madrid", "X-Forwarded-Proto": "https"})
	if ip := ClientIP(r); ip.String() != "198.51.100.4" {
		t.Fatalf("got %s, want X-Forwarded-For's", ip)
	}
	if c := Country(r); c != "JP" {
		t.Fatalf("got %q: the forged CF-IPCountry was believed", c)
	}
	if !HTTPS(r) {
		t.Fatal("the proxy's https was ignored")
	}
	if SpeaksCloudflare(r) {
		t.Fatal("another proxy spoke for Cloudflare")
	}
	out := r.Header.Clone()
	Scrub(r, out)
	if out.Get("CF-Region") != "" || out.Get("CF-Connecting-IP") != "198.51.100.4" || out.Get("CF-IPCountry") != "JP" {
		t.Fatalf("the site was told the visitor's own words: %v", out)
	}
	if !Trusted(from("[2001:db8:1::7]:1", nil)) || Trusted(from("[2001:db8:1::8]:1", nil)) {
		t.Fatal("a bare address is not a range of one")
	}
}

// With Cloudflare switched off, its ranges are clients like any other, and
// a connector on loopback is read by X-Forwarded-For only.
func TestWithCloudflareOffItsRangesAndHeadersAreNotBelieved(t *testing.T) {
	configure(t, false)
	cf := from("172.64.10.1:443", map[string]string{"CF-Connecting-IP": "198.51.100.4", "X-Forwarded-For": "198.51.100.4"})
	if ip := ClientIP(cf); ip.String() != "172.64.10.1" || Trusted(cf) {
		t.Fatalf("Cloudflare's range still believed: %s", ip)
	}
	lo := from("127.0.0.1:1", map[string]string{"CF-Connecting-IP": "1.2.3.4", "X-Forwarded-For": "198.51.100.9"})
	if ip := ClientIP(lo); ip.String() != "198.51.100.9" {
		t.Fatalf("got %s, want X-Forwarded-For's", ip)
	}
	if CloudflareBelieved() {
		t.Fatal("the switch did not hold")
	}
}
