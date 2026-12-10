package waf

import (
	"net"
	"net/netip"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dcimorra/the-middleware/internal/events"
	"github.com/dcimorra/the-middleware/internal/fsx"
)

// The WAF learns. Its lists of exploits and scanner paths (fail2ban.go)
// are written in code, and scanners change fashion faster than releases:
// a new appliance's login page, a framework's debug route, a leaked
// backup's usual name. What they all do is ask for paths that are not
// there, many of them, until the address is banned for something the
// lists do know. So every address keeps a short memory of the paths it
// asked for and got a 404 (misses); when it is banned, those paths are
// held against it; and a path that addresses from LearnAfter different
// networks asked for before being banned becomes a scanner path of its
// own, counted like the written ones.
//
// The guards, because a learned path bans people:
//   - It counts only when the answer is an error, as a written scanner
//     path does: a site that serves the path never has its visitors
//     struck for it.
//   - A path any site answered with a success is never learned, and a
//     learned one that a site starts serving is forgotten at once.
//   - The paths every honest browser asks for and many sites miss
//     (favicon.ico, robots.txt, apple-touch-icon…) are never candidates.
//   - The networks must differ (a /24, a /48): one attacker with a block
//     of addresses cannot teach it alone.
//   - The operator sees every learned path and can forget it, which also
//     keeps it from being learned again.
//
// Bans alone feed it, never the rate limit's blocks: a flood from a
// browser left in a loop is not a scanner, and its 404s are a site's
// broken links.

// LearnAfter is how many networks must have asked for a path before
// being banned for it to be learned.
const LearnAfter = 3

const (
	// missesPerAddress are the distinct missing paths an address is
	// remembered for, the last ones.
	missesPerAddress = 16
	// maxMissers caps the addresses remembered at once: a flood of
	// addresses each asking one 404 must not grow this without end.
	maxMissers = 20000
	// candidateFor is how long a path that is not learned yet waits for
	// its next banned asker before it is forgotten; learnedFor how long a
	// learned path stays without anyone asking for it.
	candidateFor = 30 * 24 * time.Hour
	learnedFor   = 90 * 24 * time.Hour
	maxLearned   = 2000
)

// Learned is one path the WAF holds or is learning, for the panel.
type Learned struct {
	Path string `json:"path"`
	// Networks are how many different networks asked for it before
	// being banned; Learned is when they reached LearnAfter.
	Networks int       `json:"networks"`
	First    time.Time `json:"first"`
	Last     time.Time `json:"last"`
	Learned  time.Time `json:"learned,omitzero"`
	// Hits are the strikes it gave since it was learned.
	Hits int `json:"hits,omitempty"`
	// From is the node it was learned on, when another node of the
	// network learned it (share.go); empty is this one.
	From string `json:"from,omitempty"`
	// Nets are the networks, kept in the file and never shown: they are
	// addresses.
	Nets []string `json:"nets,omitempty"`
}

type learnFile struct {
	Paths []Learned `json:"paths"`
	// Ignored are paths the operator forgot: never learned again.
	Ignored []string `json:"ignored,omitempty"`
}

type missLog struct {
	mu    sync.Mutex
	at    time.Time
	paths []string
}

// learner is the WAF's memory of misses and paths.
type learner struct {
	misses sync.Map // ip → *missLog
	count  atomic.Int64

	mu      sync.RWMutex
	paths   map[string]*Learned
	ignored map[string]bool
	// served are candidate paths a site answered with a success, and
	// when: never learned while that is recent.
	served map[string]time.Time
	// mesh are the paths other nodes learned, by node (share.go).
	mesh  map[string]map[string]bool
	dirty bool
}

func (w *WAF) learnPath() string { return filepath.Join(w.opts.DataDir, "waf", "learned.json") }

func (w *WAF) loadLearned() {
	l := &w.learn
	l.mu.Lock()
	defer l.mu.Unlock()
	l.paths, l.ignored, l.served, l.mesh = map[string]*Learned{}, map[string]bool{}, map[string]time.Time{}, map[string]map[string]bool{}
	var f learnFile
	if err := fsx.ReadJSON(w.learnPath(), &f); err != nil {
		return
	}
	for i := range f.Paths {
		p := f.Paths[i]
		l.paths[p.Path] = &p
	}
	for _, p := range f.Ignored {
		l.ignored[p] = true
	}
}

// saveLearnedLocked writes the file; l.mu held.
func (w *WAF) saveLearnedLocked() {
	l := &w.learn
	f := learnFile{Paths: make([]Learned, 0, len(l.paths))}
	for _, p := range l.paths {
		f.Paths = append(f.Paths, *p)
	}
	sort.Slice(f.Paths, func(i, j int) bool { return f.Paths[i].Path < f.Paths[j].Path })
	for p := range l.ignored {
		f.Ignored = append(f.Ignored, p)
	}
	sort.Strings(f.Ignored)
	if err := fsx.WriteJSON(w.learnPath(), f, 0o644); err == nil {
		l.dirty = false
	}
}

