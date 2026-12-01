package storage

import (
	"bufio"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCheckRefusesWhatWouldReachACommandLine(t *testing.T) {
	ok := []Destination{
		{Name: "box", Protocol: SFTP, Host: "u1.your-storagebox.de", Port: 23, User: "u1", Path: "backups"},
		{Name: "s3", Protocol: S3, Host: "fsn1.your-objectstorage.com", Bucket: "my-bucket", User: "AK", Password: "SK"},
		{Name: "nas", Protocol: SMB, Host: "10.0.0.2", User: "bk", Password: "p w", Share: "backup"},
		{Name: "dav", Protocol: WebDAV, Host: "[::1]", User: "bk", Password: "x", Path: "/a b/c"},
	}
	for _, d := range ok {
		if err := d.Check(); err != nil {
			t.Errorf("%s: %v", d.Name, err)
		}
	}
	bad := map[string]Destination{
		"name":      {Name: "Box", Protocol: SFTP, Host: "h", User: "u"},
		"protocol":  {Name: "x", Protocol: "gopher", Host: "h", User: "u"},
		"host":      {Name: "x", Protocol: SFTP, Host: "h;rm -rf /", User: "u"},
		"user":      {Name: "x", Protocol: SFTP, Host: "h", User: "-oProxyCommand=x"},
		"path ..":   {Name: "x", Protocol: SFTP, Host: "h", User: "u", Path: "a/../../etc"},
		"path qte":  {Name: "x", Protocol: SFTP, Host: "h", User: "u", Path: `a"b`},
		"password":  {Name: "x", Protocol: FTP, Host: "h", User: "u", Password: "a\r\nDELE x"},
		"no pass":   {Name: "x", Protocol: FTP, Host: "h", User: "u"},
		"no share":  {Name: "x", Protocol: SMB, Host: "h", User: "u", Password: "p"},
		"no bucket": {Name: "x", Protocol: S3, Host: "h", User: "u", Password: "p"},
	}
	for what, d := range bad {
		if err := d.Check(); err == nil {
			t.Errorf("%s: accepted", what)
		}
	}
	for _, s := range []string{"../x", "a/b c", ".hidden", "a//b"} {
		if CheckDir(s) == nil {
			t.Errorf("dir %q accepted", s)
		}
	}
}

// The key the house writes is one OpenSSH reads: ssh-keygen derives the
// same public key from it.
func TestNewKeyIsOneOpenSSHReads(t *testing.T) {
	priv, pub, err := NewKey("middleware-box")
	if err != nil {
		t.Fatal(err)
	}
	again, err := PublicKey(priv, "middleware-box")
	if err != nil || again != pub {
		t.Fatalf("public key read back %q %v, want %q", again, err, pub)
	}
	if _, err := ImportKey(string(priv)); err != nil {
		t.Fatalf("its own key refused: %v", err)
	}
	if _, err := ImportKey("ssh-ed25519 AAAA"); err == nil {
		t.Fatal("a public key taken as a private one")
	}
	bin, err := exec.LookPath("ssh-keygen")
	if err != nil {
		t.Skip("no ssh-keygen here")
	}
	f := filepath.Join(t.TempDir(), "k")
	os.WriteFile(f, priv, 0o600)
	out, err := exec.Command(bin, "-y", "-f", f).Output()
	if err != nil {
		t.Fatalf("ssh-keygen cannot read the key: %v", err)
	}
	if got := strings.Fields(string(out)); len(got) < 2 || got[0]+" "+got[1] != strings.Join(strings.Fields(pub)[:2], " ") {
		t.Fatalf("ssh-keygen says %q, the house %q", out, pub)
	}
}

// Signature Version 4 as AWS documents it, with its own examples
// (docs.aws.amazon.com, "Signature Calculations for the Authorization
// Header: Transferring Payload in a Single Chunk").
func TestSignMatchesAWSExamples(t *testing.T) {
	at := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
	cases := []struct{ url, sig string }{
		{"https://examplebucket.s3.amazonaws.com/?lifecycle", "fea454ca298b7da1c68078a5d1bdbfbbe0d65c699e0f91ac7a200a0136783543"},
		{"https://examplebucket.s3.amazonaws.com/?max-keys=2&prefix=J", "34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7"},
	}
	for _, c := range cases {
		req, _ := http.NewRequest("GET", c.url, nil)
		sign(req, "AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "us-east-1", "s3", emptySHA256, at)
		if got := req.Header.Get("Authorization"); !strings.HasSuffix(got, "Signature="+c.sig) {
			t.Errorf("%s:\n%s\nwant signature %s", c.url, got, c.sig)
		}
	}
}

func TestListingsAreRead(t *testing.T) {
	ls := "sftp> ls -ln \"x\"\n-rw-r--r--    1 1000     1000          146 Dec  1 09:08 20261201-090854-manual.sql.gz\ndrwxr-xr-x    2 1000     1000         4096 Dec  1 09:08 sub\ntotal 8\n-rw-------    1 0 0 7 Jan  1  2026 a name with spaces\n"
	es := parseLsLong(ls)
	if len(es) != 2 || es[0].Name != "20261201-090854-manual.sql.gz" || es[0].Size != 146 || es[1].Name != "a name with spaces" {
		t.Fatalf("ls: %+v", es)
	}
	rs := "drwxrwxr-x          4,096 2026/12/01 09:08:54 .\n-rw-------            146 2026/12/01 09:08:54 20261201-090854-manual.sql.gz\n-rw-------      1,234,567 2026/12/01 09:08:58 b\n"
	es = parseRsyncList(rs)
	if len(es) != 2 || es[0].Size != 146 || es[1].Size != 1234567 || es[1].MTime.IsZero() {
		t.Fatalf("rsync: %+v", es)
	}
	smb := "  .                                   D        0  Tue Dec  1 09:08:54 2026\n  ..                                  D        0  Tue Dec  1 09:08:54 2026\n  20261201-090854-manual.sql.gz       A      146  Tue Dec  1 09:08:54 2026\n  my file.gz                          N       10  Tue Dec  1 09:08:54 2026\n  sub                                 D        0  Tue Dec  1 09:08:54 2026\n\n\t\t102297016 blocks of size 1024. 54326616 blocks available\n"
	es = parseSmbList(smb)
	if len(es) != 2 || es[0].Name != "20261201-090854-manual.sql.gz" || es[0].Size != 146 || es[1].Name != "my file.gz" {
		t.Fatalf("smb: %+v", es)
	}
}

// memFS is the files a fake server holds, by slash path.
type memFS struct {
	mu    sync.Mutex
	files map[string][]byte
	dirs  map[string]bool
}

func newMemFS() *memFS { return &memFS{files: map[string][]byte{}, dirs: map[string]bool{"/": true}} }

func (m *memFS) list(dir string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for p := range m.files {
		if path.Dir(p) == dir {
			out = append(out, path.Base(p))
		}
	}
	sort.Strings(out)
	return out
}

// A WebDAV server's answers, as a share answers them: MKCOL refuses a
// folder whose parent is missing (409), which is what the first real
// server found the house doing.
func fakeDAV(t *testing.T, fs *memFS) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != "bk" || p != "pw" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		p := strings.TrimSuffix(r.URL.Path, "/")
		if p == "" {
			p = "/"
		}
		fs.mu.Lock()
		defer fs.mu.Unlock()
		switch r.Method {
		case "MKCOL":
			if fs.dirs[p] {
				w.WriteHeader(http.StatusMethodNotAllowed)
			} else if !fs.dirs[path.Dir(p)] {
				w.WriteHeader(http.StatusConflict)
			} else {
				fs.dirs[p] = true
				w.WriteHeader(http.StatusCreated)
			}
		case http.MethodPut:
			if !fs.dirs[path.Dir(p)] {
				w.WriteHeader(http.StatusConflict)
				return
			}
			b, _ := io.ReadAll(r.Body)
			fs.files[p] = b
			w.WriteHeader(http.StatusCreated)
		case "MOVE":
			u, _ := url.Parse(r.Header.Get("Destination"))
			fs.files[u.Path] = fs.files[p]
			delete(fs.files, p)
			w.WriteHeader(http.StatusCreated)
		case http.MethodGet:
			b, ok := fs.files[p]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Write(b)
		case http.MethodDelete:
			if _, ok := fs.files[p]; !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			delete(fs.files, p)
			w.WriteHeader(http.StatusNoContent)
		case "PROPFIND":
			if !fs.dirs[p] {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusMultiStatus)
			fmt.Fprintf(w, `<?xml version="1.0"?><d:multistatus xmlns:d="DAV:"><d:response><d:href>%s/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`, p)
			for f, b := range fs.files {
				if path.Dir(f) == p {
					fmt.Fprintf(w, `<d:response><d:href>%s</d:href><d:propstat><d:prop><d:resourcetype/><d:getcontentlength>%d</d:getcontentlength></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`, (&url.URL{Path: f}).EscapedPath(), len(b))
				}
			}
			io.WriteString(w, `</d:multistatus>`)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
}

func hostPort(t *testing.T, raw string) (string, int) {
	u, _ := url.Parse(raw)
	h, p, _ := net.SplitHostPort(u.Host)
	n, _ := strconv.Atoi(p)
	return h, n
}

func TestWebDAV(t *testing.T) {
	fs := newMemFS()
	srv := fakeDAV(t, fs)
	defer srv.Close()
	h, p := hostPort(t, srv.URL)
	b, err := Open(Destination{Name: "dav", Protocol: WebDAV, Host: h, Port: p, HTTP: true, User: "bk", Password: "pw", Path: "remote.php/dav"}, Env{})
	if err != nil {
		t.Fatal(err)
	}
	if lines := Test(context.Background(), b); Failed(lines) {
		t.Fatalf("%+v", lines)
	}
	lifecycle(t, b)
	bad, _ := Open(Destination{Name: "dav", Protocol: WebDAV, Host: h, Port: p, HTTP: true, User: "bk", Password: "nope"}, Env{})
	if lines := Test(context.Background(), bad); !Failed(lines) || !strings.Contains(lines[0].Text, "refused") {
		t.Fatalf("a wrong password: %+v", lines)
	}
}

// A store that answers S3 the way the services do, by path style, and
// refuses a request that is not signed.
func TestS3(t *testing.T) {
	fs := newMemFS()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=AK/") || r.Header.Get("X-Amz-Content-Sha256") == "" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if bucket != "backups" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fs.mu.Lock()
		defer fs.mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			fs.files[key] = b
		case http.MethodGet:
			if key == "" {
				type obj struct {
					Key  string
					Size int
				}
				var l struct {
					XMLName  xml.Name `xml:"ListBucketResult"`
					Contents []obj
				}
				prefix := r.URL.Query().Get("prefix")
				for k, b := range fs.files {
					if strings.HasPrefix(k, prefix) {
						l.Contents = append(l.Contents, obj{k, len(b)})
					}
				}
				xml.NewEncoder(w).Encode(l)
				return
			}
			b, ok := fs.files[key]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Write(b)
		case http.MethodDelete:
			delete(fs.files, key)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()
	h, p := hostPort(t, srv.URL)
	b, err := Open(Destination{Name: "s3", Protocol: S3, Host: h, Port: p, HTTP: true, PathStyle: true, Bucket: "backups", User: "AK", Password: "SK", Path: "middleware"}, Env{})
	if err != nil {
		t.Fatal(err)
	}
	if lines := Test(context.Background(), b); Failed(lines) {
		t.Fatalf("%+v", lines)
	}
	lifecycle(t, b)
}

// fakeFTP is a plain FTP server with what the house uses: USER/PASS,
// TYPE, EPSV, MKD, STOR, RETR, MLSD, DELE, RNFR/RNTO.
func fakeFTP(t *testing.T, fs *memFS) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serveFTP(c, fs)
		}
	}()
	return ln.Addr().String()
}

