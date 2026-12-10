package main

import (
	"context"
	"time"

	"github.com/dcimorra/the-middleware/internal/events"
	"github.com/dcimorra/the-middleware/internal/waf"
)

// shareEvery is how often this node asks the others of its network for
// their bans and lessons (waf/share.go). A scanner sweeping a range meets
// the next node within minutes; more often is traffic for nothing.
const shareEvery = 2 * time.Minute

// shareBans asks every other node of the network for what its WAF
// learned, every shareEvery until ctx ends, and holds it here. A node
// that does not answer (down, or a release before this) keeps what it
// gave last until each ban's own time runs out.
func shareBans(ctx context.Context, w *waf.WAF, bus *events.Bus) {
	t := time.NewTicker(shareEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if theMesh == nil || !theMesh.InNetwork() {
			w.KeepNodes(nil)
			continue
		}
		members := theMesh.Members()
		names := make([]string, 0, len(members))
		for _, m := range members {
			names = append(names, m.Name)
			var s waf.Shared
			c, cancel := context.WithTimeout(ctx, 20*time.Second)
			err := theMesh.Call(c, m, "GET", "/waf/shared", nil, &s)
			cancel()
			if err != nil {
				continue
			}
			if blocked, lifted := w.TakeShared(m.Name, s); blocked+lifted > 0 && bus != nil {
				bus.Emit(events.Event{Type: "waf.shared", Actor: "waf", Message: "took the bans of node " + m.Name,
					Data: map[string]any{"node": m.Name, "blocked": blocked, "lifted": lifted}})
			}
		}
		w.KeepNodes(names)
	}
}
