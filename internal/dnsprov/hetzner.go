package dnsprov

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"
)

// Hetzner is Hetzner's DNS through its Cloud API (zones and record sets
// at api.hetzner.cloud), with an API token of the Cloud project that holds
// the zones. Writes there are actions that finish a moment later; each
// is waited for, so the next read sees it.
type Hetzner struct {
	Token string
	// BaseURL is for tests.
	BaseURL string
	HTTP    *http.Client
}

func (h *Hetzner) Name() string { return "Hetzner" }

func (h *Hetzner) base() string {
	if h.BaseURL != "" {
		return h.BaseURL
	}
	return "https://api.hetzner.cloud/v1"
}

func (h *Hetzner) do(ctx context.Context, method, path string, body, out any) error {
	_, err := call(ctx, h.HTTP, "Hetzner", method, h.base()+path, func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+h.Token) }, body, out)
	return err
}

type hzAction struct {
	ID     int64  `json:"id"`
	Status string `json:"status"`
	Error  *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// wait follows an action until it is done, for at most half a minute.
func (h *Hetzner) wait(ctx context.Context, a *hzAction) error {
	for deadline := time.Now().Add(30 * time.Second); a != nil && a.ID != 0; {
		switch a.Status {
		case "success":
			return nil
		case "error":
			if a.Error != nil {
				return fmt.Errorf("Hetzner: %s: %s", a.Error.Code, a.Error.Message)
			}
			return fmt.Errorf("Hetzner: action %d failed", a.ID)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("Hetzner: action %d still running after 30s", a.ID)
		}
		select {
		case <-time.After(500 * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
		var out struct {
			Action hzAction `json:"action"`
		}
		if err := h.do(ctx, http.MethodGet, fmt.Sprintf("/actions/%d", a.ID), nil, &out); err != nil {
			return err
		}
		a = &out.Action
	}
	return nil
}

func (h *Hetzner) Zones(ctx context.Context) ([]string, error) {
	var names []string
	for page := 1; page <= 100; page++ {
		var out struct {
			Zones []struct {
				Name string `json:"name"`
			} `json:"zones"`
			Meta struct {
				Pagination struct {
					NextPage *int `json:"next_page"`
				} `json:"pagination"`
			} `json:"meta"`
		}
		if err := h.do(ctx, http.MethodGet, fmt.Sprintf("/zones?per_page=100&page=%d", page), nil, &out); err != nil {
			return nil, err
		}
		for _, z := range out.Zones {
			names = append(names, clean(z.Name))
		}
		if out.Meta.Pagination.NextPage == nil || len(out.Zones) == 0 {
			break
		}
	}
	return names, nil
}

func (h *Hetzner) rrsetPath(zone, name, typ string) string {
	return "/zones/" + url.PathEscape(clean(zone)) + "/rrsets/" + url.PathEscape(relative(zone, name)) + "/" + url.PathEscape(typ)
}

type hzRecord struct {
	Value string `json:"value"`
}

func (h *Hetzner) Get(ctx context.Context, zone, name, typ string) ([]string, error) {
	var out struct {
		RRSet struct {
			Records []hzRecord `json:"records"`
		} `json:"rrset"`
	}
	if err := h.do(ctx, http.MethodGet, h.rrsetPath(zone, name, typ), nil, &out); err != nil {
		if notFound(err) {
			return nil, nil
		}
		return nil, err
	}
	var vals []string
	for _, r := range out.RRSet.Records {
		vals = append(vals, fromAPI(typ, r.Value))
	}
	return vals, nil
}

// Set adds what is missing before it removes what is no longer wanted,
// so the name never answers nothing in between; a set left with nothing
// is deleted.
func (h *Hetzner) Set(ctx context.Context, zone, name, typ string, values []string, ttl int) error {
	cur, err := h.Get(ctx, zone, name, typ)
	if err != nil {
		return err
	}
	path := h.rrsetPath(zone, name, typ)
	var act struct {
		Action *hzAction `json:"action"`
	}
	if len(values) == 0 {
		if cur == nil {
			return nil
		}
		if err := h.do(ctx, http.MethodDelete, path, nil, &act); err != nil && !notFound(err) {
			return err
		}
		return h.wait(ctx, act.Action)
	}
	recs := func(vs []string) []hzRecord {
		out := make([]hzRecord, 0, len(vs))
		for _, v := range vs {
			out = append(out, hzRecord{Value: toAPI(typ, v)})
		}
		return out
	}
	if cur == nil {
		body := map[string]any{"name": relative(zone, name), "type": typ, "ttl": max(ttl, 60), "records": recs(values)}
		if err := h.do(ctx, http.MethodPost, "/zones/"+url.PathEscape(clean(zone))+"/rrsets", body, &act); err != nil {
			return err
		}
		return h.wait(ctx, act.Action)
	}
	var add, del []string
	for _, v := range values {
		if !slices.Contains(cur, v) {
			add = append(add, v)
		}
	}
	for _, v := range cur {
		if !slices.Contains(values, v) {
			del = append(del, v)
		}
	}
	if len(add) > 0 {
		if err := h.do(ctx, http.MethodPost, path+"/actions/add_records", map[string]any{"records": recs(add), "ttl": max(ttl, 60)}, &act); err != nil {
			return err
		}
		if err := h.wait(ctx, act.Action); err != nil {
			return err
		}
	}
	if len(del) > 0 {
		act.Action = nil
		if err := h.do(ctx, http.MethodPost, path+"/actions/remove_records", map[string]any{"records": recs(del)}, &act); err != nil {
			return err
		}
		return h.wait(ctx, act.Action)
	}
	return nil
}

// Probe reads the zones: a token that cannot is refused there.
func (h *Hetzner) Probe(ctx context.Context) ([]string, error) { return h.Zones(ctx) }
