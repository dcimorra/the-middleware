// Package dnsprov is what the house asks of a DNS provider, and how a
// name is published through any of them: point it at this machine,
// take it back, say what else it points at, and hold an ACME dns-01
// challenge. Cloudflare was the only provider, so without it every name
// had to be pointed by hand and no certificate could be had before the
// name pointed here. Each provider (RFC 2136, Hetzner, deSEC) implements
// the few record-set calls below, and Names does the rest the same way
// for all of them.
package dnsprov

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

// Provider is one DNS service, in record sets: every value a name holds
// for one type. A record set is what the three protocols have in common:
// RFC 2136 adds and deletes records of a set, deSEC replaces sets whole,
// and Hetzner's Cloud API keeps sets.
type Provider interface {
	// Name is how the provider is called in messages ("Hetzner").
	Name() string
	// Zones lists the zones it manages, as plain names without the dot.
	Zones(ctx context.Context) ([]string, error)
	// Get returns the values of name's record set of type typ in zone,
	// nil when there is none. Values are in presentation form: an
	// address, a host name without its dot, a TXT's text unquoted.
	Get(ctx context.Context, zone, name, typ string) ([]string, error)
	// Set replaces that record set by values; no values deletes it.
	Set(ctx context.Context, zone, name, typ string, values []string, ttl int) error
}

// TTL is what the house writes: short, so a name that moves between
// doors or nodes follows within minutes. A provider with a floor raises
// it (deSEC's is an hour).
const TTL = 300

// zoneOf is the longest zone that holds name.
func zoneOf(zones []string, name string) (string, bool) {
	name = clean(name)
	best := ""
	for _, z := range zones {
		z = clean(z)
		if (name == z || strings.HasSuffix(name, "."+z)) && len(z) > len(best) {
			best = z
		}
	}
	return best, best != ""
}

func clean(name string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(name), "."))
}

// Names publishes names through a provider. The zone list is kept a few
// minutes: Covers is asked once per name per pass, and most providers
// count calls.
type Names struct {
	P Provider
	// Now is the clock; time.Now when nil.
	Now func() time.Time

	mu      sync.Mutex
	zones   []string
	fetched time.Time
	// txt serialises the challenges of one name: a certificate for a
	// name and its wildcard writes two values on the same record set, and
	// two read-modify-writes at once would lose one.
	txt sync.Map
}

func (n *Names) now() time.Time {
	if n.Now != nil {
		return n.Now()
	}
	return time.Now()
}

// Zones is the provider's zone list, at most five minutes old.
func (n *Names) Zones(ctx context.Context) ([]string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.zones != nil && n.now().Sub(n.fetched) < 5*time.Minute {
		return n.zones, nil
	}
	z, err := n.P.Zones(ctx)
	if err != nil {
		return nil, err
	}
	n.zones, n.fetched = z, n.now()
	return z, nil
}

// Zone is the zone name is in, or an error naming the provider when it
// manages none that holds it.
func (n *Names) Zone(ctx context.Context, name string) (string, error) {
	zones, err := n.Zones(ctx)
	if err != nil {
		return "", err
	}
	z, ok := zoneOf(zones, name)
	if !ok {
		return "", fmt.Errorf("%s manages no zone that holds %s", n.P.Name(), clean(name))
	}
	return z, nil
}

// Covers says whether the provider manages the zone name is in.
func (n *Names) Covers(ctx context.Context, name string) (bool, error) {
	zones, err := n.Zones(ctx)
	if err != nil {
		return false, err
	}
	_, ok := zoneOf(zones, name)
	return ok, nil
}

// ErrNoTunnel is a tunnel asked of a provider that has none: only
// Cloudflare's DNS can point a name at a Cloudflare tunnel.
var ErrNoTunnel = errors.New("the tunnel door needs Cloudflare's DNS for this name: point it at this machine's ports door, or move its zone to Cloudflare")

