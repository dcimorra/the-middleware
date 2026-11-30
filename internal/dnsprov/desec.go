package dnsprov

import (
	"context"
	"net/http"
	"net/url"
	"sync"
)

// DeSEC is deSEC (desec.io), the free DNS hosting run by a non-profit,
// with a token of the account that holds the domains. It replaces record
// sets whole, which is the shape Set already has. Each domain has a
// floor for TTLs (minimum_ttl, often an hour), and a lower one is raised
// to it rather than refused.
type DeSEC struct {
	Token string
	// BaseURL is for tests.
	BaseURL string
	HTTP    *http.Client

	mu  sync.Mutex
	min map[string]int
}

func (d *DeSEC) Name() string { return "deSEC" }

func (d *DeSEC) base() string {
	if d.BaseURL != "" {
		return d.BaseURL
	}
	return "https://desec.io/api/v1"
}

func (d *DeSEC) do(ctx context.Context, method, path string, body, out any) error {
	_, err := call(ctx, d.HTTP, "deSEC", method, d.base()+path, func(r *http.Request) { r.Header.Set("Authorization", "Token "+d.Token) }, body, out)
	return err
}

func (d *DeSEC) Zones(ctx context.Context) ([]string, error) {
	var out []struct {
		Name       string `json:"name"`
		MinimumTTL int    `json:"minimum_ttl"`
	}
	if err := d.do(ctx, http.MethodGet, "/domains/", nil, &out); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.min = map[string]int{}
	names := make([]string, 0, len(out))
	for _, z := range out {
		names = append(names, clean(z.Name))
		d.min[clean(z.Name)] = z.MinimumTTL
	}
	return names, nil
}

func (d *DeSEC) ttl(zone string, ttl int) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return max(ttl, d.min[clean(zone)], 60)
}

func (d *DeSEC) rrsetPath(zone, name, typ string) string {
	return "/domains/" + url.PathEscape(clean(zone)) + "/rrsets/" + url.PathEscape(relative(zone, name)) + "/" + url.PathEscape(typ) + "/"
}

func (d *DeSEC) Get(ctx context.Context, zone, name, typ string) ([]string, error) {
	var out struct {
		Records []string `json:"records"`
	}
	if err := d.do(ctx, http.MethodGet, d.rrsetPath(zone, name, typ), nil, &out); err != nil {
		if notFound(err) {
			return nil, nil
		}
		return nil, err
	}
	vals := make([]string, 0, len(out.Records))
	for _, r := range out.Records {
		vals = append(vals, fromAPI(typ, r))
	}
	return vals, nil
}

// Set is one bulk PUT of the set, which creates it, replaces it, or with
// no records deletes it: one write either way, and deSEC counts writes.
func (d *DeSEC) Set(ctx context.Context, zone, name, typ string, values []string, ttl int) error {
	recs := make([]string, 0, len(values))
	for _, v := range values {
		recs = append(recs, toAPI(typ, v))
	}
	sub := relative(zone, name)
	if sub == "@" {
		sub = ""
	}
	body := []map[string]any{{"subname": sub, "type": typ, "ttl": d.ttl(zone, ttl), "records": recs}}
	return d.do(ctx, http.MethodPatch, "/domains/"+url.PathEscape(clean(zone))+"/rrsets/", body, nil)
}
