package api

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dcimorra/the-middleware/internal/manifest"
)

// «Copy to another node»: the site's node streams its export over the
// mesh and the other one imports it, without the browser in between.
func TestAnExportIsSentToAnotherNodeAndImportedThere(t *testing.T) {
	port := meshPort(t)
	a, _ := nodeFixture(t, "alpha", port)
	b, bm := nodeFixture(t, "beta", port)
	a.srv.RegisterExports(nil)
	b.srv.RegisterExports(nil)
	_, inv := a.call("POST", "/api/v1/nodes/invite", map[string]string{"endpoint": "198.51.100.1:51821"})
	if res, out := b.call("POST", "/api/v1/nodes/join", map[string]string{"code": inv["code"].(string)}); res.StatusCode != 200 {
		t.Fatalf("join: %s", text(out))
	}
	if res, out := a.call("POST", "/api/v1/sites", map[string]any{"domain": "s.test", "template": "static", "publish": false}); res.StatusCode != 201 {
		t.Fatalf("site: %s", text(out))
	}
	os.WriteFile(filepath.Join(a.root, "sites", "s.test", "public", "big.bin"), bytes.Repeat([]byte("x"), 3<<20), 0o644)

	sendAndWait := func() map[string]any {
		if res, out := a.call("POST", "/api/v1/sites/s.test/export/send", map[string]any{"node": "beta", "name": "copy.s.test"}); res.StatusCode != 200 {
			t.Fatalf("send: %d %s", res.StatusCode, text(out))
		}
		var sent map[string]any
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			_, sent = a.call("GET", "/api/v1/sites/s.test/export/send", nil)
			if sent["done"] == true {
				break
			}
		}
		return sent
	}
	sent := sendAndWait()
	if sent["done"] != true || sent["error"] != nil || sent["import"] == nil {
		t.Fatalf("sending: %v", sent)
	}
	var job map[string]any
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		_, job = b.call("GET", "/api/v1/imports/"+sent["import"].(string), nil)
		if job["done"] == true {
			break
		}
	}
	if job["done"] != true || job["error"] != nil || job["name"] != "copy.s.test" {
		t.Fatalf("import on beta: %v", job)
	}
	got, err := os.ReadFile(filepath.Join(b.root, "sites", "copy.s.test", "public", "big.bin"))
	if err != nil || len(got) != 3<<20 {
		t.Fatalf("the folder on beta: %d bytes, %v", len(got), err)
	}
	mf, err := manifest.Load(filepath.Join(b.root, "sites", "copy.s.test"))
	if err != nil || mf.Staging == nil || mf.Staging.Node != "alpha" || mf.Staging.Of != "s.test" {
		t.Fatalf("the copy's mark: %+v %v", mf, err)
	}
	if _, err := os.Stat(filepath.Join(a.root, "sites", "s.test", manifest.FileName)); err != nil {
		t.Fatal("production went away")
	}

	// Its export prepared on beta and downloaded through alpha's panel,
	// by a browser that has no session on either.
	if res, out := b.call("POST", "/api/v1/sites/copy.s.test/export/prepare", nil); res.StatusCode != 200 {
		t.Fatalf("prepare on beta: %s", text(out))
	}
	var prep map[string]any
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		_, prep = b.call("GET", "/api/v1/sites/copy.s.test/export/prepare", nil)
		if prep["done"] == true {
			break
		}
	}
	link, _ := prep["path"].(string)
	if link == "" {
		t.Fatalf("prepared: %v", prep)
	}
	res, err := http.Get(a.http.URL + "/api/v1/nodes/" + bm.Self().ID + link)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || len(body) < 1<<10 {
		t.Fatalf("the link through alpha: %d, %d bytes", res.StatusCode, len(body))
	}

	// Again under the same name: beta refuses it, says so, and keeps
	// nothing of what it received.
	sent = sendAndWait()
	if e, _ := sent["error"].(string); !strings.Contains(e, "already a site") {
		t.Fatalf("a second copy under the same name: %v", sent)
	}
	if ents, _ := os.ReadDir(filepath.Join(b.root, "data", "imports")); len(ents) != 0 {
		t.Fatalf("beta kept the refused export: %v", ents)
	}
}
