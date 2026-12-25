package api

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// tgz is a .tar.gz of entries: name → content, or "->target" for a link.
func tgz(t *testing.T, entries ...[2]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		if target, ok := strings.CutPrefix(e[1], "->"); ok {
			if err := tw.WriteHeader(&tar.Header{Name: e[0], Typeflag: tar.TypeSymlink, Linkname: target, Mode: 0o777}); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := tw.WriteHeader(&tar.Header{Name: e[0], Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(e[1]))}); err != nil {
			t.Fatal(err)
		}
		tw.Write([]byte(e[1]))
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func readSite(t *testing.T, f *fixture, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(f.root, "sites", "a.test", rel))
	if err != nil {
		return "<" + err.Error() + ">"
	}
	return string(b)
}

// A folder made somewhere else, laid over the site's in one request:
// what it carries replaces what is there, what it does not carry (the
// site's runtime data) stays, its site.json is checked like any
// manifest, its links are left out, and nothing of it lands outside the
// site, neither by its own paths nor through a link already in the site.
func TestAFolderMadeElsewhereIsShippedOverTheSite(t *testing.T) {
	f := newFixture(t).withToken()
	if resp, body := f.call("POST", "/api/v1/sites", map[string]any{"domain": "a.test", "template": "static"}); resp.StatusCode != 201 && resp.StatusCode != 200 {
		t.Fatalf("create: %d %v", resp.StatusCode, body)
	}
	site := filepath.Join(f.root, "sites", "a.test")
	os.MkdirAll(filepath.Join(site, "public"), 0o755)
	os.WriteFile(filepath.Join(site, "public", "old.txt"), []byte("old"), 0o644)
	os.WriteFile(filepath.Join(site, "data.db"), []byte("runtime"), 0o644)

	arc := tgz(t,
		[2]string{"www/index.html", "<h1>new</h1>"},
		[2]string{"public/old.txt", "replaced"},
		[2]string{"www/js/app.js", "go()"},
		[2]string{"www/evil", "->/etc"},
		[2]string{"site.json", `{"version":2,"static":{"root":"www"}}`},
	)
	resp, body := f.call("POST", "/api/v1/sites/a.test/ship", arc, "Content-Type: application/gzip")
	if resp.StatusCode != 200 || body["files"] != float64(3) || body["manifest"] != true {
		t.Fatalf("ship: %d %v", resp.StatusCode, body)
	}
	for rel, want := range map[string]string{"www/index.html": "<h1>new</h1>", "www/js/app.js": "go()", "public/old.txt": "replaced", "data.db": "runtime"} {
		if got := readSite(t, f, rel); got != want {
			t.Fatalf("%s: %q, want %q", rel, got, want)
		}
	}
	if _, err := os.Lstat(filepath.Join(site, "www", "evil")); err == nil {
		t.Fatal("a link the archive carried was laid in the site")
	}
	if !strings.Contains(readSite(t, f, "site.json"), `"www"`) {
		t.Fatalf("manifest: %s", readSite(t, f, "site.json"))
	}

	// Into one folder of the site, made with the ones above it.
	if resp, body := f.call("POST", "/api/v1/sites/a.test/ship?path=www/docs/v1", tgz(t, [2]string{"a.md", "A"}), "Content-Type: application/gzip"); resp.StatusCode != 200 {
		t.Fatalf("ship into a folder: %d %v", resp.StatusCode, body)
	}
	if readSite(t, f, "www/docs/v1/a.md") != "A" {
		t.Fatal("not laid in the folder asked")
	}

	// A manifest that does not parse leaves the site on the one it had.
	resp, body = f.call("POST", "/api/v1/sites/a.test/ship", tgz(t, [2]string{"site.json", `{"version":2,"static":`}), "Content-Type: application/gzip")
	if resp.StatusCode != 422 || !strings.Contains(readSite(t, f, "site.json"), `"www"`) {
		t.Fatalf("bad manifest: %d %v", resp.StatusCode, body)
	}

	// Never outside: by a path of the archive, or through a link already
	// in the site.
	os.MkdirAll(filepath.Join(f.root, "outdir"), 0o755)
	os.WriteFile(filepath.Join(f.root, "outdir", "keep.txt"), []byte("keep"), 0o644)
	os.Symlink(filepath.Join(f.root, "outdir"), filepath.Join(site, "linkdir"))
	for name, arc := range map[string][]byte{
		"climbs":       tgz(t, [2]string{"../outside.txt", "x"}),
		"through link": tgz(t, [2]string{"linkdir/keep.txt", "x"}),
		"link folder":  tgz(t, [2]string{"linkdir/new/file.txt", "x"}),
	} {
		if resp, _ := f.call("POST", "/api/v1/sites/a.test/ship", arc, "Content-Type: application/gzip"); resp.StatusCode < 400 {
			t.Fatalf("%s: %d", name, resp.StatusCode)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(f.root, "outdir", "keep.txt")); string(b) != "keep" {
		t.Fatal("written through a link out of the site")
	}
	if _, err := os.Stat(filepath.Join(f.root, "outside.txt")); err == nil {
		t.Fatal("written outside the site")
	}
	if _, err := os.Stat(filepath.Join(f.root, "outdir", "new")); err == nil {
		t.Fatal("a folder made through a link out of the site")
	}
}

// A ship link works without a session for that one site, for an hour,
// more than once, and a wrong token opens nothing.
func TestAShipLinkShipsWithoutASession(t *testing.T) {
	f := newFixture(t).withToken()
	f.call("POST", "/api/v1/sites", map[string]any{"domain": "a.test", "template": "static"})
	resp, body := f.call("POST", "/api/v1/sites/a.test/ship/link?path=public", nil)
	link, _ := body["path"].(string)
	if resp.StatusCode != 200 || !strings.HasPrefix(link, "/api/v1/ship/") {
		t.Fatalf("link: %d %v", resp.StatusCode, body)
	}
	send := func(u string, arc []byte) int {
		res, err := http.Post(f.http.URL+u, "application/gzip", bytes.NewReader(arc))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	for i, content := range []string{"one", "two"} {
		if st := send(link, tgz(t, [2]string{"index.html", content})); st != 200 || readSite(t, f, "public/index.html") != content {
			t.Fatalf("shipment %d: %d %q", i, st, readSite(t, f, "public/index.html"))
		}
	}
	bad := link[:strings.Index(link, "token=")+6] + strings.Repeat("0", 32)
	if st := send(bad, tgz(t, [2]string{"index.html", "evil"})); st != 404 || readSite(t, f, "public/index.html") != "two" {
		t.Fatalf("wrong token: %d", st)
	}
	// The site's own route still wants a session.
	if st := send("/api/v1/sites/a.test/ship", tgz(t, [2]string{"x", "y"})); st != 401 {
		t.Fatalf("ship without a token: %d", st)
	}
}

// An AI app does a site's work where it is and the house only puts it
// online: a site made, files written (text, binary, one in pieces),
// listed, read, deleted, and a whole folder shipped through the link the
// app is given, as Claude Code would with its shell.
func TestAnAIAppWritesASiteItselfThroughMCP(t *testing.T) {
	f := newFixture(t).withToken()
	openExternal(f)
	call := func(name string, args map[string]any) string {
		t.Helper()
		_, out, _, _ := mcpRPC(t, f, f.token, "tools/call", map[string]any{"name": name, "arguments": args})
		s, isErr := toolText(t, out)
		if isErr {
			t.Fatalf("%s: %s", name, s)
		}
		return s
	}
	call("create_site", map[string]any{"domain": "a.test", "template": "static"})
	png := []byte{0x89, 'P', 'N', 'G', 0, 1, 2, 0xff}
	call("write_files", map[string]any{"site": "a.test", "files": []any{
		map[string]any{"path": "public/index.html", "content": "<h1>hi</h1>"},
		map[string]any{"path": "public/img.png", "content": base64.StdEncoding.EncodeToString(png), "encoding": "base64"},
		map[string]any{"path": "public/big.js", "content": "first-", "done": false},
	}})
	if _, err := os.Stat(filepath.Join(f.root, "sites", "a.test", "public", "big.js")); err == nil {
		t.Fatal("a file in pieces showed before its last piece")
	}
	call("write_files", map[string]any{"site": "a.test", "files": []any{map[string]any{"path": "public/big.js", "content": "second", "offset": 6}}})
	if readSite(t, f, "public/index.html") != "<h1>hi</h1>" || readSite(t, f, "public/img.png") != string(png) || readSite(t, f, "public/big.js") != "first-second" {
		t.Fatalf("written: %q %q %q", readSite(t, f, "public/index.html"), readSite(t, f, "public/img.png"), readSite(t, f, "public/big.js"))
	}
	if s := call("list_files", map[string]any{"site": "a.test", "path": "public"}); !strings.Contains(s, "img.png") || !strings.Contains(s, "big.js") {
		t.Fatalf("list: %s", s)
	}
	if s := call("read_file", map[string]any{"site": "a.test", "path": "public/index.html"}); s != "<h1>hi</h1>" {
		t.Fatalf("read: %q", s)
	}
	if s := call("read_file", map[string]any{"site": "a.test", "path": "public/img.png"}); !strings.Contains(s, base64.StdEncoding.EncodeToString(png)) {
		t.Fatalf("read binary: %q", s)
	}
	call("delete_files", map[string]any{"site": "a.test", "paths": []any{"public/big.js"}})
	if _, err := os.Stat(filepath.Join(f.root, "sites", "a.test", "public", "big.js")); err == nil {
		t.Fatal("not deleted")
	}
	// A manifest that does not parse is refused, not written.
	_, out, _, _ := mcpRPC(t, f, f.token, "tools/call", map[string]any{"name": "write_files", "arguments": map[string]any{"site": "a.test", "files": []any{map[string]any{"path": "site.json", "content": "{"}}}})
	if s, isErr := toolText(t, out); !isErr || !strings.Contains(readSite(t, f, "site.json"), "static") {
		t.Fatalf("bad manifest: %v %q", isErr, s)
	}

	s := call("ship_link", map[string]any{"site": "a.test"})
	u := strings.SplitN(s, "\n", 2)[0]
	if !strings.HasPrefix(u, f.http.URL+"/api/v1/ship/") || !strings.Contains(s, "curl ") || !strings.Contains(s, u) {
		t.Fatalf("ship_link: %s", s)
	}
	res, err := http.Post(u, "application/gzip", bytes.NewReader(tgz(t, [2]string{"public/index.html", "<h1>shipped</h1>"}, [2]string{"public/app.js", "go()"})))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 || readSite(t, f, "public/index.html") != "<h1>shipped</h1>" || readSite(t, f, "public/app.js") != "go()" || readSite(t, f, "public/img.png") != string(png) {
		t.Fatalf("shipped: %d %q", res.StatusCode, readSite(t, f, "public/index.html"))
	}
	// A command where the site runs, in its folder.
	if s := call("run_command", map[string]any{"site": "a.test", "command": "cat public/app.js"}); !strings.HasPrefix(s, "exit 0") || !strings.Contains(s, "go()") {
		t.Fatalf("run_command: %q", s)
	}
}