func serveFTP(c net.Conn, fs *memFS) {
	defer c.Close()
	r := bufio.NewReader(c)
	say := func(f string, a ...any) { fmt.Fprintf(c, f+"\r\n", a...) }
	say("220 fake")
	var data net.Listener
	var from string
	abs := func(p string) string {
		if !strings.HasPrefix(p, "/") {
			p = "/home/" + p
		}
		return path.Clean(p)
	}
	fs.mu.Lock()
	fs.dirs["/home"] = true
	fs.mu.Unlock()
	accept := func() net.Conn {
		dc, err := data.Accept()
		data.Close()
		if err != nil {
			return nil
		}
		return dc
	}
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd, arg, _ := strings.Cut(strings.TrimRight(line, "\r\n"), " ")
		fs.mu.Lock()
		switch strings.ToUpper(cmd) {
		case "USER":
			say("331 password")
		case "PASS":
			if arg == "pw" {
				say("230 in")
			} else {
				say("530 no")
			}
		case "TYPE":
			say("200 ok")
		case "EPSV":
			data, _ = net.Listen("tcp", "127.0.0.1:0")
			say("229 Entering Extended Passive Mode (|||%d|)", data.Addr().(*net.TCPAddr).Port)
		case "MKD":
			p := abs(arg)
			if fs.dirs[p] || !fs.dirs[path.Dir(p)] {
				say("550 no")
			} else {
				fs.dirs[p] = true
				say("257 made")
			}
		case "STOR":
			p := abs(arg)
			if !fs.dirs[path.Dir(p)] {
				say("553 Could not create file.")
				break
			}
			say("150 go")
			fs.mu.Unlock()
			dc := accept()
			b, _ := io.ReadAll(dc)
			dc.Close()
			fs.mu.Lock()
			fs.files[p] = b
			say("226 done")
		case "RETR":
			b, ok := fs.files[abs(arg)]
			if !ok {
				say("550 no")
				break
			}
			say("150 go")
			fs.mu.Unlock()
			dc := accept()
			dc.Write(b)
			dc.Close()
			fs.mu.Lock()
			say("226 done")
		case "MLSD":
			p := abs(arg)
			if !fs.dirs[p] {
				say("550 no")
				break
			}
			var out strings.Builder
			for f, b := range fs.files {
				if path.Dir(f) == p {
					fmt.Fprintf(&out, "type=file;size=%d;modify=20261201090000; %s\r\n", len(b), path.Base(f))
				}
			}
			fmt.Fprintf(&out, "type=dir;modify=20261201090000; sub\r\n")
			say("150 go")
			fs.mu.Unlock()
			dc := accept()
			io.WriteString(dc, out.String())
			dc.Close()
			fs.mu.Lock()
			say("226 done")
		case "DELE":
			if _, ok := fs.files[abs(arg)]; !ok {
				say("550 no")
				break
			}
			delete(fs.files, abs(arg))
			say("250 gone")
		case "RNFR":
			from = abs(arg)
			say("350 go on")
		case "RNTO":
			fs.files[abs(arg)] = fs.files[from]
			delete(fs.files, from)
			say("250 renamed")
		case "QUIT":
			say("221 bye")
			fs.mu.Unlock()
			return
		default:
			say("502 no")
		}
		fs.mu.Unlock()
	}
}

