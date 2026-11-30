// Package dnsapi is the DNS providers that are not Cloudflare, as modules:
// RFC 2136 (any server that takes signed dynamic updates), Hetzner and
// deSEC. Enabled, a provider publishes the names of the zones it manages
// and answers the ACME dns-01 challenges for them, exactly as the
// cloudflare module does for its zones; none of them has a tunnel, so a
// name of theirs comes in by the ports door. Several may be on at once:
// each name goes to the provider that manages its zone.
package dnsapi

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/dcimorra/the-middleware/internal/dnsprov"
	"github.com/dcimorra/the-middleware/internal/modules"
)

// Module keys.
const (
	KeyRFC2136 = "dns-rfc2136"
	KeyHetzner = "dns-hetzner"
	KeyDeSEC   = "dns-desec"
)

// Keys are every provider here, in the order a name is offered to them.
var Keys = []string{KeyRFC2136, KeyHetzner, KeyDeSEC}

// Module is one provider. Its Names is rebuilt when its config changes,
// and kept otherwise: it holds the zone list for a few minutes and the
// challenges' locks.
type Module struct {
	mgr   *modules.Manager
	key   string
	name  string
	desc  string
	needs []modules.Need
	build func(modules.Config) (dnsprov.Provider, error)
	probe func(ctx context.Context, p dnsprov.Provider, zones []string) []modules.Line
	// HTTP and BaseURL are for tests.
	HTTP    *http.Client
	BaseURL string

	mu    sync.Mutex
	cfg   string
	names *dnsprov.Names
}

func (m *Module) Key() string                                                 { return m.key }
func (m *Module) Name() string                                                { return m.name }
func (m *Module) Description() string                                         { return m.desc }
func (m *Module) Needs() []modules.Need                                       { return m.needs }
func (m *Module) Install(context.Context, modules.Config, func(string)) error { return nil }
func (m *Module) Enable(context.Context, modules.Config) error                { return nil }
func (m *Module) Disable(context.Context) error                               { return nil }
func (m *Module) Routes() map[string]http.Handler                             { return nil }

// Verify reads the zones and proves the key or token can write without
// writing (RFC 2136's probe is an update whose prerequisite cannot hold;
// the APIs are asked for a record set of the first zone).
func (m *Module) Verify(ctx context.Context, cfg modules.Config) []modules.Line {
	p, err := m.build(cfg)
	if err != nil {
		return []modules.Line{modules.Fail(err.Error())}
	}
	zones, err := p.Zones(ctx)
	if err != nil {
		return []modules.Line{modules.Fail("cannot list the zones: " + err.Error())}
	}
	if len(zones) == 0 {
		return []modules.Line{modules.Fail("no zones: the house would have nothing to publish here")}
	}
	shown := zones
	if len(shown) > 3 {
		shown = append(append([]string{}, shown[:3]...), "…")
	}
	lines := []modules.Line{modules.OK(fmt.Sprintf("zones: %d (%s)", len(zones), strings.Join(shown, ", ")))}
	return append(lines, m.probe(ctx, p, zones)...)
}

// Names is the provider as the publisher and the ACME solver use it, or
// nil while the module is off or not configured.
func (m *Module) Names() *dnsprov.Names {
	if !m.mgr.Enabled(m.key) {
		return nil
	}
	cfg, err := m.mgr.Config(m.key)
	if err != nil {
		return nil
	}
	sig := fmt.Sprint(map[string]string(cfg))
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.names != nil && m.cfg == sig {
		return m.names
	}
	p, err := m.build(cfg)
	if err != nil {
		return nil
	}
	m.names, m.cfg = &dnsprov.Names{P: p}, sig
	return m.names
}

func readable(ctx context.Context, p dnsprov.Provider, zones []string) []modules.Line {
	if _, err := p.Get(ctx, zones[0], zones[0], "A"); err != nil {
		return []modules.Line{modules.Fail(fmt.Sprintf("cannot read the records of %s: %v", zones[0], err))}
	}
	return []modules.Line{
		modules.OK("can read the records of " + zones[0]),
		modules.Skip("writing is not tried here, so nothing changes: the first publish or certificate does it, and says so if it is refused"),
	}
}

