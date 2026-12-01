package storage

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dcimorra/the-middleware/internal/modules"
	"github.com/dcimorra/the-middleware/internal/storage"
)

func setup(t *testing.T) (*Module, *modules.Manager, http.Handler, string) {
	root := t.TempDir()
	mgr, err := modules.New(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	st, err := storage.OpenStore(root)
	if err != nil {
		t.Fatal(err)
	}
	m := New(mgr, st)
	mgr.Register(m)
	mux := http.NewServeMux()
	for p, h := range m.Routes() {
		mux.Handle(p, h)
	}
	return m, mgr, mux, root
}

func call(t *testing.T, h http.Handler, method, path, body string) (int, map[string]any) {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body == "" {
		req.ContentLength = 0
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

// A destination saved from the panel keeps its password encrypted and
// never shows it back; an SSH one gets its own key, whose public half is
// shown; a site only ever sees names; and with the module off a backup
// is told so rather than sent anywhere.
func TestDestinationsAreTheNodesAndKeepTheirSecrets(t *testing.T) {
	m, mgr, h, root := setup(t)
	if _, err := m.Remote("box"); !errors.Is(err, ErrOff) {
		t.Fatalf("module off: %v", err)
	}
	if _, err := mgr.Enable(context.Background(), Key, modules.Config{}, nil); err != nil {
		t.Fatal(err)
	}
	code, out := call(t, h, "PUT", "/destinations/ftp", `{"protocol":"ftp","host":"ftp.example.com","user":"u","password":"hunter2-secret","path":"backups"}`)
	if code != 200 || out["has_password"] != true || out["password"] != nil {
		t.Fatalf("%d %v", code, out)
	}
	raw, _ := os.ReadFile(filepath.Join(root, "data", "storage", "destinations.json"))
	if strings.Contains(string(raw), "hunter2-secret") {
		t.Fatal("the password is in clear on disk")
	}
	// Saved again without a password: the stored one is kept.
	if code, _ := call(t, h, "PUT", "/destinations/ftp", `{"protocol":"ftp","host":"ftp.example.com","user":"u","path":"other"}`); code != 200 {
		t.Fatal(code)
	}
	if d, err := m.Store.Get("ftp"); err != nil || d.Password != "hunter2-secret" || d.Path != "other" {
		t.Fatalf("%+v %v", d, err)
	}
	code, out = call(t, h, "PUT", "/destinations/box", `{"protocol":"sftp","host":"u1.your-storagebox.de","port":23,"user":"u1"}`)
	if code != 200 || !strings.HasPrefix(out["public_key"].(string), "ssh-ed25519 ") {
		t.Fatalf("%d %v", code, out)
	}
	first := out["public_key"]
	if _, out = call(t, h, "POST", "/destinations/box/key", ""); out["public_key"] == first {
		t.Fatal("a new key is the old one")
	}
	if code, _ := call(t, h, "PUT", "/destinations/bad", `{"protocol":"sftp","host":"x;reboot","user":"u"}`); code != 400 {
		t.Fatalf("a host with a ; was taken: %d", code)
	}
	ch := m.Choices()
	if len(ch) != 2 || ch[0].Name != "box" || ch[0].Protocol != "sftp" {
		t.Fatalf("choices %+v", ch)
	}
	if b, _ := json.Marshal(ch); strings.Contains(string(b), "storagebox") || strings.Contains(string(b), "u1") {
		t.Fatalf("a site sees where the destination is: %s", b)
	}
	if _, err := m.Remote("box"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Remote("nowhere"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("unknown destination: %v", err)
	}
	if code, _ := call(t, h, "DELETE", "/destinations/box", ""); code != 200 {
		t.Fatal(code)
	}
	if _, err := os.Stat(filepath.Join(root, "data", "storage", "keys", "box")); !os.IsNotExist(err) {
		t.Fatal("the key of a removed destination is still there")
	}
	if code, _ := call(t, h, "DELETE", "/destinations/box", ""); code != 404 {
		t.Fatal(code)
	}
}
