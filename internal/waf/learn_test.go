package waf

import (
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// banAfter has remote ask for paths (a 404 each), then for what the
// written lists know until it is banned.
func banAfter(t *testing.T, w *WAF, h http.Handler, remote string, paths ...string) {
	t.Helper()
	for _, p := range paths {
		at(h, p, remote, nil)
	}
	for _, p := range []string{"/.env", "/wp-login.php", "/phpmyadmin/", "/.git/config", "/admin.php"} {
		at(h, p, remote, nil)
	}
	ip, _, _ := net.SplitHostPort(remote)
	if !w.IsBlocked(net.ParseIP(ip)) {
		t.Fatalf("%s was not banned", remote)
	}
}

func learned(w *WAF, path string) bool {
	for _, l := range w.LearnedPaths() {
		if l.Path == path && !l.Learned.IsZero() {
			return true
		}
	}
	return false
}

// A path that no written list knows, asked for by scanners from three
// networks before each was banned, becomes a scanner path: the next
// address that asks for it and misses is struck for it.
func TestTheWAFLearnsAScannerPathFromTheBanned(t *testing.T) {
	dir := t.TempDir()
	w, _, _ := newTestWAF(t, dir, nil)
	h := w.Wrap(notFound())
	const fresh = "/hidden-appliance/portal"
	banAfter(t, w, h, "198.51.100.1:1", fresh, "/favicon.ico")
	// The same network again is the same teacher.
	banAfter(t, w, h, "198.51.100.2:1", fresh)
	banAfter(t, w, h, "203.0.113.1:1", fresh)
	if learned(w, fresh) {
		t.Fatal("learned from two networks")
	}
	banAfter(t, w, h, "192.0.2.1:1", fresh)
	if !learned(w, fresh) {
		t.Fatalf("not learned after three networks: %+v", w.LearnedPaths())
	}
	for _, l := range w.LearnedPaths() {
		if l.Path == "/favicon.ico" {
			t.Fatal("favicon.ico, which every browser asks for, became a candidate")
		}
		if len(l.Nets) != 0 {
			t.Fatal("the networks, which are addresses, are shown")
		}
	}
	at(h, fresh+"/", "100.24.0.9:1", nil)
	if ws := w.Watched(); len(ws) != 1 || ws[0].IP != "100.24.0.9" || !strings.Contains(ws[0].Offenses[0].Reason, "learned "+fresh) {
		t.Fatalf("the learned path did not strike: %+v", ws)
	}
	// What was learned outlives a restart.
	w2, _, _ := newTestWAF(t, dir, nil)
	if !learned(w2, fresh) {
		t.Fatal("forgotten on restart")
	}
}

// A site that serves the path is never the reason its visitors are
// struck: a learned path a site answers is forgotten, and one a site
// served is not learned.
func TestALearnedPathASiteServesIsForgotten(t *testing.T) {
	w, _, _ := newTestWAF(t, t.TempDir(), nil)
	h := w.Wrap(notFound())
	const p = "/members/area"
	for i, remote := range []string{"198.51.100.1:1", "203.0.113.1:1", "192.0.2.1:1"} {
		banAfter(t, w, h, remote, p)
		_ = i
	}
	if !learned(w, p) {
		t.Fatal("not learned")
	}
	serves := w.Wrap(okHandler())
	at(serves, p, "100.24.0.5:1", nil)
	if learned(w, p) {
		t.Fatal("still learned after a site answered it")
	}
	at(h, p, "100.24.0.6:1", nil)
	if len(w.Watched()) != 0 {
		t.Fatalf("struck for a path a site serves: %+v", w.Watched())
	}
	// And it is not learned again while that answer is recent.
	for _, remote := range []string{"198.18.0.1:1", "198.19.0.1:1", "100.25.0.1:1"} {
		banAfter(t, w, h, remote, p)
	}
	if learned(w, p) {
		t.Fatal("learned again a path a site served")
	}
}

// The operator forgets a path, and it stays forgotten.
func TestAForgottenPathIsNotLearnedAgain(t *testing.T) {
	w, _, _ := newTestWAF(t, t.TempDir(), nil)
	h := w.Wrap(notFound())
	const p = "/setup/wizard"
	for _, remote := range []string{"198.51.100.1:1", "203.0.113.1:1", "192.0.2.1:1"} {
		banAfter(t, w, h, remote, p)
	}
	if !w.ForgetLearned(p) || learned(w, p) {
		t.Fatal("not forgotten")
	}
	for _, remote := range []string{"198.18.0.1:1", "198.19.0.1:1", "100.25.0.1:1"} {
		banAfter(t, w, h, remote, p)
	}
	if learned(w, p) {
		t.Fatal("learned again after the operator forgot it")
	}
	if at(h, p, "100.26.0.1:1", nil); len(w.Watched()) != 0 {
		t.Fatalf("a forgotten path struck: %+v", w.Watched())
	}
}

// With learning off nothing new is learned.
func TestLearningCanBeTurnedOff(t *testing.T) {
	w, _, _ := newTestWAF(t, t.TempDir(), nil)
	pol := w.Policy()
	pol.Ban = &BanPolicy{NoLearn: true}
	if err := w.SetPolicy(pol); err != nil {
		t.Fatal(err)
	}
	h := w.Wrap(notFound())
	for _, remote := range []string{"198.51.100.1:1", "203.0.113.1:1", "192.0.2.1:1"} {
		banAfter(t, w, h, remote, "/x/y")
	}
	if len(w.LearnedPaths()) != 0 {
		t.Fatalf("%+v", w.LearnedPaths())
	}
}

// What one node bans and learns, the others hold: until the time it set,
// lifted when it lifts it, never passed on, and never over this node's
// own exemptions or the operator's decision.
func TestBansAndLessonsGoRoundTheNetworkOnce(t *testing.T) {
	a, _, _ := newTestWAF(t, t.TempDir(), nil)
	b, _, _ := newTestWAF(t, t.TempDir(), nil)
	var kernel []string
	b.OnBlock = func(ip net.IP, d time.Duration) { kernel = append(kernel, ip.String()) }
	ha := a.Wrap(notFound())
	for _, remote := range []string{"198.51.100.1:1", "203.0.113.1:1", "192.0.2.1:1"} {
		banAfter(t, a, ha, remote, "/new/scanner/path")
	}
	// The operator's own block on a, and a's rate limit's, stay home.
	_ = a.Block(net.ParseIP("198.51.100.200"), time.Hour, "by hand")
	pol := b.Policy()
	pol.Allow = []string{"203.0.113.0/24 # office"}
	if err := b.SetPolicy(pol); err != nil {
		t.Fatal(err)
	}

	got, _ := b.TakeShared("alpha", a.Shared())
	if got != 2 || !b.IsBlocked(net.ParseIP("198.51.100.1")) || !b.IsBlocked(net.ParseIP("192.0.2.1")) {
		t.Fatalf("took %d: %+v", got, b.Blocked())
	}
	if b.IsBlocked(net.ParseIP("203.0.113.1")) {
		t.Fatal("blocked an address on this node's allow list because another node said so")
	}
	if b.IsBlocked(net.ParseIP("198.51.100.200")) {
		t.Fatal("took the operator's own block of another node")
	}
	if len(kernel) != 2 {
		t.Fatalf("not in the kernel: %v", kernel)
	}
	for _, e := range b.Blocked() {
		if e.IP == "198.51.100.1" {
			var orig Entry
			for _, x := range a.Blocked() {
				if x.IP == e.IP {
					orig = x
				}
			}
			if e.By != "node:alpha" || !e.Until.Equal(orig.Until) || !strings.Contains(e.Reason, "banned on node alpha") {
				t.Fatalf("%+v vs %+v", e, orig)
			}
		}
	}
	if len(b.Shared().Bans) != 0 {
		t.Fatalf("passed on another node's bans: %+v", b.Shared().Bans)
	}
	// The lesson: b strikes for the path a learned.
	at(b.Wrap(notFound()), "/new/scanner/path", "100.24.0.9:1", nil)
	if ws := b.Watched(); len(ws) != 1 {
		t.Fatalf("a's lesson did not strike on b: %+v", ws)
	}
	// a lifts one: b lifts it at the next exchange.
	_ = a.Unblock(net.ParseIP("198.51.100.1"))
	if _, lifted := b.TakeShared("alpha", a.Shared()); lifted != 1 || b.IsBlocked(net.ParseIP("198.51.100.1")) {
		t.Fatalf("lifted %d", lifted)
	}
	// b's operator lets one in: it is not taken back at the next exchange.
	_ = b.Unblock(net.ParseIP("192.0.2.1"))
	if b.TakeShared("alpha", a.Shared()); b.IsBlocked(net.ParseIP("192.0.2.1")) {
		t.Fatal("the operator's unblock was undone by another node's ban")
	}
	// A node that left the network takes its lessons with it.
	b.KeepNodes(nil)
	at(b.Wrap(notFound()), "/new/scanner/path", "100.24.0.10:1", nil)
	for _, ws := range b.Watched() {
		if ws.IP == "100.24.0.10" {
			t.Fatal("struck for the lesson of a node that left")
		}
	}
	// Sharing off: nothing offered.
	pol = a.Policy()
	pol.Ban = &BanPolicy{NoShare: true}
	_ = a.SetPolicy(pol)
	if s := a.Shared(); len(s.Bans)+len(s.Learned) != 0 {
		t.Fatalf("offered with sharing off: %+v", s)
	}
}
