package dnsprov

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

// store is record sets by "zone/sub/TYPE", as the APIs keep them: values
// in zone-file form (TXT quoted, host names with their dot).
type store struct {
	mu   sync.Mutex
	sets map[string][]string
	ttl  map[string]int
}

func newStore() *store { return &store{sets: map[string][]string{}, ttl: map[string]int{}} }

func (s *store) snapshot(k string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.sets[k])
}

func fakeHetzner(t *testing.T, st *store) *httptest.Server {
	var mu sync.Mutex
	actions := map[string]int{}
	next := 0
	action := func() map[string]any {
		mu.Lock()
		defer mu.Unlock()
		next++
		actions[jsonID(next)] = 0
		return map[string]any{"id": next, "status": "running"}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"unable to authenticate"}}`))
			return
		}
		p := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
		reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		switch {
		case r.Method == "GET" && p[0] == "actions":
			mu.Lock()
			actions[p[1]]++
			mu.Unlock()
			reply(map[string]any{"action": map[string]any{"id": 1, "status": "success"}})
		case r.Method == "GET" && len(p) == 1:
			reply(map[string]any{"zones": []map[string]any{{"id": 1, "name": "example.com"}}, "meta": map[string]any{"pagination": map[string]any{"next_page": nil}}})
		case r.Method == "POST" && len(p) == 3:
			var body struct {
				Name, Type string
				TTL        int
				Records    []struct{ Value string }
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			k := p[1] + "/" + body.Name + "/" + body.Type
			st.mu.Lock()
			for _, rec := range body.Records {
				st.sets[k] = append(st.sets[k], rec.Value)
			}
			st.ttl[k] = body.TTL
			st.mu.Unlock()
			w.WriteHeader(201)
			reply(map[string]any{"action": action()})
		case len(p) >= 5:
			k := p[1] + "/" + p[3] + "/" + p[4]
			st.mu.Lock()
			defer st.mu.Unlock()
			vals, ok := st.sets[k]
			switch {
			case r.Method == "GET" && len(p) == 5:
				if !ok {
					w.WriteHeader(404)
					_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"rrset not found"}}`))
					return
				}
				recs := []map[string]string{}
				for _, v := range vals {
					recs = append(recs, map[string]string{"value": v})
				}
				reply(map[string]any{"rrset": map[string]any{"name": p[3], "type": p[4], "records": recs}})
			case r.Method == "DELETE":
				delete(st.sets, k)
				w.WriteHeader(201)
				reply(map[string]any{"action": action()})
			case r.Method == "POST" && len(p) == 7:
				var body struct{ Records []struct{ Value string } }
				_ = json.NewDecoder(r.Body).Decode(&body)
				for _, rec := range body.Records {
					if p[6] == "add_records" {
						st.sets[k] = append(st.sets[k], rec.Value)
					} else {
						st.sets[k] = slices.DeleteFunc(st.sets[k], func(v string) bool { return v == rec.Value })
					}
				}
				w.WriteHeader(201)
				reply(map[string]any{"action": action()})
			default:
				t.Errorf("hetzner: unexpected %s %s", r.Method, r.URL.Path)
			}
		default:
			t.Errorf("hetzner: unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func jsonID(n int) string { b, _ := json.Marshal(n); return string(b) }

func fakeDeSEC(t *testing.T, st *store) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Token tok" {
			w.WriteHeader(401)
			return
		}
		p := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		switch {
		case r.Method == "GET" && len(p) == 1:
			_, _ = w.Write([]byte(`[{"name":"example.com","minimum_ttl":3600}]`))
		case r.Method == "GET" && len(p) == 5:
			sub := p[3]
			if sub == "@" {
				sub = ""
			}
			vals := st.snapshot(p[1] + "/" + sub + "/" + p[4])
			if vals == nil {
				w.WriteHeader(404)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"records": vals})
		case r.Method == "PATCH" && len(p) == 3:
			var body []struct {
				Subname, Type string
				TTL           int
				Records       []string
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			st.mu.Lock()
			for _, b := range body {
				k := p[1] + "/" + b.Subname + "/" + b.Type
				if len(b.Records) == 0 {
					delete(st.sets, k)
				} else {
					st.sets[k] = b.Records
					st.ttl[k] = b.TTL
				}
			}
			st.mu.Unlock()
		default:
			t.Errorf("desec: unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// The same round through each API: publish over a CNAME someone left,
// a challenge beside another TXT and back, unpublish.
func TestTheAPIProvidersPublishTheSameWay(t *testing.T) {
	cases := []struct {
		name  string
		build func(*testing.T, *store) Provider
		key   func(sub, typ string) string
	}{
		{"hetzner", func(t *testing.T, st *store) Provider {
			return &Hetzner{Token: "tok", BaseURL: fakeHetzner(t, st).URL}
		}, func(sub, typ string) string { return "example.com/" + sub + "/" + typ }},
		{"desec", func(t *testing.T, st *store) Provider {
			return &DeSEC{Token: "tok", BaseURL: fakeDeSEC(t, st).URL}
		}, func(sub, typ string) string {
			if sub == "@" {
				sub = ""
			}
			return "example.com/" + sub + "/" + typ
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := newStore()
			st.sets[tc.key("www", "CNAME")] = []string{"old.example.net."}
			st.sets[tc.key("_acme-challenge", "TXT")] = []string{`"someone else's"`}
			n := &Names{P: tc.build(t, st)}
			ctx := context.Background()
			if f, err := n.Foreign(ctx, "www.example.com", "203.0.113.5"); err != nil || f != "CNAME old.example.net" {
				t.Fatalf("foreign: %q %v", f, err)
			}
			if err := n.Publish(ctx, "www.example.com", "ports", "203.0.113.5"); err != nil {
				t.Fatal(err)
			}
			if got := st.snapshot(tc.key("www", "A")); !slices.Equal(got, []string{"203.0.113.5"}) || st.snapshot(tc.key("www", "CNAME")) != nil {
				t.Fatalf("after publish: %v", st.sets)
			}
			if err := n.Publish(ctx, "example.com", "ports", "203.0.113.5"); err != nil {
				t.Fatal(err)
			}
			if got := st.snapshot(tc.key("@", "A")); !slices.Equal(got, []string{"203.0.113.5"}) {
				t.Fatalf("apex: %v", st.sets)
			}
			undo, err := n.SetTXT(ctx, "_acme-challenge.example.com", "tok-1")
			if err != nil {
				t.Fatal(err)
			}
			if got := st.snapshot(tc.key("_acme-challenge", "TXT")); !slices.Contains(got, `"tok-1"`) || len(got) != 2 {
				t.Fatalf("challenge: %v", got)
			}
			if err := undo(ctx); err != nil {
				t.Fatal(err)
			}
			if got := st.snapshot(tc.key("_acme-challenge", "TXT")); !slices.Equal(got, []string{`"someone else's"`}) {
				t.Fatalf("cleanup: %v", got)
			}
			if err := n.Unpublish(ctx, "www.example.com", "203.0.113.5"); err != nil {
				t.Fatal(err)
			}
			if got := st.snapshot(tc.key("www", "A")); got != nil {
				t.Fatalf("unpublish: %v", got)
			}
			if tc.name == "desec" {
				st.mu.Lock()
				ttl := st.ttl[tc.key("@", "A")]
				st.mu.Unlock()
				if ttl != 3600 {
					t.Fatalf("deSEC's floor was not kept: %d", ttl)
				}
			}
		})
	}
}

func TestABadTokenIsSaid(t *testing.T) {
	st := newStore()
	h := &Hetzner{Token: "nope", BaseURL: fakeHetzner(t, st).URL}
	if _, err := h.Zones(context.Background()); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("got %v", err)
	}
}

func TestTXTValuesRoundTripInZoneFileForm(t *testing.T) {
	long := strings.Repeat("a", 300)
	for _, v := range []string{"plain", `with "quotes"`, long} {
		if got := fromAPI("TXT", toAPI("TXT", v)); got != v {
			t.Errorf("%q came back %q", v, got)
		}
	}
	if toAPI("CNAME", "x.example.") != "x.example." || fromAPI("CNAME", "X.Example.") != "x.example" {
		t.Fatal("cname")
	}
}
