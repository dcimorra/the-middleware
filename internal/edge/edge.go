// Package edge decides which hop in front of the house is believed about the
// client: who it is (CF-Connecting-IP, X-Forwarded-For), where it is
// (CF-IPCountry, else the house's own table, internal/geoip) and how it
// came (X-Forwarded-Proto). There is one answer
// for the whole house, here, because three copies of it (the WAF, the
// login brake, the proxy) said three different things in V2's first draft:
// the WAF believed loopback only, the login believed anyone, and the proxy
// copied whatever the client wrote through to the sites.
package edge

import (
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync/atomic"

	"github.com/dcimorra/the-middleware/internal/geoip"
)

// cloudflareRanges are the addresses Cloudflare's proxy connects from, as
// published at cloudflare.com/ips-v4 and /ips-v6 (copied 7 September 2026
// by V1, unchanged since). Written here, not fetched: this is asked on
// every request and must hold with the network down and before any module
// starts. They change rarely; data/edge/cloudflare-ips.txt (one range per
// line) replaces them without rebuilding, see Load.
var cloudflareRanges = []string{
	"173.245.48.0/20", "103.21.244.0/22", "103.22.200.0/22", "103.31.4.0/22",
	"141.101.64.0/18", "108.162.192.0/18", "190.93.240.0/20", "188.114.96.0/20",
	"197.234.240.0/22", "198.41.128.0/17", "162.158.0.0/15", "104.16.0.0/13",
	"104.24.0.0/14", "172.64.0.0/13", "131.0.72.0/22",
	"2400:cb00::/32", "2606:4700::/32", "2803:f800::/32", "2405:b500::/32",
	"2405:8100::/32", "2a06:98c0::/29", "2c0f:f248::/32",
}

// ranges are Cloudflare's, extra the operator's own proxies (a load
// balancer, another CDN, a proxy on another machine) and cloudflareOn
// whether Cloudflare is believed at all. They are read by every request
// and written rarely (at start, on a settings save), hence atomics and no
// lock.
//
// Cloudflare used to be the only hop in front of the house that could be
// believed, and the file that changed the list replaced Cloudflare's: an
// installation behind anything else knew no visitor's address. Now
// Cloudflare is one preset among the operator's ranges, on by default
// because switching it off for an installation behind the orange cloud
// would make every visitor one of Cloudflare's addresses.
var (
	ranges       atomic.Pointer[[]netip.Prefix]
	extra        atomic.Pointer[[]netip.Prefix]
	cloudflareOn atomic.Bool
)

func init() {
	ranges.Store(ptr(parseRanges(cloudflareRanges)))
	extra.Store(ptr([]netip.Prefix{}))
	cloudflareOn.Store(true)
}

// Configure sets whether Cloudflare's ranges are believed and which other
// hops are. A range that does not parse is returned and left out, the
// rest apply: one typo must not undo the others. A bare address is a
// range of one.
func Configure(cloudflare bool, proxies []string) (bad []string) {
	list := make([]netip.Prefix, 0, len(proxies))
	for _, l := range proxies {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		p, err := ParseRange(l)
		if err != nil {
			bad = append(bad, l)
			continue
		}
		list = append(list, p)
	}
	extra.Store(&list)
	cloudflareOn.Store(cloudflare)
	return bad
}

// ParseRange reads "203.0.113.0/24", "2001:db8::/32" or a bare address.
func ParseRange(s string) (netip.Prefix, error) {
	s = strings.TrimSpace(s)
	if !strings.Contains(s, "/") {
		a, err := netip.ParseAddr(s)
		if err != nil {
			return netip.Prefix{}, err
		}
		a = a.Unmap()
		return netip.PrefixFrom(a, a.BitLen()), nil
	}
	p, err := netip.ParsePrefix(s)
	if err != nil {
		return netip.Prefix{}, err
	}
	return p.Masked(), nil
}

