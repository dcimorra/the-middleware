// Package storage is the places outside this machine where the house can
// keep files: a storage box, an FTP account, a WebDAV share, an S3 bucket,
// a Windows share, any server reached over SSH. Each is a Destination the
// operator names on a node (the storage module); a site's backup names
// the destination its copies go to, and never learns the credentials.
//
// The protocols are the ones such services speak, and none needs a
// library: FTP and FTPS, WebDAV and S3 are written here against the
// standard library; SFTP, SCP and rsync run the machine's OpenSSH and
// rsync, and SMB its smbclient (the installer's requirements bring them),
// the way the core runs git rather than linking one.
//
// Every backend does the same five things, on paths below the
// destination's own folder: put a local file, get one back to a local
// file, list a folder, delete a file, and nothing else. A put lands under
// a temporary name and is renamed once whole wherever the protocol can
// rename, so a copy cut halfway is never listed as a copy.
package storage

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Protocols, as a destination names them.
const (
	SFTP         = "sftp"
	SCP          = "scp"
	Rsync        = "rsync"
	FTP          = "ftp"
	FTPS         = "ftps"          // explicit TLS (AUTH TLS) on the FTP port
	FTPSImplicit = "ftps-implicit" // TLS from the first byte, port 990
	WebDAV       = "webdav"
	SMB          = "smb"
	S3           = "s3"
)

// Protocols is every protocol, in the order the panel offers them.
var Protocols = []string{SFTP, SCP, Rsync, FTP, FTPS, FTPSImplicit, WebDAV, SMB, S3}

// UsesSSH says the protocol authenticates with the destination's SSH key.
func UsesSSH(p string) bool { return p == SFTP || p == SCP || p == Rsync }

// DefaultPort is the protocol's usual port.
func DefaultPort(p string) int {
	switch p {
	case SFTP, SCP, Rsync:
		return 22
	case FTP, FTPS:
		return 21
	case FTPSImplicit:
		return 990
	case SMB:
		return 445
	}
	return 443 // webdav, s3
}

// Destination is one place, as the operator described it. Password is in
// clear here; the store keeps it encrypted.
type Destination struct {
	Name     string `json:"name"`
	Protocol string `json:"protocol"`
	// Host is the server: a name or an address. For S3 it is the
	// endpoint (s3.eu-central-1.amazonaws.com, fsn1.your-objectstorage.com).
	Host string `json:"host"`
	// Port is the protocol's own when 0.
	Port int    `json:"port,omitempty"`
	User string `json:"user,omitempty"`
	// Password is the account's password; for S3, the secret key (User
	// is then the access key). SFTP, SCP and rsync use the key instead.
	Password string `json:"password,omitempty"`
	// Path is the folder every file goes under, created as needed below
	// what exists: "backups", "/home/backups". Empty is the account's
	// own folder.
	Path string `json:"path,omitempty"`
	// Share is the SMB share's name; Bucket the S3 bucket's.
	Share  string `json:"share,omitempty"`
	Bucket string `json:"bucket,omitempty"`
	// Region signs S3 requests; empty is us-east-1, which most
	// S3-compatible services accept whatever their own region.
	Region string `json:"region,omitempty"`
	// Domain is the SMB workgroup or domain, when the server wants one.
	Domain string `json:"domain,omitempty"`
	// PathStyle asks S3 for bucket-in-the-path URLs, which every
	// S3-compatible service takes; off is bucket.host, which is AWS's.
	PathStyle bool `json:"path_style,omitempty"`
	// HTTP is WebDAV and S3 without TLS: a server on a private network.
	HTTP bool   `json:"http,omitempty"`
	Note string `json:"note,omitempty"`
}

// Entry is one file in a listed folder.
type Entry struct {
	Name  string    `json:"name"`
	Size  int64     `json:"size"`
	MTime time.Time `json:"mtime,omitzero"`
}

// Backend is a destination opened: what the house does with it. dir is a
// slash-separated path below the destination's folder ("" is the folder
// itself); name is a file's name in it, never a path.
type Backend interface {
	// Put sends the local file src as dir/name, creating dir.
	Put(ctx context.Context, dir, name, src string) error
	// Get writes dir/name into the local file dst.
	Get(ctx context.Context, dir, name, dst string) error
	// List is the files in dir (not its folders); a dir that does not
	// exist is empty, not an error.
	List(ctx context.Context, dir string) ([]Entry, error)
	// Delete removes dir/name; one that is not there is not an error.
	Delete(ctx context.Context, dir, name string) error
}

