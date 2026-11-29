package main

import (
	"strings"
	"testing"
	"time"

	"github.com/dcimorra/the-middleware/internal/engine"
	"github.com/dcimorra/the-middleware/internal/manifest"
	"github.com/dcimorra/the-middleware/internal/status"
)

// A site the operator stopped is maintenance; one the guard stopped is an
// outage every visitor sees, and counted as one.
func TestASiteTheHouseStoppedIsDownNotMaintenance(t *testing.T) {
	byHand := engine.Snapshot{Domain: "a.example", Mode: manifest.ModeDisabled, Manifest: &manifest.Manifest{Disabled: true}}
	if s, _ := siteStatus(byHand); s != status.Maintenance {
		t.Fatalf("stopped by the operator: %q", s)
	}
	byGuard := byHand
	byGuard.Manifest = &manifest.Manifest{Disabled: true, StoppedBy: &manifest.StoppedBy{By: "guard", At: time.Now(), Rule: "miner", Reason: "a process with a crypto-miner signature"}}
	s, reason := siteStatus(byGuard)
	if s != status.Down || !strings.Contains(reason, "guard") || !strings.Contains(reason, "miner") {
		t.Fatalf("stopped by the guard: %q %q", s, reason)
	}
}
