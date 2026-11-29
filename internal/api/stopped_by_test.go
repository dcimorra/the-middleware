package api

import (
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/dcimorra/the-middleware/internal/manifest"
)

// The dashboard's list of sites in trouble holds a site the guard
// stopped; one the operator stopped is only counted as stopped.
func TestTheDashboardListsASiteTheGuardStopped(t *testing.T) {
	f := newFixture(t).withToken()
	f.makeSite("guarded.example")
	f.makeSite("paused.example")
	for domain, by := range map[string]*manifest.StoppedBy{
		"guarded.example": {By: "guard", At: time.Now(), Rule: "miner"},
		"paused.example":  nil,
	} {
		dir := filepath.Join(f.root, "sites", domain)
		m, err := manifest.Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		m.Disabled, m.StoppedBy = true, by
		if err := manifest.Save(dir, m); err != nil {
			t.Fatal(err)
		}
	}
	// Asked of the handler: the route is registered with the mesh.
	out, err := f.srv.nodeSummary(httptest.NewRecorder(), httptest.NewRequest("GET", "/api/v1/node/summary", nil))
	if err != nil {
		t.Fatal(err)
	}
	c, _ := out.(map[string]any)["sites"].(SiteCount)
	if len(c.Trouble) != 1 || c.Trouble[0].Domain != "guarded.example" || c.Trouble[0].Why != "stopped_by_guard" || c.Stopped != 1 {
		t.Fatalf("sites: %+v", c)
	}
}
