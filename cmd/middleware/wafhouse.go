package main

import (
	"context"
	"net"
	"net/netip"
	"time"

	"github.com/dcimorra/the-middleware/internal/waf"
)

// thePublic is this node's public address as the engine knows it
// (pubports.go); nil until the public ports are wired.
var thePublic *publicHost

// houseEvery is how often the house's own addresses are gathered again:
// a line with a dynamic address, a node that joined or moved.
const houseEvery = time.Minute

// keepHouse tells the WAF which addresses are the house's own, now and
// every houseEvery until ctx ends. A site that fetches its own pages
// through Cloudflare comes back with the node's public address as the
// client, and another node of the cluster with its own; neither is a
// visitor, and the WAF banned the house with its own rate limit before
// they were known (waf/allow.go).
func keepHouse(ctx context.Context, w *waf.WAF) {
	t := time.NewTicker(houseEvery)
	defer t.Stop()
	for {
		w.SetHouse(houseAddresses(ctx))
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// houseAddresses are this machine's public addresses (what the internet
// sees it come from, and the global ones on its interfaces, IPv6 among
// them: Cloudflare is reached over IPv6 when the machine has it) and the
// public address of every other node of the mesh that has one. A node
// behind NAT has none the roster knows: its operator adds it by hand.
func houseAddresses(ctx context.Context) []waf.House {
	var out []waf.House
	if thePublic != nil {
		if ip := thePublic.PublicIP(); ip != "" {
			out = append(out, waf.House{IP: ip, Why: "this node"})
		}
	}
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			pfx, err := netip.ParsePrefix(a.String())
			if err != nil {
				continue
			}
			if ip := pfx.Addr().Unmap(); publicAddr(ip) {
				out = append(out, waf.House{IP: ip.String(), Why: "this node"})
			}
		}
	}
	if theMesh != nil {
		for _, m := range theMesh.Members() {
			for _, ip := range endpointAddrs(ctx, m.Endpoint) {
				out = append(out, waf.House{IP: ip.String(), Why: "node " + m.Name})
			}
		}
	}
	return out
}

// publicAddr is an address the internet could see a request come from.
func publicAddr(a netip.Addr) bool {
	return a.IsValid() && a.IsGlobalUnicast() && !a.IsPrivate() && !netip.MustParsePrefix("100.64.0.0/10").Contains(a)
}

// endpointAddrs are the public addresses of a node's ip:port or
// host:port; a name is resolved, briefly, as a name that does not answer
// must not hold the others up.
func endpointAddrs(ctx context.Context, endpoint string) []netip.Addr {
	if endpoint == "" {
		return nil
	}
	host, _, err := net.SplitHostPort(endpoint)
	if err != nil {
		host = endpoint
	}
	if a, err := netip.ParseAddr(host); err == nil {
		if a = a.Unmap(); publicAddr(a) {
			return []netip.Addr{a}
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil
	}
	var out []netip.Addr
	for _, a := range addrs {
		if a = a.Unmap(); publicAddr(a) {
			out = append(out, a)
		}
	}
	return out
}