// Env is what a backend needs of this machine: where the SSH key and the
// known hosts are, and a folder for files it must write to run.
type Env struct {
	// Key is the private key's file, for the SSH protocols.
	Key string
	// KnownHosts is the file of hosts already met.
	KnownHosts string
	// Temp is a folder the house alone reads (smbclient's credentials).
	Temp string
	// Bin finds a program (exec.LookPath in production).
	Bin func(name string) (string, error)
}

var (
	nameRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	hostRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]*$|^\[[0-9a-fA-F:.]+\]$`)
	userRe  = regexp.MustCompile(`^[A-Za-z0-9._@+\\-]{1,128}$`)
	wordRe  = regexp.MustCompile(`^[A-Za-z0-9._ $-]{1,128}$`)
	pathRe  = regexp.MustCompile(`^[A-Za-z0-9._/ @+~-]*$`)
	bucket  = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,62}$`)
	region  = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
	fileRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,200}$`)
	dirPart = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,200}$`)
)

// ValidName reports whether s can name a destination: a site's manifest
// writes it, and it is a file's name under data/storage.
func ValidName(s string) bool { return nameRe.MatchString(s) }

// ErrInvalid says a destination or a path cannot be used.
var ErrInvalid = errors.New("invalid")

// Check says what is wrong with d, or nothing. The fields reach command
// lines and protocol commands: anything a shell, an sftp batch or an FTP
// command would read as more than a word is refused here, once.
func (d *Destination) Check() error {
	bad := func(f string, a ...any) error { return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(f, a...)) }
	if !ValidName(d.Name) {
		return bad("name %q: a-z, 0-9 and -, up to 32", d.Name)
	}
	known := false
	for _, p := range Protocols {
		known = known || p == d.Protocol
	}
	if !known {
		return bad("protocol %q is not one of %s", d.Protocol, strings.Join(Protocols, ", "))
	}
	if !hostRe.MatchString(d.Host) {
		return bad("host %q is not a host name or an address", d.Host)
	}
	if d.Port < 0 || d.Port > 65535 {
		return bad("port %d", d.Port)
	}
	if d.Protocol != S3 && d.User == "" {
		return bad("%s needs a user", d.Protocol)
	}
	if d.User != "" && !userRe.MatchString(d.User) {
		return bad("user %q has characters a server would not take", d.User)
	}
	if strings.ContainsAny(d.Password, "\r\n\x00") {
		return bad("the password has a line break")
	}
	if !pathRe.MatchString(d.Path) || strings.Contains("/"+d.Path+"/", "/../") {
		return bad("path %q: letters, digits, . _ - / space @ + ~, and no ..", d.Path)
	}
	switch d.Protocol {
	case SMB:
		if !wordRe.MatchString(d.Share) {
			return bad("smb needs the share's name")
		}
		if d.Domain != "" && !wordRe.MatchString(d.Domain) {
			return bad("domain %q", d.Domain)
		}
	case S3:
		if !bucket.MatchString(d.Bucket) {
			return bad("s3 needs the bucket's name (lower case, 3 to 63)")
		}
		if d.Region != "" && !region.MatchString(d.Region) {
			return bad("region %q", d.Region)
		}
		if d.User == "" || d.Password == "" {
			return bad("s3 needs the access key (user) and the secret key (password)")
		}
	case FTP, FTPS, FTPSImplicit, WebDAV:
		if d.Password == "" {
			return bad("%s needs the account's password", d.Protocol)
		}
	}
	if d.Protocol == SMB && d.Password == "" {
		return bad("smb needs the account's password")
	}
	return nil
}

// PortOrDefault is the port to dial.
func (d *Destination) PortOrDefault() int {
	if d.Port > 0 {
		return d.Port
	}
	return DefaultPort(d.Protocol)
}

// Open builds the backend for d.
func Open(d Destination, env Env) (Backend, error) {
	if err := d.Check(); err != nil {
		return nil, err
	}
	if env.Bin == nil {
		env.Bin = lookPath
	}
	switch d.Protocol {
	case SFTP, SCP, Rsync:
		return &sshBackend{d: d, env: env}, nil
	case FTP, FTPS, FTPSImplicit:
		return &ftpBackend{d: d}, nil
	case WebDAV:
		return newWebDAV(d), nil
	case SMB:
		return &smbBackend{d: d, env: env}, nil
	case S3:
		return newS3(d), nil
	}
	return nil, fmt.Errorf("%w: protocol %q", ErrInvalid, d.Protocol)
}

