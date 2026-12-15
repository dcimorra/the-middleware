package security

import (
	"net"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/dcimorra/the-middleware/internal/edge"

	"github.com/dcimorra/the-middleware/internal/pages"
)

// Site is what the door needs to know about the site a request is for.
type Site struct {
	Domain string
	// Rules are the manifest's; the door compiles them once per pointer,
	// and a reloaded manifest is a new pointer.
	Rules *Rules
	// More are the rules of the service that answers the request, for a
	// site with services: judged after the site's, never instead of them.
	// Service names it, which is what they are compiled under.
	More         *Rules
	Service      string
	Title, Theme string
}

// Lookup resolves a host to its site.
type Lookup func(host string) (Site, bool)

// Options configure a Door.
type Options struct {
	Lookup Lookup
	// LookupRequest, when set, resolves the request instead of its host:
	// a host and a path name one of a site's services.
	LookupRequest func(r *http.Request) (Site, bool)
	// Host is the site name a request is for (proxy.Host); nil is the
	// Host header without its port.
	Host func(r *http.Request) string
	// ClientIP and Country are the edge's; nil means RemoteAddr and "".
	ClientIP func(r *http.Request) net.IP
	Country  func(r *http.Request, ip net.IP) string
	Now      func() time.Time
	// Tally, when set, is told what each header rule said of each request
	// it looked at (HeaderPass, HeaderFail, HeaderExcept). It is called on
	// the path of every request to those names: it must count in memory.
	Tally func(domain, rule, outcome string)
}

// Door is the hook. It sits after the WAF and before access: comparing
// two lists is cheaper than checking a password, and whoever is not
// getting in does not need to be shown the box.
type Door struct {
	opts Options

	mu       sync.Mutex
	compiled map[string]compiled // by domain
	recent   map[string][]Block  // by domain, newest last
}

type compiled struct {
	rules  *Rules
	filter *Filter
}

// Block is one refused request, for the panel: what it claimed to be, so
// a rule can be tuned by looking at what it does.
type Block struct {
	At      time.Time `json:"at"`
	IP      string    `json:"ip"`
	Reason  string    `json:"reason"`
	What    string    `json:"what"`
	Path    string    `json:"path"`
	Agent   string    `json:"agent,omitempty"`
	Country string    `json:"country,omitempty"`
	// Rule, Action and Report are a header rule's: its name, what it did
	// or would have done (deny, redirect), and whether it only reported.
	Rule   string `json:"rule,omitempty"`
	Action string `json:"action,omitempty"`
	Report bool   `json:"report,omitempty"`
}

// keep is how many refusals are kept per site.
const keep = 50

// New returns a door.
func New(opts Options) *Door {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Host == nil {
		opts.Host = edge.Host
	}
	return &Door{opts: opts, compiled: map[string]compiled{}, recent: map[string][]Block{}}
}

// filter is the compiled rules of a site. Rules that do not compile do
// not reach here (the manifest is refused), but if they did, the house's
// paths would still be cut and the rest would let everyone in, which is
// what this door being the softest one means.
func (d *Door) filter(s Site) *Filter { return d.compile(s.Domain, s.Rules) }

func (d *Door) compile(key string, rules *Rules) *Filter {
	d.mu.Lock()
	defer d.mu.Unlock()
	if c, ok := d.compiled[key]; ok && c.rules == rules {
		return c.filter
	}
	f, err := Compile(rules)
	if err != nil {
		f, _ = Compile(nil)
	}
	d.compiled[key] = compiled{rules: rules, filter: f}
	return f
}

// Wrap implements the hook.
func (d *Door) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var site Site
		var ok bool
		if d.opts.LookupRequest != nil {
			site, ok = d.opts.LookupRequest(r)
		} else {
			site, ok = d.opts.Lookup(d.opts.Host(r))
		}
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		if site.More != nil {
			// The service's rules first, on their own: whoever they turn
			// away is turned away whatever the site's say, and whoever
			// they let in still meets the site's below.
			f := d.compile(site.Domain+"#"+site.Service, site.More)
			if d.refused(w, r, site, f) {
				return
			}
		}
		if d.refused(w, r, site, d.filter(site)) {
			return
		}
		next.ServeHTTP(w, r)
	})
}