// learnable is the form a path is learned in, or "" when it cannot be:
// lower case, no trailing slash, and none of what honest browsers ask
// every site for.
func learnable(p string) string {
	p = strings.ToLower(p)
	if len(p) > 1 {
		p = strings.TrimRight(p, "/")
	}
	if p == "" || p == "/" || len(p) > 160 || !strings.HasPrefix(p, "/") {
		return ""
	}
	for _, honest := range []string{
		"/favicon", "/apple-touch-icon", "/robots.txt", "/sitemap", "/ads.txt", "/app-ads.txt",
		"/humans.txt", "/security.txt", "/.well-known/", "/browserconfig.xml", "/manifest.json",
		"/site.webmanifest", "/manifest.webmanifest", "/sw.js", "/service-worker.js", "/assets/",
		"/api/", "/static/", "/_next/", "/feed", "/rss", "/atom",
	} {
		if strings.HasPrefix(p, honest) {
			return ""
		}
	}
	return p
}

// netOf is the network an address is counted under for learning.
func netOf(ip net.IP) string {
	a, ok := netip.AddrFromSlice(ip)
	if !ok {
		return ""
	}
	a = a.Unmap()
	bits := 48
	if a.Is4() {
		bits = 24
	}
	p, err := a.Prefix(bits)
	if err != nil {
		return ""
	}
	return p.String()
}

// missed remembers that ip asked for path and got a 404.
func (w *WAF) missed(ip net.IP, path string) {
	p := learnable(path)
	if p == "" || scannerOf(p) != "" {
		return
	}
	key := ip.String()
	v, ok := w.learn.misses.Load(key)
	if !ok {
		if w.learn.count.Load() >= maxMissers {
			return
		}
		var loaded bool
		v, loaded = w.learn.misses.LoadOrStore(key, &missLog{})
		if !loaded {
			w.learn.count.Add(1)
		}
	}
	m := v.(*missLog)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.at = w.now()
	for _, q := range m.paths {
		if q == p {
			return
		}
	}
	m.paths = append(m.paths, p)
	if len(m.paths) > missesPerAddress {
		m.paths = m.paths[len(m.paths)-missesPerAddress:]
	}
}

// answered notes that path got a success: a site serves it.
func (w *WAF) answered(path string) {
	p := learnable(path)
	if p == "" {
		return
	}
	l := &w.learn
	l.mu.RLock()
	lp, known := l.paths[p]
	l.mu.RUnlock()
	if !known {
		return
	}
	l.mu.Lock()
	l.served[p] = w.now()
	learned := !lp.Learned.IsZero()
	delete(l.paths, p)
	w.saveLearnedLocked()
	l.mu.Unlock()
	if learned {
		w.emit(events.Event{Type: "waf.unlearned", Actor: "waf", Message: "forgot " + p + ": a site answers it",
			Data: map[string]any{"path": p}})
	}
}

// banned holds an address's misses against it: called when fail2ban bans.
func (w *WAF) banned(ip net.IP) {
	w.mu.RLock()
	off := w.policy.Ban.Effective().NoLearn
	w.mu.RUnlock()
	v, ok := w.learn.misses.LoadAndDelete(ip.String())
	if !ok {
		return
	}
	w.learn.count.Add(-1)
	if off {
		return
	}
	m := v.(*missLog)
	m.mu.Lock()
	paths := append([]string(nil), m.paths...)
	m.mu.Unlock()
	network := netOf(ip)
	if network == "" || len(paths) == 0 {
		return
	}
	now := w.now()
	var learnedNow []string
	l := &w.learn
	l.mu.Lock()
	for _, p := range paths {
		if l.ignored[p] {
			continue
		}
		if at, ok := l.served[p]; ok && now.Sub(at) < candidateFor {
			continue
		}
		lp := l.paths[p]
		if lp == nil {
			if len(l.paths) >= maxLearned {
				continue
			}
			lp = &Learned{Path: p, First: now}
			l.paths[p] = lp
		}
		lp.Last = now
		have := false
		for _, n := range lp.Nets {
			if n == network {
				have = true
				break
			}
		}
		if !have {
			lp.Nets = append(lp.Nets, network)
			if len(lp.Nets) > 10 {
				lp.Nets = lp.Nets[len(lp.Nets)-10:]
			}
			lp.Networks++
		}
		if lp.Learned.IsZero() && lp.Networks >= LearnAfter {
			lp.Learned = now
			learnedNow = append(learnedNow, p)
		}
	}
	l.dirty = true
	if len(learnedNow) > 0 {
		w.saveLearnedLocked()
	}
	l.mu.Unlock()
	for _, p := range learnedNow {
		w.emit(events.Event{Type: "waf.learned", Actor: "waf", Level: "info",
			Message: "learned a scanner path: " + p + " (asked for by " + strconv.Itoa(LearnAfter) + " networks before they were banned)",
			Data:    map[string]any{"path": p}})
	}
}

