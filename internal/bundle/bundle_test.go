package bundle

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dcimorra/the-middleware/internal/backups"
	"github.com/dcimorra/the-middleware/internal/manifest"
)

// fakeKeeper has one backup with a copy here and one only on its
// destination.
type fakeKeeper struct{ fetched []string }

func (k *fakeKeeper) List(string) ([]backups.Status, error) {
	at := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	return []backups.Status{{Name: "db", Config: &manifest.Backup{Engine: "postgres", Storage: "box"}, Copies: []backups.Copy{
		{ID: "20261202-030000-scheduled.sql.gz", At: at.AddDate(0, 0, 1), Bytes: 5, Remote: true},
		{ID: "20261201-030000-scheduled.sql.gz", At: at, Bytes: 4, Local: true, Remote: true},
	}}}, nil
}

func (k *fakeKeeper) FetchTo(_ context.Context, _, name, id, dest string) error {
	k.fetched = append(k.fetched, name+"/"+id)
	return os.WriteFile(dest, []byte("remote"), 0o600)
}

// A copy kept only on the storage box travels with the export: with
// keep_local 0 it is the only copy there is, and an export without it
// would arrive with nothing to restore.
func TestAnExportCarriesTheCopiesOnlyOnTheDestination(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "sites", "shop.test")
	os.MkdirAll(filepath.Join(dir, "public"), 0o755)
	if err := manifest.Save(dir, &manifest.Manifest{Version: manifest.Version, Static: &manifest.Static{Root: "public"}}); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(root, "data", "backups", "shop.test", "db")
	os.MkdirAll(local, 0o700)
	os.WriteFile(filepath.Join(local, "20261201-030000-scheduled.sql.gz"), []byte("here"), 0o600)
	os.WriteFile(filepath.Join(local, "20261203-030000-manual.sql.gz.part"), []byte("half"), 0o600)
	k := &fakeKeeper{}
	scratch := filepath.Join(root, "scratch")
	var buf bytes.Buffer
	h, _, err := Write(context.Background(), &buf, Source{Root: root, Domain: "shop.test", Node: "n1", Keeper: k, Scratch: scratch})
	if err != nil {
		t.Fatal(err)
	}
	if len(h.Backups) != 1 || h.Backups[0].Copies != 2 || h.Backups[0].Engine != "postgres" {
		t.Errorf("header backups: %+v", h.Backups)
	}
	if len(k.fetched) != 1 || k.fetched[0] != "db/20261202-030000-scheduled.sql.gz" {
		t.Errorf("fetched %v, want only the copy that is not here", k.fetched)
	}
	if ents, _ := os.ReadDir(scratch); len(ents) != 0 {
		t.Errorf("fetched copies left behind: %v", ents)
	}
	path := filepath.Join(root, "export.tar.gz")
	os.WriteFile(path, buf.Bytes(), 0o600)
	u, err := Unpack(context.Background(), path, filepath.Join(root, "unpacked"))
	if err != nil {
		t.Fatal(err)
	}
	if u.Header.Domain != "shop.test" || u.Header.Node != "n1" {
		t.Errorf("header: %+v", u.Header)
	}
	for id, want := range map[string]string{"20261201-030000-scheduled.sql.gz": "here", "20261202-030000-scheduled.sql.gz": "remote"} {
		got, err := os.ReadFile(filepath.Join(u.Backups(), "db", id))
		if err != nil || string(got) != want {
			t.Errorf("%s: %q %v", id, got, err)
		}
	}
	if _, err := os.Stat(filepath.Join(u.Backups(), "db", "20261203-030000-manual.sql.gz.part")); err == nil {
		t.Error("a copy still being written travelled")
	}
}

func TestANewerFormatIsRefused(t *testing.T) {
	if err := (Header{Format: Format + 1, Domain: "a.test", Manifest: []byte(`{"version":2}`)}).check(); err == nil {
		t.Fatal("a newer export was read")
	}
}