// CloudflareBelieved says whether Cloudflare's ranges are believed now.
func CloudflareBelieved() bool { return cloudflareOn.Load() }

func ptr[T any](v T) *T { return &v }

func parseRanges(lines []string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(lines))
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		if p, err := netip.ParsePrefix(l); err == nil {
			out = append(out, p.Masked())
		}
	}
	return out
}

// Load replaces the edge's ranges with a file's, one per line, when the
// file exists and holds at least one range. A file that does not parse
// keeps the built-in list: a typo there must not mean "trust nobody",
// which with the orange cloud in front means knowing nobody's address.
func Load(path string) (n int, used bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return len(*ranges.Load()), false
	}
	list := parseRanges(strings.Split(string(data), "\n"))
	if len(list) == 0 {
		return len(*ranges.Load()), false
	}
	ranges.Store(&list)
	return len(list), true
}

// fromEdge reports whether ip is loopback (a tunnel's connector, and this
// machine), one of Cloudflare's ranges while it is believed (the orange
// cloud in front of 443) or one of the operator's own proxies.
//
// Loopback is believed because the tunnel's connector is there, and its
// header is the only word on who the visitor is: not believing it would
// make every visitor through the tunnel one address. Every site's process
// is on loopback too and can write the same header, and nothing at the
// TCP level tells the two apart. So what an address decides must not be
// worth more than that: the panel's "this machine" is the unix socket,
// not loopback (auth.FromMachine), and the login has a budget for the
// whole house beside each address's (auth's houseLoginPolicy).
func fromEdge(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	a, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	a = a.Unmap()
	return inCloudflare(a) || in(*extra.Load(), a)
}

func inCloudflare(a netip.Addr) bool { return cloudflareOn.Load() && in(*ranges.Load(), a) }