// New builds the three modules over the manager that holds their config.
func New(mgr *modules.Manager) []*Module {
	rfc := &Module{mgr: mgr, key: KeyRFC2136, name: "DNS: RFC 2136",
		desc: "Publishes names and answers certificate challenges on any DNS server that takes signed dynamic updates (BIND, Knot, PowerDNS…)",
		needs: []modules.Need{
			{Key: "server", Label: "Primary server", Help: "host or host:port of the zone's primary, which must answer for it with authority and take updates (port 53 when left out)."},
			{Key: "zones", Label: "Zones", Help: "The zones the key may update, separated by commas: example.com, example.org"},
			{Key: "key_name", Label: "TSIG key name", Help: "The key's name as the server knows it, e.g. middleware-key."},
			{Key: "algorithm", Label: "TSIG algorithm", Optional: true, Options: []string{"hmac-sha256", "hmac-sha512", "hmac-sha384", "hmac-sha224", "hmac-sha1"}, Help: "hmac-sha256 when left empty."},
			{Key: "secret", Label: "TSIG secret", Secret: true, Help: "The key's secret, base64, as in the server's key statement (tsig-keygen prints one)."},
		}}
	rfc.build = func(cfg modules.Config) (dnsprov.Provider, error) {
		var zones []string
		for _, z := range strings.FieldsFunc(cfg["zones"], func(r rune) bool { return r == ',' || r == ' ' || r == '\n' }) {
			zones = append(zones, z)
		}
		if strings.TrimSpace(cfg["server"]) == "" || len(zones) == 0 || cfg["key_name"] == "" || cfg["secret"] == "" {
			return nil, fmt.Errorf("rfc2136: server, zones, key name and secret are all needed")
		}
		return &dnsprov.RFC2136{Server: cfg["server"], ZoneList: zones, KeyName: cfg["key_name"], Algorithm: cfg["algorithm"], Secret: cfg["secret"]}, nil
	}
	rfc.probe = func(ctx context.Context, p dnsprov.Provider, zones []string) []modules.Line {
		c := p.(*dnsprov.RFC2136)
		var lines []modules.Line
		for _, z := range zones {
			if _, err := c.Get(ctx, z, z, "SOA"); err != nil {
				lines = append(lines, modules.Fail(err.Error()))
				continue
			}
			if err := c.Probe(ctx, z); err != nil {
				lines = append(lines, modules.Fail(fmt.Sprintf("%s: the key cannot update it: %v", z, err)))
				continue
			}
			lines = append(lines, modules.OK(z+": answers with authority, and takes the key (checked with an update that changes nothing)"))
		}
		return lines
	}

	hz := &Module{mgr: mgr, key: KeyHetzner, name: "DNS: Hetzner",
		desc:  "Publishes names and answers certificate challenges for the zones in a Hetzner Cloud project",
		needs: []modules.Need{{Key: "token", Label: "API token", Secret: true, Help: "A Read & Write API token of the Hetzner Cloud project that holds the zones (Console → project → Security → API tokens)."}},
		probe: readable}
	hz.build = func(cfg modules.Config) (dnsprov.Provider, error) {
		if cfg["token"] == "" {
			return nil, fmt.Errorf("hetzner: no token")
		}
		return &dnsprov.Hetzner{Token: cfg["token"], BaseURL: hz.BaseURL, HTTP: hz.HTTP}, nil
	}

	ds := &Module{mgr: mgr, key: KeyDeSEC, name: "DNS: deSEC",
		desc:  "Publishes names and answers certificate challenges for the domains of a deSEC account (desec.io, free)",
		needs: []modules.Need{{Key: "token", Label: "API token", Secret: true, Help: "A token of the deSEC account (desec.io → Token Management), allowed to manage the domains' records."}},
		probe: readable}
	ds.build = func(cfg modules.Config) (dnsprov.Provider, error) {
		if cfg["token"] == "" {
			return nil, fmt.Errorf("desec: no token")
		}
		return &dnsprov.DeSEC{Token: cfg["token"], BaseURL: ds.BaseURL, HTTP: ds.HTTP}, nil
	}
	return []*Module{rfc, hz, ds}
}