// refused judges a request under one level's filter and answers it when
// it does not pass.
func (d *Door) refused(w http.ResponseWriter, r *http.Request, site Site, f *Filter) bool {
	if v := f.DecidePath(r.URL.Path); !v.Pass {
		d.record(site.Domain, r, v, "")
		// HTML, not plain text: a URL called id_rsa with a text body
		// is saved as a file by some browsers, and whoever probed it
		// believes they took something.
		pages.Render(w, r, pages.ForSite("notfound", site.Title, site.Domain, site.Theme))
		return true
	}
	if !f.Active() {
		return d.headers(w, r, site, f)
	}
	var ip net.IP
	if d.opts.ClientIP != nil {
		ip = d.opts.ClientIP(r)
	}
	country := ""
	if d.opts.Country != nil {
		country = d.opts.Country(r, ip)
	}
	v := f.Decide(country, r.Header.Get("User-Agent"), d.opts.Now())
	if v.Pass {
		return d.headers(w, r, site, f)
	}
	d.record(site.Domain, r, v, country)
	n := pages.ForSite("refused-"+v.Reason, site.Title, site.Domain, site.Theme)
	switch {
	case f.message != "":
		n.Line = f.message
	case v.Reason == ByBot && f.window != nil:
		// The one rule a visitor is told: a crawler has no other
		// way of knowing that coming back later works, and that is
		// what the window is for.
		n.Line += " " + pages.RobotWindow(f.window.fromText, f.window.toText, f.window.loc.String())
	}
	pages.Render(w, r, n)
	return true
}

// headers runs the header rules after the lists: a request the lists
// turn away is not worth asking for a header, and the reason the panel
// shows is the more specific one.
func (d *Door) headers(w http.ResponseWriter, r *http.Request, site Site, f *Filter) bool {
	if !f.HeaderRules() {
		return false
	}
	for _, v := range f.DecideHeaders(r, d.opts.Host(r)) {
		if d.opts.Tally != nil {
			d.opts.Tally(site.Domain, v.Rule, v.Outcome)
		}
		if v.Outcome != HeaderFail {
			continue
		}
		country := ""
		if d.opts.Country != nil {
			var ip net.IP
			if d.opts.ClientIP != nil {
				ip = d.opts.ClientIP(r)
			}
			country = d.opts.Country(r, ip)
		}
		d.record(site.Domain, r, Verdict{Reason: ByHeader, What: v.What}, country, func(b *Block) {
			b.Rule, b.Action, b.Report = v.Rule, v.Act, v.Report
		})
		if v.Report {
			continue
		}
		// The answer depends on a header, so no cache on the way may
		// keep it for whoever comes next with the header right.
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Add("Vary", v.Vary)
		if v.Act == ActionRedirect {
			http.Redirect(w, r, v.To, http.StatusFound)
			return true
		}
		n := pages.ForSite("refused-"+ByHeader, site.Title, site.Domain, site.Theme)
		if f.message != "" {
			n.Line = f.message
		}
		pages.Render(w, r, n)
		return true
	}
	return false
}

func (d *Door) record(domain string, r *http.Request, v Verdict, country string, more ...func(*Block)) {
	b := Block{At: d.opts.Now().UTC(), Reason: v.Reason, What: v.What, Path: r.URL.Path, Agent: r.Header.Get("User-Agent"), Country: country}
	for _, m := range more {
		m(&b)
	}
	if d.opts.ClientIP != nil {
		if ip := d.opts.ClientIP(r); ip != nil {
			b.IP = ip.String()
		}
	}
	if b.IP == "" {
		b.IP, _, _ = net.SplitHostPort(r.RemoteAddr)
	}
	if len(b.Agent) > 300 {
		b.Agent = b.Agent[:300]
	}
	if len(b.Path) > 300 {
		b.Path = b.Path[:300]
	}
	key := domain
	if b.Report {
		// Kept apart: a rule in report mode notes tens of thousands of
		// requests an hour, and in one list they would push out every
		// refusal that really happened.
		key += reportKey
	}
	d.mu.Lock()
	list := append(d.recent[key], b)
	if len(list) > keep {
		list = append([]Block(nil), list[len(list)-keep:]...)
	}
	d.recent[key] = list
	d.mu.Unlock()
}

// reportKey is appended to a domain for its report-mode list; a space is
// in no domain.
const reportKey = " report"

// Recent is the last refusals for a domain, newest first: the last 50
// that happened and the last 50 a header rule in report mode would have
// made.
func (d *Door) Recent(domain string) []Block {
	d.mu.Lock()
	list := append(append([]Block(nil), d.recent[domain]...), d.recent[domain+reportKey]...)
	d.mu.Unlock()
	// Reversed first, so two refusals in the same instant stay newest
	// first too.
	for i, j := 0, len(list)-1; i < j; i, j = i+1, j-1 {
		list[i], list[j] = list[j], list[i]
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].At.After(list[j].At) })
	return list
}