// Publish points name at ip (the ports door). The A record replaces
// whatever A record set and CNAME the name had: the publisher asked
// Foreign first and the operator said to take it, or there was nothing.
// A CNAME cannot live beside an A record, so it goes after the A is in:
// the other order leaves the name answering nothing for a moment.
func (n *Names) Publish(ctx context.Context, name, door, ip string) error {
	if door == "tunnel" {
		return ErrNoTunnel
	}
	if ip == "" {
		return errors.New("the ports door needs the machine's public ip")
	}
	z, err := n.Zone(ctx, name)
	if err != nil {
		return err
	}
	name = clean(name)
	if cn, err := n.P.Get(ctx, z, name, "CNAME"); err != nil {
		return err
	} else if len(cn) > 0 {
		if err := n.P.Set(ctx, z, name, "CNAME", nil, TTL); err != nil {
			return err
		}
	}
	return n.P.Set(ctx, z, name, "A", []string{ip}, TTL)
}

// Unpublish removes ip from name's A record set, and leaves every other
// value: a record pointing anywhere else was written by someone else, and
// removing it would take down whatever it serves.
func (n *Names) Unpublish(ctx context.Context, name, ip string) error {
	if ip == "" {
		return nil
	}
	z, err := n.Zone(ctx, name)
	if err != nil {
		return err
	}
	name = clean(name)
	vals, err := n.P.Get(ctx, z, name, "A")
	if err != nil {
		return err
	}
	keep := slices.DeleteFunc(slices.Clone(vals), func(v string) bool { return v == ip })
	if len(keep) == len(vals) {
		return nil
	}
	return n.P.Set(ctx, z, name, "A", keep, TTL)
}

// Foreign says which A, AAAA or CNAME records on name point somewhere
// that is not one of ips, as "A 1.2.3.4, CNAME x.example"; empty when
// there are none.
func (n *Names) Foreign(ctx context.Context, name string, ips ...string) (string, error) {
	z, err := n.Zone(ctx, name)
	if err != nil {
		return "", err
	}
	name = clean(name)
	var found []string
	for _, typ := range []string{"A", "AAAA", "CNAME"} {
		vals, err := n.P.Get(ctx, z, name, typ)
		if err != nil {
			return "", err
		}
		for _, v := range vals {
			if !slices.Contains(ips, v) {
				found = append(found, typ+" "+v)
			}
		}
	}
	return strings.Join(found, ", "), nil
}

// Describe is what name points at now, as "A 1.2.3.4" (the first of A,
// AAAA, CNAME that has a value), or "".
func (n *Names) Describe(ctx context.Context, name string) (string, error) {
	z, err := n.Zone(ctx, name)
	if err != nil {
		return "", err
	}
	for _, typ := range []string{"A", "AAAA", "CNAME"} {
		vals, err := n.P.Get(ctx, z, clean(name), typ)
		if err != nil {
			return "", err
		}
		if len(vals) > 0 {
			return typ + " " + vals[0], nil
		}
	}
	return "", nil
}

// SetTXT adds value to name's TXT record set (an ACME dns-01 challenge)
// and returns how to remove exactly that value, leaving any other TXT on
// the name alone.
func (n *Names) SetTXT(ctx context.Context, name, value string) (func(context.Context) error, error) {
	z, err := n.Zone(ctx, name)
	if err != nil {
		return nil, err
	}
	name = clean(name)
	lock := n.lock(name)
	lock.Lock()
	defer lock.Unlock()
	vals, err := n.P.Get(ctx, z, name, "TXT")
	if err != nil {
		return nil, err
	}
	if !slices.Contains(vals, value) {
		if err := n.P.Set(ctx, z, name, "TXT", append(slices.Clone(vals), value), 60); err != nil {
			return nil, err
		}
	}
	return func(ctx context.Context) error {
		lock.Lock()
		defer lock.Unlock()
		vals, err := n.P.Get(ctx, z, name, "TXT")
		if err != nil {
			return err
		}
		keep := slices.DeleteFunc(slices.Clone(vals), func(v string) bool { return v == value })
		if len(keep) == len(vals) {
			return nil
		}
		return n.P.Set(ctx, z, name, "TXT", keep, 60)
	}, nil
}

func (n *Names) lock(name string) *sync.Mutex {
	l, _ := n.txt.LoadOrStore(name, &sync.Mutex{})
	return l.(*sync.Mutex)
}
