package sites

import (
	"context"
	"errors"
	"testing"

	"github.com/dcimorra/the-middleware/internal/manifest"
)

// An imported copy's production is on another node: whatever is called
// the same here is not it, and promoting the copy over it, or copying it
// into the copy, would be working on a stranger.
func TestAnImportedCopyIsNeitherPromotedNorRefreshedHere(t *testing.T) {
	f := newFixture(t, false)
	if _, err := f.m.Create("shop.test", nil, "static"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.CreateStaging(context.Background(), "shop.test", "copy.shop.test"); err != nil {
		t.Fatal(err)
	}
	dir := f.m.Dir("copy.shop.test")
	mf, err := manifest.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	mf.Staging.Node = "other-node"
	if err := manifest.Save(dir, mf); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.PromoteStaging(context.Background(), "copy.shop.test"); !errors.Is(err, ErrImportedCopy) {
		t.Fatalf("promote: %v", err)
	}
	if _, err := f.m.RefreshStaging(context.Background(), "copy.shop.test"); !errors.Is(err, ErrImportedCopy) {
		t.Fatalf("refresh: %v", err)
	}
	st, _ := f.m.Staging("copy.shop.test")
	if st.Node != "other-node" || st.Of != "shop.test" {
		t.Errorf("staging state: %+v", st)
	}
}

func TestAProjectsImportedCopyIsAProjectThatKeepsItsBackups(t *testing.T) {
	prod := &manifest.Manifest{Version: manifest.Version,
		Workers: map[string]*manifest.Worker{"job": {Command: []string{"run"}}},
		Backups: map[string]*manifest.Backup{"db": {Engine: "command", Dump: []string{"dump"}, Restore: []string{"restore"}, Schedule: "@daily"}},
	}
	mf, notes, _, err := ImportManifest(prod, "crawler", "crawler-copy", "node-1")
	if err != nil {
		t.Fatal(err)
	}
	if mf.Staging == nil || mf.Staging.Of != "crawler" || mf.Staging.Node != "node-1" {
		t.Fatalf("mark: %+v", mf.Staging)
	}
	if b := mf.Backups["db"]; b == nil || !b.Disabled {
		t.Errorf("backup: %+v", b)
	}
	if prod.Backups["db"].Disabled {
		t.Error("making the copy's manifest changed production's")
	}
	if len(notes) == 0 {
		t.Error("the schedule turned off is not said")
	}
}