func in(list []netip.Prefix, a netip.Addr) bool {
	for _, p := range list {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// speaksCloudflare says whether the hop may be believed in Cloudflare's
// own headers (CF-Connecting-IP, CF-IPCountry, CF-Region): Cloudflare's
// ranges, and loopback, where cloudflared and another node of the network
// hand requests over, both while Cloudflare is believed. Another proxy
// passes those headers through as the client wrote them, so from one of
// the operator's own ranges only X-Forwarded-For is read: a visitor that
// wrote "CF-Connecting-IP: 1.2.3.4" through a load balancer would
// otherwise be whoever it liked.
func speaksCloudflare(ip net.IP) bool {
	if ip == nil || !cloudflareOn.Load() {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	a, ok := netip.AddrFromSlice(ip)
	return ok && inCloudflare(a.Unmap())
}

// SpeaksCloudflare is speaksCloudflare for a request's hop.
func SpeaksCloudflare(r *http.Request) bool { return speaksCloudflare(Remote(r)) }

// Remote is the address of the hop that opened the connection.
func Remote(r *http.Request) net.IP {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return net.ParseIP(strings.Trim(host, "[]"))
}

// Trusted reports whether the hop that opened the connection may speak for
// the client: loopback (the tunnel's connector, a proxy on this machine),
// Cloudflare's ranges while believed, or the operator's own proxies. A client reaching the 80/443 door directly is
// neither, so whatever it writes in those headers is ignored and removed.
func Trusted(r *http.Request) bool { return fromEdge(Remote(r)) }

// ClientIP is the address a request really came from. From a trusted hop
// the edge's header is believed: CF-Connecting-IP first when the hop
// speaks for Cloudflare, then the last hop of X-Forwarded-For that is not
// itself a trusted proxy, which is the one the nearest trusted proxy
// appended. From anywhere else the headers are ignored, because a client
// can write them.
func ClientIP(r *http.Request) net.IP {
	remote := Remote(r)
	if !fromEdge(remote) {
		return remote
	}
	if cf := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); cf != "" && speaksCloudflare(remote) {
		if ip := net.ParseIP(cf); ip != nil {
			return ip
		}
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		parts := strings.Split(xff, ",")
		for i := len(parts) - 1; i >= 0; i-- {
			if ip := net.ParseIP(strings.TrimSpace(parts[i])); ip != nil && !fromEdge(ip) {
				return ip
			}
		}
	}
	return remote
}

// Country is the client's country code: the edge's when a trusted hop
// says one, else the house's own table's for the address ClientIP
// believes, else "".
//
// It used to be the edge's or nothing, and without Cloudflare's proxy in
// front (grey cloud, the 443 door reached directly) nothing was every
// request's answer: every country rule matched no one, and an allow list
// by country let no one in. Cloudflare still goes first when it speaks,
// because it sees the visitor and its data is better than a monthly
// table. Its "XX" (it does not know) is asked of the table too, and kept
// when the table does not know either; "T1" (Tor) is Cloudflare's only.
func Country(r *http.Request) string {
	cf := ""
	if SpeaksCloudflare(r) {
		cf = strings.ToUpper(strings.TrimSpace(r.Header.Get("CF-IPCountry")))
		if cf != "" && cf != "XX" {
			return cf
		}
	}
	if cc := geoip.Country(ClientIP(r)); cc != "" {
		return cc
	}
	return cf
}

// HTTPS reports whether the client's hop was TLS: this connection, or the
// trusted edge saying so.
func HTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return Trusted(r) && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// spoofable are the headers a site may read as "who is the client". From
// an untrusted hop they are the client's own words and are removed before
// the request reaches a site; X-Forwarded-For is rebuilt by the proxy.
var spoofable = append(append([]string{}, cloudflareHeaders...),
	"True-Client-IP", "X-Real-IP", "X-Forwarded-For", "X-Forwarded-Host",
	"X-Forwarded-Proto", "X-Client-IP", "Forwarded",
)

// cloudflareHeaders are Cloudflare's own words, believed from Cloudflare
// only (speaksCloudflare) and removed when another hop passes them on.
var cloudflareHeaders = []string{
	"CF-Connecting-IP", "CF-Connecting-IPv6", "CF-IPCountry", "CF-Ray", "CF-Visitor",
	"CF-Worker", "CF-Region", "CF-IPCity", "CF-IPContinent", "CF-IPLatitude", "CF-IPLongitude",
	"CF-Postal-Code", "CF-Metro-Code", "CF-Region-Code", "CF-Timezone",
}

// Scrub prepares the headers a site will see. From an untrusted hop the
// edge headers are dropped; in every case CF-Connecting-IP and X-Real-IP
// are rewritten to the address this package believes, and CF-IPCountry
// to the country Country gives, so a site that reads any of them gets
// the same answer the house acted on, with Cloudflare's proxy in front
// or without it.
func Scrub(in *http.Request, out http.Header) {
	if !Trusted(in) {
		for _, h := range spoofable {
			out.Del(h)
		}
	} else if !SpeaksCloudflare(in) {
		for _, h := range cloudflareHeaders {
			out.Del(h)
		}
	}
	if ip := ClientIP(in); ip != nil {
		out.Set("CF-Connecting-IP", ip.String())
		out.Set("X-Real-IP", ip.String())
	}
	// Cloudflare's own spelling is left alone; only a country it did not
	// give (no proxy in front, or its XX) is written.
	if cc := Country(in); cc != "" && !strings.EqualFold(cc, strings.TrimSpace(out.Get("CF-IPCountry"))) {
		out.Set("CF-IPCountry", cc)
	}
}

// Host is the name a request is for: the Host header without its port,
// lower-case, without the trailing dot of a fully qualified name. Every
// door looks a site up by it, so they must all spell it the same way: a
// door that kept "Example.com." would miss the site the router served.
func Host(r *http.Request) string {
	h := r.Host
	if i := strings.LastIndexByte(h, ':'); i > 0 && !strings.Contains(h[i:], "]") {
		h = h[:i]
	}
	return strings.ToLower(strings.TrimSuffix(h, "."))
}
