package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dcimorra/the-middleware/internal/backups"
	"github.com/dcimorra/the-middleware/internal/bundle"
	"github.com/dcimorra/the-middleware/internal/manifest"
	"github.com/dcimorra/the-middleware/internal/tasks"
)

// An export downloaded from one node and uploaded in pieces to another
// becomes a test copy there: its folder, its backups' copies under the
// copy's name, its manifest made the copy's (a password, production's
// aliases gone, the backups kept but no longer scheduled or sent), and
// production on the first node untouched. Done through the API, the way
// the panel does it, because this is the path a whole site crosses.
func TestAnExportIsImportedOnAnotherNodeAsATestCopy(t *testing.T) {
	from := newFixture(t).withToken()
	to := newFixture(t).withToken()
	for _, f := range []*fixture{from, to} {
		f.srv.RegisterExports(backups.New(backups.Options{Root: f.root, Bus: f.bus}))
	}
	var installed []string
	to.srv.exports.install = func(_ context.Context, dir string) (string, error) {
		installed = append(installed, dir)
		return "installed", nil
	}

	prod := filepath.Join(from.root, "sites", "shop.test")
	os.MkdirAll(filepath.Join(prod, "public"), 0o755)
	os.WriteFile(filepath.Join(prod, "public", "index.html"), []byte("<h1>shop</h1>"), 0o644)
	os.WriteFile(filepath.Join(prod, ".env"), []byte("SECRET=1\n"), 0o600)
	// Dependencies a package manager gives back stay behind; a lockfile
	// is what says they are.
	os.WriteFile(filepath.Join(prod, "package.json"), []byte(`{"dependencies":{"left-pad":"1"}}`), 0o644)
	os.WriteFile(filepath.Join(prod, "package-lock.json"), []byte(`{}`), 0o644)
	os.MkdirAll(filepath.Join(prod, "node_modules", "left-pad"), 0o755)
	os.WriteFile(filepath.Join(prod, "node_modules", "left-pad", "index.js"), []byte("x"), 0o644)
	keep := 3
	mf := &manifest.Manifest{
		Version: manifest.Version, Static: &manifest.Static{Root: "public"},
		Aliases: []string{"www.shop.test"},
		Backups: map[string]*manifest.Backup{"db": {Engine: "sqlite", File: "data.db", Schedule: "0 3 * * *", Storage: "box", KeepLocal: &keep}},
	}
	if err := manifest.Save(prod, mf); err != nil {
		t.Fatal(err)
	}
	copies := filepath.Join(from.root, "data", "backups", "shop.test", "db")
	os.MkdirAll(copies, 0o700)
	os.WriteFile(filepath.Join(copies, "20261201-030000-scheduled.sql.gz"), []byte("dump"), 0o600)
	if err := tasks.Save(from.root, "nightly", &tasks.Task{Version: 2, Schedule: "0 3 * * *", Site: "shop.test", Command: []string{"./send-newsletter"}}); err != nil {
		t.Fatal(err)
	}
	// A task of that name is already on the importing node: the copy's
	// gets another.
	if err := tasks.Save(to.root, "nightly", &tasks.Task{Version: 2, Schedule: "0 4 * * *", Command: []string{"true"}}); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(prod, manifest.FileName))

	export := download(t, from, "/api/v1/sites/shop.test/export")
	if len(export) == 0 {
		t.Fatal("empty export")
	}

	res, created := to.call("POST", "/api/v1/imports", map[string]any{"size": len(export)})
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %v", res.StatusCode, created)
	}
	id := created["id"].(string)
	half := len(export) / 2
	for _, piece := range []struct{ off, end int }{{0, half}, {half, len(export)}} {
		res, body := to.call("PUT", fmt.Sprintf("/api/v1/imports/%s?offset=%d", id, piece.off), export[piece.off:piece.end], "Content-Type: application/octet-stream")
		if res.StatusCode != 200 {
			t.Fatalf("piece at %d: %d %v", piece.off, res.StatusCode, body)
		}
	}
	// A piece sent again after it arrived is refused, saying where to go on.
	if res, _ := to.call("PUT", fmt.Sprintf("/api/v1/imports/%s?offset=0", id), export[:10], "Content-Type: application/octet-stream"); res.StatusCode != http.StatusConflict {
		t.Fatalf("a repeated piece: %d", res.StatusCode)
	}

	res, seen := to.call("POST", "/api/v1/imports/"+id+"/inspect", nil)
	if res.StatusCode != 200 || seen["name"] != "test.shop.test" {
		t.Fatalf("inspect: %d %v", res.StatusCode, seen)
	}
	if res, _ := to.call("POST", "/api/v1/imports/"+id+"/start", map[string]any{"name": "shop.test"}); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("a copy under production's own name: %d", res.StatusCode)
	}
	if res, body := to.call("POST", "/api/v1/imports/"+id+"/start", map[string]any{"name": "copy.shop.test", "publish": false}); res.StatusCode != 200 {
		t.Fatalf("start: %d %v", res.StatusCode, body)
	}
	var job map[string]any
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		_, job = to.call("GET", "/api/v1/imports/"+id, nil)
		if job["done"] == true {
			break
		}
	}
	if job["done"] != true || job["error"] != nil {
		t.Fatalf("import: %v", job)
	}
	if job["password"] == nil || job["password"] == "" {
		t.Error("production had no password and the copy was not given one")
	}

	copyDir := filepath.Join(to.root, "sites", "copy.shop.test")
	for _, f := range []string{"public/index.html", ".env", "package-lock.json"} {
		if _, err := os.Stat(filepath.Join(copyDir, f)); err != nil {
			t.Errorf("%s did not come: %v", f, err)
		}
	}
	if _, err := os.Stat(filepath.Join(copyDir, "node_modules", "left-pad", "index.js")); err == nil {
		t.Error("production's node_modules travelled: it is installed again for the machine it lands on")
	}
	if len(installed) != 1 || filepath.Base(installed[0]) != "copy.shop.test" {
		t.Errorf("the dependencies were installed in %v, want the copy's folder before it was put in place", installed)
	}
	got, err := manifest.Load(copyDir)
	if err != nil {
		t.Fatal(err)
	}
	if got.Staging == nil || got.Staging.Of != "shop.test" || !got.Staging.Imported() {
		t.Errorf("the copy is not marked as production's imported copy: %+v", got.Staging)
	}
	if len(got.Aliases) != 0 || got.Access == nil || got.Access.Password == "" {
		t.Errorf("the copy answers production's names or has no password: %+v %+v", got.Aliases, got.Access)
	}
	b := got.Backups["db"]
	if b == nil || !b.Disabled || b.Storage != "" || b.KeepLocal != nil || b.Engine != "sqlite" {
		t.Errorf("the backup on the copy: %+v", b)
	}
	if _, err := os.Stat(filepath.Join(to.root, "data", "backups", "copy.shop.test", "db", "20261201-030000-scheduled.sql.gz")); err != nil {
		t.Errorf("production's copy of its database did not come under the copy's name: %v", err)
	}
	if own, err := tasks.Load(to.root, "nightly"); err != nil || own.Site != "" {
		t.Errorf("the importing node's own task was touched: %+v %v", own, err)
	}
	if task, err := tasks.Load(to.root, "nightly-copy-shop-test"); err != nil || task.Site != "copy.shop.test" || !task.Disabled {
		t.Errorf("production's task on the copy: %+v %v (it must run in the copy's folder, and be off so it does not run twice)", task, err)
	}
	if task, _ := tasks.Load(from.root, "nightly"); task == nil || task.Disabled {
		t.Error("exporting turned production's task off")
	}
	if _, err := os.Stat(filepath.Join(to.root, "data", "imports", id)); err == nil {
		t.Error("the export was kept once imported")
	}
	if after, _ := os.ReadFile(filepath.Join(prod, manifest.FileName)); !bytes.Equal(before, after) {
		t.Error("exporting changed production's manifest")
	}
	if _, err := os.Stat(filepath.Join(copies, "20261201-030000-scheduled.sql.gz")); err != nil {
		t.Error("exporting took production's copy away")
	}

	// The same export again, under a name that is now taken: refused.
	res, again := to.call("POST", "/api/v1/imports", map[string]any{})
	id2 := again["id"].(string)
	to.call("PUT", "/api/v1/imports/"+id2+"?offset=0", export, "Content-Type: application/octet-stream")
	if res, _ = to.call("POST", "/api/v1/imports/"+id2+"/start", map[string]any{"name": "copy.shop.test"}); res.StatusCode != http.StatusConflict {
		t.Fatalf("an import over a site: %d", res.StatusCode)
	}
}

