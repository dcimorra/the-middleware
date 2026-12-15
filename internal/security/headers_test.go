package security

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// humanClick is the rule the link door asked for: on go.shop.example only,
// a GET without Sec-Fetch-Site same-site or cross-site goes to the product
// page; the assistants that follow links for a person get through.
func humanClick(mode string) *Rules {
	return &Rules{Headers: []HeaderRule{{
		Name:    "human-click",
		Hosts:   []string{"go.shop.example"},
		Methods: []string{"GET"},
		Require: map[string][]string{"Sec-Fetch-Site": {"same-site", "cross-site"}},
		Except:  []string{"ChatGPT-User", "Claude-User", "Perplexity-User", "OAI-SearchBot"},
		Action:  "redirect",
		To:      "https://shop.example/item/{path}?ref={query.ref}",
		Mode:    mode,
	}}}
}

type tally struct {
	mu sync.Mutex
	n  map[string]int
}

func (t *tally) add(domain, rule, outcome string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.n[domain+"/"+rule+"/"+outcome]++
}

func (t *tally) get(k string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.n[k]
}

// headerDoor is a door in front of a process that answers 200 and counts
// what reached it, the way the house sits in front of a site.
func headerDoor(t *testing.T, rules *Rules) (http.Handler, *Door, *tally, *int) {
	t.Helper()
	if _, err := Compile(rules); err != nil {
		t.Fatal(err)
	}
	tl := &tally{n: map[string]int{}}
	d := New(Options{
		Lookup: func(host string) (Site, bool) { return Site{Domain: "shop.example", Rules: rules}, true },
		Tally:  tl.add,
	})
	reached := new(int)
	h := d.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { *reached++; w.WriteHeader(200) }))
	return h, d, tl, reached
}

func click(h http.Handler, method, url, ua, fetchSite string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, url, nil)
	r.Header.Set("User-Agent", ua)
	if fetchSite != "" {
		r.Header.Set("Sec-Fetch-Site", fetchSite)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

func TestAHeaderRuleSendsWhatNoPersonClickedToTheProductPage(t *testing.T) {
	h, d, tl, reached := headerDoor(t, humanClick(""))

	rec := click(h, "GET", "http://go.shop.example/X42?ref=mail&u=1", chrome, "")
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "https://shop.example/item/X42?ref=mail" || *reached != 0 {
		t.Fatalf("no header: %d %q, reached %d", rec.Code, rec.Header().Get("Location"), *reached)
	}
	if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Vary") != "Sec-Fetch-Site" {
		t.Fatalf("a redirect that depends on a header was cacheable: %v", rec.Header())
	}
	if rec := click(h, "GET", "http://go.shop.example/X42", chrome, "none"); rec.Code != http.StatusFound {
		t.Fatalf("typed in the address bar: %d", rec.Code)
	}
	if rec := click(h, "GET", "http://go.shop.example/X42", chrome, "Same-Site"); rec.Code != 200 {
		t.Fatalf("a click on a page: %d", rec.Code)
	}
	if rec := click(h, "GET", "http://go.shop.example/X42", chrome, "cross-site"); rec.Code != 200 {
		t.Fatalf("a click on another site: %d", rec.Code)
	}
	if rec := click(h, "GET", "http://go.shop.example/X42", "Mozilla/5.0 (compatible; ChatGPT-User/1.0; +https://openai.com/bot)", ""); rec.Code != 200 {
		t.Fatalf("an assistant following a link for a person: %d", rec.Code)
	}
	// The API shares the process and is called by programs.
	if rec := click(h, "GET", "http://api.shop.example/v1/items", "Go-http-client/2.0", ""); rec.Code != 200 {
		t.Fatalf("another name of the same site: %d", rec.Code)
	}
	// A method the redirect is not for is refused outright.
	for _, m := range []string{"HEAD", "POST"} {
		if rec := click(h, m, "http://go.shop.example/X42", chrome, ""); rec.Code != http.StatusForbidden {
			t.Fatalf("%s without the header: %d", m, rec.Code)
		}
	}
	if rec := click(h, "POST", "http://go.shop.example/X42", chrome, "same-site"); rec.Code != 200 {
		t.Fatalf("POST with the header: %d", rec.Code)
	}
	if *reached != 5 {
		t.Fatalf("%d requests reached the process, want 5", *reached)
	}
	for k, want := range map[string]int{"pass": 3, "fail": 4, "except": 1} {
		if got := tl.get("shop.example/human-click/" + k); got != want {
			t.Errorf("tally %s = %d, want %d", k, got, want)
		}
	}
	blocks := d.Recent("shop.example")
	if len(blocks) != 4 || blocks[0].Reason != ByHeader || blocks[0].Rule != "human-click" || blocks[0].Action != ActionDeny ||
		blocks[3].Action != ActionRedirect || blocks[3].What != "Sec-Fetch-Site missing" || blocks[0].Report {
		t.Fatalf("blocks: %+v", blocks)
	}
}