func TestFTP(t *testing.T) {
	fs := newMemFS()
	addr := fakeFTP(t, fs)
	h, p, _ := net.SplitHostPort(addr)
	port, _ := strconv.Atoi(p)
	b, err := Open(Destination{Name: "ftp", Protocol: FTP, Host: h, Port: port, User: "bk", Password: "pw", Path: "backups/deep"}, Env{})
	if err != nil {
		t.Fatal(err)
	}
	if lines := Test(context.Background(), b); Failed(lines) {
		t.Fatalf("%+v", lines)
	}
	lifecycle(t, b)
	if !fs.dirs["/home/backups/deep/shop.example/db"] {
		t.Fatalf("folders made: %v", fs.dirs)
	}
}

// lifecycle is a copy's whole life on b: two copies in a nested folder,
// listed with their sizes, one deleted, twice.
func lifecycle(t *testing.T, b Backend) {
	t.Helper()
	ctx := context.Background()
	src := filepath.Join(t.TempDir(), "c")
	os.WriteFile(src, []byte("0123456789"), 0o600)
	names := []string{"20261201-030000-scheduled.sql.gz", "20261202-030000-scheduled.sql.gz"}
	for _, n := range names {
		if err := b.Put(ctx, "shop.example/db", n, src); err != nil {
			t.Fatal(err)
		}
	}
	es, err := b.List(ctx, "shop.example/db")
	if err != nil || len(es) != 2 || es[0].Name != names[0] || es[0].Size != 10 {
		t.Fatalf("list: %v %+v", err, es)
	}
	dst := filepath.Join(t.TempDir(), "d")
	if err := b.Get(ctx, "shop.example/db", names[1], dst); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(dst); string(got) != "0123456789" {
		t.Fatalf("got %q", got)
	}
	for i := 0; i < 2; i++ {
		if err := b.Delete(ctx, "shop.example/db", names[0]); err != nil {
			t.Fatalf("delete %d: %v", i, err)
		}
	}
	if es, _ := b.List(ctx, "shop.example/db"); len(es) != 1 {
		t.Fatalf("after delete: %+v", es)
	}
	if es, err := b.List(ctx, "nowhere"); err != nil || len(es) != 0 {
		t.Fatalf("a folder that is not there: %v %+v", err, es)
	}
	if err := b.Put(ctx, "../etc", "x", src); err == nil {
		t.Fatal("a folder with .. accepted")
	}
}