func TestOnlyAnExportIsImported(t *testing.T) {
	f := newFixture(t).withToken()
	f.srv.RegisterExports(nil)
	_, created := f.call("POST", "/api/v1/imports", map[string]any{})
	id := created["id"].(string)
	f.call("PUT", "/api/v1/imports/"+id+"?offset=0", "not a tar.gz", "Content-Type: application/octet-stream")
	res, body := f.call("POST", "/api/v1/imports/"+id+"/inspect", nil)
	if res.StatusCode != http.StatusBadRequest || !strings.Contains(text(body), "not a site's export") {
		t.Fatalf("inspect of something else: %d %v", res.StatusCode, body)
	}
	if res, _ := f.call("POST", "/api/v1/imports/"+id+"/start", map[string]any{"name": "x.test"}); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("start of something else: %d", res.StatusCode)
	}
	if res, _ := f.call("DELETE", "/api/v1/imports/"+id, nil); res.StatusCode != 200 {
		t.Fatalf("delete: %d", res.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(f.root, "data", "imports", id)); err == nil {
		t.Error("a deleted import kept its file")
	}
}

func download(t *testing.T, f *fixture, path string) []byte {
	t.Helper()
	req, _ := http.NewRequest("GET", f.http.URL+path, nil)
	req.Header.Set("Authorization", "Bearer "+f.token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 {
		var e map[string]any
		_ = json.Unmarshal(data, &e)
		t.Fatalf("GET %s: %d %v", path, res.StatusCode, e)
	}
	return data
}

// The panel on a phone: the export is packed on the node first, then
// downloaded with a link that needs no session, which the phone's own
// browser opens. A wrong token opens nothing.
func TestAPreparedExportIsDownloadedWithItsLinkAlone(t *testing.T) {
	f := newFixture(t).withToken()
	f.srv.RegisterExports(nil)
	dir := filepath.Join(f.root, "sites", "shop.test", "public")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "index.html"), []byte("<h1>shop</h1>"), 0o644)
	manifest.Save(filepath.Dir(dir), &manifest.Manifest{Version: manifest.Version, Static: &manifest.Static{Root: "public"}})

	if res, out := f.call("POST", "/api/v1/sites/shop.test/export/prepare", nil); res.StatusCode != 200 {
		t.Fatalf("prepare: %d %v", res.StatusCode, out)
	}
	var job map[string]any
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		_, job = f.call("GET", "/api/v1/sites/shop.test/export/prepare", nil)
		if job["done"] == true {
			break
		}
	}
	path, _ := job["path"].(string)
	if job["done"] != true || job["error"] != nil || !strings.Contains(path, "token=") {
		t.Fatalf("prepared: %v", job)
	}
	get := func(p string) (*http.Response, []byte) {
		res, err := http.Get(f.http.URL + "/api/v1" + p) // no session, no token header
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return res, body
	}
	res, body := get(path)
	if res.StatusCode != 200 || !strings.Contains(res.Header.Get("Content-Disposition"), "shop.test-") {
		t.Fatalf("download: %d %s", res.StatusCode, res.Header.Get("Content-Disposition"))
	}
	tmp := filepath.Join(t.TempDir(), "e.tar.gz")
	os.WriteFile(tmp, body, 0o600)
	if h, err := bundle.ReadHeader(tmp); err != nil || h.Domain != "shop.test" {
		t.Fatalf("what was downloaded is not the export: %+v %v", h, err)
	}
	bad := path[:strings.Index(path, "token=")+6] + strings.Repeat("0", 48)
	if res, _ := get(bad); res.StatusCode != http.StatusNotFound {
		t.Fatalf("a wrong token: %d", res.StatusCode)
	}
	if res, _ := get(strings.Split(path, "?")[0]); res.StatusCode != http.StatusNotFound {
		t.Fatalf("no token: %d", res.StatusCode)
	}
}
