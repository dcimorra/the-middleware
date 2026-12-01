package storage

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestRealServers runs the destination test against real servers, one per
// protocol, described in the file STORAGE_LIVE names:
//
//	{"destinations": [{"name": "box", "protocol": "sftp", "host": "…", …}],
//	 "authorized_keys": "/home/bk/.ssh/authorized_keys", "insecure_tls": true}
//
// The SSH key each SSH destination gets is appended to authorized_keys
// when one is named (a local sshd), so the run needs no hand in between.
// It was run against OpenSSH, vsftpd with TLS, Samba, wsgidav and moto
// before the module shipped; the fakes in the other tests are what CI
// runs.
func TestRealServers(t *testing.T) {
	file := os.Getenv("STORAGE_LIVE")
	if file == "" {
		t.Skip("STORAGE_LIVE names a file of real destinations")
	}
	var spec struct {
		Destinations   []Destination `json:"destinations"`
		AuthorizedKeys string        `json:"authorized_keys"`
		InsecureTLS    bool          `json:"insecure_tls"`
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	st, err := OpenStore(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range spec.Destinations {
		t.Run(d.Name, func(t *testing.T) {
			v, err := st.Save(d)
			if err != nil {
				t.Fatal(err)
			}
			if v.PublicKey != "" && spec.AuthorizedKeys != "" {
				f, err := os.OpenFile(spec.AuthorizedKeys, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
				if err != nil {
					t.Fatal(err)
				}
				f.WriteString(v.PublicKey + "\n")
				f.Close()
			}
			b, err := st.Open(d.Name)
			if err != nil {
				t.Fatal(err)
			}
			if fb, ok := b.(*ftpBackend); ok && spec.InsecureTLS {
				fb.TLS = &tls.Config{InsecureSkipVerify: true}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			lines := Test(ctx, b)
			for _, l := range lines {
				t.Logf("%v %s", l.OK, l.Text)
			}
			if Failed(lines) {
				t.Fatal("the test failed")
			}
			// A copy's whole life: two copies in a nested folder, listed
			// with their sizes, one deleted.
			src := filepath.Join(t.TempDir(), "c")
			os.WriteFile(src, []byte("0123456789"), 0o600)
			for _, n := range []string{"20261201-030000-scheduled.sql.gz", "20261202-030000-scheduled.sql.gz"} {
				if err := b.Put(ctx, "example.com/db", n, src); err != nil {
					t.Fatal(err)
				}
			}
			es, err := b.List(ctx, "example.com/db")
			if err != nil || len(es) != 2 || es[0].Size != 10 {
				t.Fatalf("list: %v %+v", err, es)
			}
			if err := b.Delete(ctx, "example.com/db", es[0].Name); err != nil {
				t.Fatal(err)
			}
			if err := b.Delete(ctx, "example.com/db", es[0].Name); err != nil {
				t.Fatalf("deleting what is gone: %v", err)
			}
			es, _ = b.List(ctx, "example.com/db")
			if len(es) != 1 {
				t.Fatalf("after delete: %+v", es)
			}
			_ = b.Delete(ctx, "example.com/db", es[0].Name)
			if es, err := b.List(ctx, "nowhere/at-all"); err != nil || len(es) != 0 {
				t.Fatalf("a folder that is not there: %v %+v", err, es)
			}
		})
	}
}
