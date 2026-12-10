package waf

import (
	"net"
	"net/netip"
	"sort"
	"strings"
	"time"
)

// What one node of the network learns, every node knows. A scanner sweeps
// address ranges, not one machine: the address one node bans for asking
// for /.env is at the next node's door a minute later, and it used to be
// let in there to earn its five strikes again. Each node now asks the
// others, every couple of minutes over the mesh, for the bans its own
// fail2ban made and the paths it learned, and holds them too: a ban until
// the time the banning node set, in the kernel like its own; a path as
// one it learned.
//
// Only a node's own bans go round (By "fail2ban"): one taken from another
// node is never passed on, so a ban cannot echo round the network and
// outlive its lifting. A ban the banning node lifts (its operator let the
// address in, or it is on that node's allow list now) is lifted here at
// the next exchange. This node's own exemptions still win: its allow
// list, its private ranges and the address its operator signed in from
// are never blocked because another node said so. The rate limit's
// blocks stay home: a flood is about one node's sites.

// SharedBan is one ban a node offers the others.
type SharedBan struct {
	IP     string    `json:"ip"`
	Until  time.Time `json:"until"`
	Reason string    `json:"reason,omitempty"`
}

// Shared is what a node offers the network.
type Shared struct {
	Bans    []SharedBan `json:"bans"`
	Learned []string    `json:"learned"`
}

// maxShared bounds what one node takes from another in one exchange.
const maxShared = 5000

// Shared is what this node offers the others: nothing when sharing is off.
func (w *WAF) Shared() Shared {
	out := Shared{Bans: []SharedBan{}, Learned: []string{}}
	w.mu.RLock()
	off := w.policy.Ban.Effective().NoShare
	now := w.now()
	if !off {
		for _, e := range w.blocked {
			if e.By == "fail2ban" && e.Until.After(now) {
				out.Bans = append(out.Bans, SharedBan{IP: e.IP, Until: e.Until, Reason: e.Reason})
			}
		}
	}
	w.mu.RUnlock()
	if off {
		return out
	}
	sort.Slice(out.Bans, func(i, j int) bool { return out.Bans[i].IP < out.Bans[j].IP })
	if len(out.Bans) > maxShared {
		out.Bans = out.Bans[:maxShared]
	}
	if l := w.ownLearned(); l != nil {
		out.Learned = l
	}
	return out
}

// TakeShared holds what node offered: its bans, blocked here until the
// time it set, and its learned paths. A ban this node took from node
// earlier that node no longer offers is lifted. It returns how many were
// blocked and lifted.
func (w *WAF) TakeShared(node string, s Shared) (blocked, lifted int) {
	by := "node:" + node
	w.mu.RLock()
	off := w.policy.Ban.Effective().NoShare
	w.mu.RUnlock()
	if off {
		w.KeepNodes(nil)
		return 0, 0
	}
	paths := map[string]bool{}
	for _, p := range s.Learned {
		if q := learnable(p); q != "" && len(paths) < maxLearned {
			paths[q] = true
		}
	}
	w.learn.mu.Lock()
	if w.learn.mesh == nil {
		w.learn.mesh = map[string]map[string]bool{}
	}
	w.learn.mesh[node] = paths
	w.learn.mu.Unlock()

	now := w.now()
	offered := map[string]bool{}
	for i, b := range s.Bans {
		if i >= maxShared {
			break
		}
		a, err := netip.ParseAddr(strings.TrimSpace(b.IP))
		if err != nil {
			continue
		}
		a = a.Unmap()
		ip := net.IP(a.AsSlice())
		key := ip.String()
		offered[key] = true
		if !b.Until.After(now) || w.exempt(ip) {
			continue
		}
		w.mu.RLock()
		spared := w.spared[key].After(now)
		w.mu.RUnlock()
		if spared {
			continue
		}
		w.mu.RLock()
		e := w.blocked[key]
		longer := e != nil && !e.Until.Before(b.Until)
		w.mu.RUnlock()
		if longer {
			continue
		}
		reason := strings.TrimPrefix(b.Reason, "banned: ")
		if len(reason) > 200 {
			reason = reason[:200] + "…"
		}
		if w.block(ip, b.Until.Sub(now), "banned on node "+node+": "+reason, by, false) == nil {
			blocked++
		}
	}
	w.mu.RLock()
	var gone []string
	for k, e := range w.blocked {
		if e.By == by && e.Until.After(now) && !offered[k] {
			gone = append(gone, k)
		}
	}
	w.mu.RUnlock()
	for _, k := range gone {
		if ip := net.ParseIP(k); ip != nil && w.unblock(ip, by, "lifted on node "+node) == nil {
			lifted++
		}
	}
	return blocked, lifted
}

// KeepNodes forgets the lessons of nodes that are no longer in the
// network: names are the members now.
func (w *WAF) KeepNodes(names []string) {
	keep := map[string]bool{}
	for _, n := range names {
		keep[n] = true
	}
	w.learn.mu.Lock()
	for n := range w.learn.mesh {
		if !keep[n] {
			delete(w.learn.mesh, n)
		}
	}
	w.learn.mu.Unlock()
}