// join is the destination's folder and dir, slash-separated, clean, with
// no leading slash unless the folder had one.
func join(base, dir string) string {
	p := path.Join(base, dir)
	if p == "." {
		return ""
	}
	return p
}

// CheckDir refuses a dir that is not a few plain names separated by
// slashes: the house writes these (domain/backup), never a visitor.
func CheckDir(dir string) error {
	if dir == "" {
		return nil
	}
	for _, p := range strings.Split(dir, "/") {
		if !dirPart.MatchString(p) {
			return fmt.Errorf("%w: folder %q", ErrInvalid, dir)
		}
	}
	return nil
}

// CheckFile refuses a name that is not one plain file name.
func CheckFile(name string) error {
	if !fileRe.MatchString(name) {
		return fmt.Errorf("%w: file %q", ErrInvalid, name)
	}
	return nil
}

func checkArgs(dir, name string) error {
	if err := CheckDir(dir); err != nil {
		return err
	}
	if name == "" {
		return nil
	}
	return CheckFile(name)
}

// sortEntries puts a listing in name order: copies are named by when.
func sortEntries(es []Entry) []Entry {
	if es == nil {
		es = []Entry{}
	}
	sort.Slice(es, func(i, j int) bool { return es[i].Name < es[j].Name })
	return es
}

// Line is one step of a test, as the panel shows it.
type Line struct {
	OK   bool   `json:"ok"`
	Text string `json:"text"`
}

// Test proves the destination does what a backup will ask of it, for
// real: a small file is put, listed, read back and compared, and deleted.
// Reading a listing alone said nothing of a folder the account may not
// write, which is what the first night's copy would find.
func Test(ctx context.Context, b Backend) []Line {
	var lines []Line
	say := func(ok bool, f string, a ...any) { lines = append(lines, Line{OK: ok, Text: fmt.Sprintf(f, a...)}) }
	tmp, err := os.MkdirTemp("", "middleware-storage-test-")
	if err != nil {
		say(false, "%v", err)
		return lines
	}
	defer os.RemoveAll(tmp)
	tag := make([]byte, 6)
	_, _ = rand.Read(tag)
	name := "middleware-test-" + hex.EncodeToString(tag)
	body := []byte("middleware storage test " + hex.EncodeToString(tag) + "\n")
	src := filepath.Join(tmp, "src")
	if err := os.WriteFile(src, body, 0o600); err != nil {
		say(false, "%v", err)
		return lines
	}
	const dir = "middleware-test"
	start := time.Now()
	if err := b.Put(ctx, dir, name, src); err != nil {
		say(false, "cannot write: %v", err)
		return lines
	}
	say(true, "wrote a test file (%s)", time.Since(start).Round(time.Millisecond))
	defer func() { _ = b.Delete(context.WithoutCancel(ctx), dir, name) }()
	list, err := b.List(ctx, dir)
	found := false
	for _, e := range list {
		found = found || (e.Name == name && (e.Size == int64(len(body)) || e.Size < 0))
	}
	switch {
	case err != nil:
		say(false, "cannot list the folder: %v", err)
		return lines
	case !found:
		say(false, "the file written is not in the folder's listing, or not whole")
		return lines
	}
	say(true, "listed it")
	dst := filepath.Join(tmp, "dst")
	if err := b.Get(ctx, dir, name, dst); err != nil {
		say(false, "cannot read it back: %v", err)
		return lines
	}
	got, _ := os.ReadFile(dst)
	if string(got) != string(body) {
		say(false, "read back %d bytes that are not the ones written", len(got))
		return lines
	}
	say(true, "read it back, byte for byte")
	if err := b.Delete(ctx, dir, name); err != nil {
		say(false, "cannot delete: %v", err)
		return lines
	}
	if list, err := b.List(ctx, dir); err == nil {
		for _, e := range list {
			if e.Name == name {
				say(false, "deleted, and still listed")
				return lines
			}
		}
	}
	say(true, "deleted it")
	return lines
}

// Failed reports whether a test line failed.
func Failed(lines []Line) bool {
	for _, l := range lines {
		if !l.OK {
			return true
		}
	}
	return len(lines) == 0
}
