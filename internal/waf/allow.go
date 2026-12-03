package waf

import (
	"net"
	"net/netip"
	"sort"
	"strings"
)

// The allow list is the operator's (Policy.Allow, per node) and the
// house's own addresses (SetHouse): both pass the WAF untouched, are
// never rate-limited, never struck and never banned.
//
// The house's own addresses are here because the house banned itself: a
// site on a node fetched its own pages through Cloudflare (a renderer, a
// sitemap warmer, an agent), Cloudflare handed the node's public address
// back as the client, and twenty refusals in a minute blocked it for ten
// minutes, from every site of the node, kernel included. Loopback and the
// private ranges were already exempt; a node's public address, and the
// other nodes' of the same cluster, were not.

// House is one of the house's own addresses and why it is one.
type House struct {
	IP  string `json:"ip"`
	Why string `json:"why"`
}

// AllowEntry splits one line of the allow list into its address or CIDR
// and its note: "203.0.113.7 # home" is 203.0.113.7, "home". A note is
// how the operator knows in a year why an address is there; the list
// stays a list of strings so a policy written before notes still reads.
func AllowEntry(s string) (addr, note string) {
	addr = s
	if i := strings.IndexByte(s, '#'); i >= 0 {
		addr, note = s[:i], strings.TrimSpace(s[i+1:])
	}
	return strings.TrimSpace(addr), note
}

// SetHouse replaces the house's own addresses. Those that were blocked
// before they were known (a ban from before this version, a node that
// changed address) are unblocked at once.
func (w *WAF) SetHouse(list []House) {
	seen := map[netip.Addr]bool{}
	var addrs []netip.Addr
	var keep []House
	for _, h := range list {
		a, err := netip.ParseAddr(strings.TrimSpace(h.IP))
		if err != nil {
			continue
		}
		a = a.Unmap()
		if seen[a] {
			continue
		}
		seen[a] = true
		addrs = append(addrs, a)
		keep = append(keep, House{IP: a.String(), Why: h.Why})
	}
	sort.Slice(keep, func(i, j int) bool { return keep[i].IP < keep[j].IP })
	w.mu.Lock()
	w.house, w.houseList = addrs, keep
	w.mu.Unlock()
	w.forgive("one of the house's own addresses")
}

// House is what SetHouse was last given, for the panel.
func (w *WAF) House() []House {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return append([]House(nil), w.houseList...)
}

// Allowed reports whether a is on the allow list or is the house's own.
func (w *WAF) Allowed(a netip.Addr) bool {
	a = a.Unmap()
	w.mu.RLock()
	defer w.mu.RUnlock()
	for _, p := range w.compiled.allow {
		if p.Contains(a) {
			return true
		}
	}
	for _, h := range w.house {
		if h == a {
			return true
		}
	}
	return false
}

// forgive unblocks every blocked address that is now allowed, and forgets
// its strikes and refusals. An allow list that left the address it names
// banned until the ban ran out would have done nothing for the operator
// who just wrote it, and the kernel would have kept dropping it too.
func (w *WAF) forgive(why string) {
	w.mu.RLock()
	var keys []string
	for k := range w.blocked {
		keys = append(keys, k)
	}
	w.mu.RUnlock()
	for _, k := range keys {
		a, err := netip.ParseAddr(k)
		if err != nil || !w.Allowed(a) {
			continue
		}
		_ = w.unblock(net.IP(a.AsSlice()), "engine", "unblocked: "+why)
	}
	w.offenders.Range(func(k, _ any) bool {
		if a, err := netip.ParseAddr(k.(string)); err == nil && w.Allowed(a) {
			w.offenders.Delete(k)
		}
		return true
	})
	w.trips.Range(func(k, _ any) bool {
		if a, err := netip.ParseAddr(k.(string)); err == nil && w.Allowed(a) {
			w.trips.Delete(k)
		}
		return true
	})
}
