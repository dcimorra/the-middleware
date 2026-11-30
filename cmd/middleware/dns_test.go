package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/dcimorra/the-middleware/internal/events"
	"github.com/dcimorra/the-middleware/internal/modules"
	"github.com/dcimorra/the-middleware/internal/modules/dnsapi"
)

// A house with deSEC enabled and no Cloudflare publishes a name of
// deSEC's zone through it, says a name of no zone is nobody's, and holds
// a certificate challenge there: the path every publish and every dns-01
// certificate takes once Cloudflare is not the only provider.
func TestTheHousePublishesThroughAProviderThatIsNotCloudflare(t *testing.T) {
	var mu sync.Mutex
	sets := map[string][]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Token secret" {
			w.WriteHeader(401)
			return
		}
		p := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == "GET" && len(p) == 1:
			_, _ = w.Write([]byte(`[{"name":"shop.example","minimum_ttl":3600}]`))
		case r.Method == "GET" && len(p) == 5:
			sub := strings.Trim(p[3], "@")
			v, ok := sets[sub+"/"+p[4]]
			if !ok {
				w.WriteHeader(404)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"records": v})
		case r.Method == "PATCH":
			var body []struct {
				Subname, Type string
				Records       []string
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			for _, b := range body {
				if len(b.Records) == 0 {
					delete(sets, b.Subname+"/"+b.Type)
				} else {
					sets[b.Subname+"/"+b.Type] = b.Records
				}
			}
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	root := t.TempDir()
	mgr, err := modules.New(root, events.New(""))
	if err != nil {
		t.Fatal(err)
	}
	mods := dnsapi.New(mgr)
	for _, m := range mods {
		m.BaseURL = srv.URL
		mgr.Register(m)
	}
	ctx := context.Background()
	if lines, err := mgr.Enable(ctx, dnsapi.KeyDeSEC, modules.Config{"token": "secret"}, nil); err != nil {
		t.Fatalf("enable: %v %v", err, lines)
	}
	d := houseDNS{set: &moduleSet{Manager: mgr, DNS: mods}}
	if !d.Enabled() {
		t.Fatal("a DNS module is on and the house does not know it")
	}
	if ok, err := d.Covers(ctx, "www.shop.example"); !ok || err != nil {
		t.Fatalf("covers: %v %v", ok, err)
	}
	if ok, err := d.Covers(ctx, "other.example"); ok || err != nil {
		t.Fatalf("another zone: %v %v", ok, err)
	}
	if err := d.Publish(ctx, "www.shop.example", "ports", "203.0.113.4"); err != nil {
		t.Fatal(err)
	}
	info, err := d.Describe(ctx, []string{"www.shop.example", "other.example"})
	if err != nil || info["www.shop.example"].DNS != "A 203.0.113.4" {
		t.Fatalf("describe: %v %v", info, err)
	}
	solver := houseDNS01(d)
	if !solver.Covers("www.shop.example") || solver.Covers("other.example") {
		t.Fatal("the dns-01 solver does not see deSEC's zones")
	}
	undo, err := solver.Set(ctx, "_acme-challenge.www.shop.example", "proof")
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got := sets["_acme-challenge.www/TXT"]
	mu.Unlock()
	if len(got) != 1 || got[0] != `"proof"` {
		t.Fatalf("challenge: %v", got)
	}
	if err := undo(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.Publish(ctx, "www.shop.example", "tunnel", ""); err == nil || !strings.Contains(err.Error(), "Cloudflare") {
		t.Fatalf("tunnel without Cloudflare: %v", err)
	}
}