// learnedOf is "learned <path>" when path is one this node or another of
// the network learned, or "".
func (w *WAF) learnedOf(path string) string {
	p := learnable(path)
	if p == "" {
		return ""
	}
	l := &w.learn
	l.mu.RLock()
	defer l.mu.RUnlock()
	if l.ignored[p] {
		return ""
	}
	if lp := l.paths[p]; lp != nil && !lp.Learned.IsZero() {
		return "learned " + p
	}
	if at, ok := l.served[p]; ok && w.now().Sub(at) < candidateFor {
		return ""
	}
	for _, paths := range l.mesh {
		if paths[p] {
			return "learned " + p
		}
	}
	return ""
}

// hitLearned counts a strike a learned path gave.
func (w *WAF) hitLearned(path string) {
	p := learnable(path)
	l := &w.learn
	l.mu.Lock()
	if lp := l.paths[p]; lp != nil {
		lp.Hits++
		lp.Last = w.now()
		l.dirty = true
	}
	l.mu.Unlock()
}

// LearnedPaths lists what the WAF learned and is learning, the learned
// first, then by how many networks asked; with the other nodes' learned
// paths it holds too.
func (w *WAF) LearnedPaths() []Learned {
	l := &w.learn
	l.mu.RLock()
	out := make([]Learned, 0, len(l.paths))
	for _, p := range l.paths {
		c := *p
		c.Nets = nil
		out = append(out, c)
	}
	for node, paths := range l.mesh {
		for p := range paths {
			if lp := l.paths[p]; (lp != nil && !lp.Learned.IsZero()) || l.ignored[p] {
				continue
			}
			out = append(out, Learned{Path: p, From: node, Networks: LearnAfter})
		}
	}
	l.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		li, lj := !out[i].Learned.IsZero() || out[i].From != "", !out[j].Learned.IsZero() || out[j].From != ""
		if li != lj {
			return li
		}
		if out[i].Networks != out[j].Networks {
			return out[i].Networks > out[j].Networks
		}
		return out[i].Path < out[j].Path
	})
	return out
}

// ownLearned are the paths this node learned itself, what it shares.
func (w *WAF) ownLearned() []string {
	l := &w.learn
	l.mu.RLock()
	defer l.mu.RUnlock()
	var out []string
	for p, lp := range l.paths {
		if !lp.Learned.IsZero() {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// ForgetLearned forgets a path, learned or not, and keeps it from being
// learned again on this node, from another node's lesson included.
func (w *WAF) ForgetLearned(path string) bool {
	p := learnable(path)
	if p == "" {
		return false
	}
	l := &w.learn
	l.mu.Lock()
	_, had := l.paths[p]
	for _, paths := range l.mesh {
		had = had || paths[p]
	}
	delete(l.paths, p)
	l.ignored[p] = true
	w.saveLearnedLocked()
	l.mu.Unlock()
	w.emit(events.Event{Type: "waf.unlearned", Actor: "operator", Message: "forgot " + p, Data: map[string]any{"path": p}})
	return had
}

// pruneLearned forgets misses whose window closed, candidates nobody
// asked for in a month and learned paths nobody asked for in three, and
// writes what changed.
func (w *WAF) pruneLearned() {
	w.mu.RLock()
	find := time.Duration(w.policy.Ban.Effective().FindMinutes) * time.Minute
	w.mu.RUnlock()
	now := w.now()
	w.learn.misses.Range(func(k, v any) bool {
		m := v.(*missLog)
		m.mu.Lock()
		old := now.Sub(m.at) > find
		m.mu.Unlock()
		if old {
			if _, ok := w.learn.misses.LoadAndDelete(k); ok {
				w.learn.count.Add(-1)
			}
		}
		return true
	})
	w.mu.Lock()
	for k, until := range w.spared {
		if until.Before(now) {
			delete(w.spared, k)
		}
	}
	w.mu.Unlock()
	l := &w.learn
	l.mu.Lock()
	defer l.mu.Unlock()
	for p, lp := range l.paths {
		ttl := candidateFor
		if !lp.Learned.IsZero() {
			ttl = learnedFor
		}
		if now.Sub(lp.Last) > ttl {
			delete(l.paths, p)
			l.dirty = true
		}
	}
	for p, at := range l.served {
		if now.Sub(at) > candidateFor {
			delete(l.served, p)
		}
	}
	if l.dirty {
		w.saveLearnedLocked()
	}
}