func TestAHeaderRuleInReportModeLetsEverythingThroughAndSaysWhatItWouldHaveDone(t *testing.T) {
	h, d, tl, reached := headerDoor(t, humanClick("report"))
	for _, c := range []struct{ method, fetch string }{{"GET", ""}, {"GET", "none"}, {"HEAD", ""}, {"GET", "same-site"}} {
		if rec := click(h, c.method, "http://go.shop.example/X", chrome, c.fetch); rec.Code != 200 {
			t.Fatalf("%s %q in report mode: %d", c.method, c.fetch, rec.Code)
		}
	}
	if *reached != 4 {
		t.Fatalf("reached %d", *reached)
	}
	if tl.get("shop.example/human-click/fail") != 3 || tl.get("shop.example/human-click/pass") != 1 {
		t.Fatalf("tally %v", tl.n)
	}
	blocks := d.Recent("shop.example")
	if len(blocks) != 3 || !blocks[0].Report || blocks[0].Action != ActionDeny || blocks[1].Action != ActionRedirect {
		t.Fatalf("blocks: %+v", blocks)
	}
	// A flood in report mode does not push out what was really refused.
	for i := 0; i < 200; i++ {
		click(h, "GET", "http://go.shop.example/X", chrome, "")
	}
	click(h, "GET", "http://go.shop.example/.env", chrome, "")
	var real, report int
	for _, b := range d.Recent("shop.example") {
		if b.Report {
			report++
		} else {
			real++
		}
	}
	if real != 1 || report != keep {
		t.Fatalf("real %d, report %d", real, report)
	}
}

func TestAHeaderRuleDeniesWithA403WhenAskedTo(t *testing.T) {
	rules := &Rules{Headers: []HeaderRule{{Name: "fetch", Require: map[string][]string{"sec-fetch-site": {"same-origin"}}}}}
	h, _, _, _ := headerDoor(t, rules)
	rec := click(h, "GET", "http://shop.example/", chrome, "")
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "link on a page") {
		t.Fatalf("got %d:\n%s", rec.Code, rec.Body.String())
	}
	if rec := click(h, "GET", "http://shop.example/", chrome, "same-origin"); rec.Code != 200 {
		t.Fatalf("with the header: %d", rec.Code)
	}
}

func TestARedirectTemplateFillsInThePartsOfTheRequest(t *testing.T) {
	r := httptest.NewRequest("GET", "http://go.shop.example/a%20b/c?ref=x%26y&z=1", nil)
	for to, want := range map[string]string{
		"https://shop.example/item/{path}?ref={query.ref}": "https://shop.example/item/a%20b/c?ref=x%26y",
		"https://shop.example/{path}?{query}":              "https://shop.example/a%20b/c?ref=x%26y&z=1",
		"/landing?from={host}&missing={query.nope}":        "/landing?from=go.shop.example&missing=",
	} {
		if got := expand(to, r, "go.shop.example"); got != want {
			t.Errorf("%s: %s, want %s", to, got, want)
		}
	}
	// Leading slashes go, so a path cannot turn into another host.
	r = httptest.NewRequest("GET", "http://go.shop.example//evil.example/x", nil)
	if got := expand("/{path}", r, "go.shop.example"); got != "/evil.example/x" {
		t.Errorf("got %s", got)
	}
}

func TestAMisspeltHeaderRuleIsAnError(t *testing.T) {
	ok := HeaderRule{Name: "a", Require: map[string][]string{"Sec-Fetch-Site": {"same-site"}}}
	bad := []func(*HeaderRule){
		func(r *HeaderRule) { r.Name = "" },
		func(r *HeaderRule) { r.Name = "two words" },
		func(r *HeaderRule) { r.Require = nil },
		func(r *HeaderRule) { r.Require = map[string][]string{"Sec-Fetch-Site": {""}} },
		func(r *HeaderRule) { r.Require = map[string][]string{"Bad Header": {"x"}} },
		func(r *HeaderRule) { r.Action = "block" },
		func(r *HeaderRule) { r.Mode = "dry" },
		func(r *HeaderRule) { r.Action = "redirect" },
		func(r *HeaderRule) { r.To = "https://x.example/" },
		func(r *HeaderRule) { r.Action, r.To = "redirect", "https://{query.to}/" },
		func(r *HeaderRule) { r.Action, r.To = "redirect", "https://shop.example{path}" },
		func(r *HeaderRule) { r.Action, r.To = "redirect", "//evil.example/{path}" },
		func(r *HeaderRule) { r.Action, r.To = "redirect", "javascript:alert(1)" },
		func(r *HeaderRule) { r.Action, r.To = "redirect", "/item/{file}" },
		func(r *HeaderRule) { r.Action, r.To = "redirect", "/item/{path" },
		func(r *HeaderRule) { r.Except = []string{"x"} },
		func(r *HeaderRule) { r.Methods = []string{"G E T"} },
		func(r *HeaderRule) { r.Hosts = []string{"bad host"} },
	}
	for i, mod := range bad {
		r := ok
		mod(&r)
		if _, err := Compile(&Rules{Headers: []HeaderRule{r}}); err == nil {
			t.Errorf("%d: %+v compiled", i, r)
		}
	}
	if _, err := Compile(&Rules{Headers: []HeaderRule{ok, ok}}); err == nil {
		t.Error("two rules with one name compiled")
	}
	if _, err := Compile(humanClick("report")); err != nil {
		t.Fatal(err)
	}
}

func TestAHeaderRuleAppliesToAWildcardName(t *testing.T) {
	rules := &Rules{Headers: []HeaderRule{{Name: "a", Hosts: []string{"*.shop.example"}, Require: map[string][]string{"X-A": {"1"}}}}}
	f := compile(t, rules)
	for host, applies := range map[string]bool{"go.shop.example": true, "a.b.shop.example": true, "shop.example": false, "go.other.example": false} {
		r := httptest.NewRequest("GET", "http://"+host+"/", nil)
		if got := len(f.DecideHeaders(r, host)) > 0; got != applies {
			t.Errorf("%s: applies %v", host, got)
		}
	}
}
