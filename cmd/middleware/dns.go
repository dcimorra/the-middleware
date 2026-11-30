package main

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/dcimorra/the-middleware/internal/acme"
	"github.com/dcimorra/the-middleware/internal/api"
	"github.com/dcimorra/the-middleware/internal/dnsprov"
	"github.com/dcimorra/the-middleware/internal/publish"
)

// houseDNS is every DNS provider that is on, as one: a name goes to the
// one that manages its zone, Cloudflare first (it alone has the tunnel),
// then RFC 2136, Hetzner and deSEC. The publisher, the inbound screen and
// the ACME solver all ask this, so a zone moved from Cloudflare to
// another provider keeps being published and keeps its certificates.
//
// It used to be the cloudflare module alone, and without it every name
// was "manual" and no certificate could be had before the name pointed
// here.
type houseDNS struct {
	set *moduleSet
}

func (d houseDNS) cloudflare() cloudflareDNS { return cloudflareDNS{set: d.set} }

// others are the non-Cloudflare providers that are on.
func (d houseDNS) others() []*dnsprov.Names {
	if d.set == nil {
		return nil
	}
	var out []*dnsprov.Names
	for _, m := range d.set.DNS {
		if n := m.Names(); n != nil {
			out = append(out, n)
		}
	}
	return out
}

func (d houseDNS) Enabled() bool { return d.cloudflare().Enabled() || len(d.others()) > 0 }

// errNoProvider is a name no provider that is on manages.
var errNoProvider = errors.New("no DNS provider that is on manages this name's zone")

// target is what publishes name: Cloudflare's client, or one of the
// others. A provider that cannot be asked (its API down) is passed over
// for the next, and its error kept in case none takes the name.
func (d houseDNS) target(ctx context.Context, name string) (publish.DNS, publish.Inspector, error) {
	var firstErr error
	if cf := d.cloudflare(); cf.Enabled() {
		ok, err := cf.Covers(ctx, name)
		if ok {
			return cf, cf, nil
		}
		firstErr = err
	}
	for _, n := range d.others() {
		ok, err := n.Covers(ctx, name)
		if ok {
			return n, n, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		return nil, nil, firstErr
	}
	return nil, nil, errNoProvider
}

func (d houseDNS) Covers(ctx context.Context, name string) (bool, error) {
	_, _, err := d.target(ctx, name)
	if errors.Is(err, errNoProvider) {
		return false, nil
	}
	return err == nil, err
}

func (d houseDNS) Publish(ctx context.Context, name, door, ip string) error {
	p, _, err := d.target(ctx, name)
	if err != nil {
		return err
	}
	return p.Publish(ctx, name, door, ip)
}

func (d houseDNS) Unpublish(ctx context.Context, name, ip string) error {
	p, _, err := d.target(ctx, name)
	if err != nil {
		return err
	}
	return p.Unpublish(ctx, name, ip)
}

func (d houseDNS) Foreign(ctx context.Context, name string, ips ...string) (string, error) {
	_, i, err := d.target(ctx, name)
	if err != nil {
		return "", err
	}
	return i.Foreign(ctx, name, ips...)
}

// Describe asks Cloudflare once for all the names, as before, and the
// other providers name by name for the rest.
func (d houseDNS) Describe(ctx context.Context, domains []string) (map[string]api.DNSInfo, error) {
	out := map[string]api.DNSInfo{}
	var firstErr error
	if cf := d.cloudflare(); cf.Enabled() {
		got, err := cf.Describe(ctx, domains)
		for k, v := range got {
			out[k] = v
		}
		firstErr = err
	}
	others := d.others()
	for _, dom := range domains {
		name := strings.ToLower(dom)
		if _, done := out[name]; done || len(others) == 0 {
			continue
		}
		for _, n := range others {
			if ok, _ := n.Covers(ctx, name); !ok {
				continue
			}
			rec, err := n.Describe(ctx, name)
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				break
			}
			out[name] = api.DNSInfo{DNS: rec}
			break
		}
	}
	return out, firstErr
}

// SetTXT is the dns-01 challenge through the provider of name's zone.
func (d houseDNS) SetTXT(ctx context.Context, fqdn, value string) (func(context.Context) error, error) {
	if cf := d.cloudflare(); cf.Enabled() {
		if ok, _ := cf.Covers(ctx, fqdn); ok {
			c, err := cf.client()
			if err != nil {
				return nil, err
			}
			return c.SetTXT(ctx, fqdn, value)
		}
	}
	for _, n := range d.others() {
		if ok, _ := n.Covers(ctx, fqdn); ok {
			return n.SetTXT(ctx, fqdn, value)
		}
	}
	return nil, errNoProvider
}

// houseDNS01 is the ACME dns-01 solver over every provider. Cloudflare's
// zones are cached here as they were (dns01For); the others keep their
// own zone lists.
func houseDNS01(d houseDNS) *acme.DNS01 {
	cf := dns01For(d.cloudflare())
	return &acme.DNS01{
		Covers: func(domain string) bool {
			if cf.Covers(domain) {
				return true
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			for _, n := range d.others() {
				if ok, _ := n.Covers(ctx, domain); ok {
					return true
				}
			}
			return false
		},
		Set: d.SetTXT,
	}
}

var (
	_ api.DNSProvider   = houseDNS{}
	_ publish.DNS       = houseDNS{}
	_ publish.Inspector = houseDNS{}
	_ publish.DNS       = (*dnsprov.Names)(nil)
	_ publish.Inspector = (*dnsprov.Names)(nil)
)
