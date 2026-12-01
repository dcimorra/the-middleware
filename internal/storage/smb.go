package storage

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// smbBackend is a Windows or Samba share (SMB 2 and 3), through the
// machine's smbclient: the protocol's signing and encryption are not
// something to write again by hand. The credentials reach it in a file
// of the house's (-A), never on its command line, which every user of
// the machine can read in /proc.
type smbBackend struct {
	d   Destination
	env Env
}

func (s *smbBackend) run(ctx context.Context, commands ...string) (string, error) {
	bin, err := s.env.Bin("smbclient")
	if err != nil {
		return "", fmt.Errorf("smbclient is not installed on this machine (Settings → Requirements installs it)")
	}
	tmp := s.env.Temp
	if tmp == "" {
		tmp = os.TempDir()
	}
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return "", err
	}
	auth, err := os.CreateTemp(tmp, "smb-auth-")
	if err != nil {
		return "", err
	}
	defer os.Remove(auth.Name())
	fmt.Fprintf(auth, "username = %s\npassword = %s\n", s.d.User, s.d.Password)
	if s.d.Domain != "" {
		fmt.Fprintf(auth, "domain = %s\n", s.d.Domain)
	}
	if err := auth.Close(); err != nil {
		return "", err
	}
	share := "//" + strings.Trim(s.d.Host, "[]") + "/" + s.d.Share
	args := []string{share, "-A", auth.Name(), "-p", strconv.Itoa(s.d.PortOrDefault()), "-m", "SMB3", "-t", "120", "-c", strings.Join(commands, "; ")}
	cmd := exec.CommandContext(ctx, bin, args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.WaitDelay = 5 * time.Second
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + tmp, "LC_ALL=C"}
	err = cmd.Run()
	text := out.String()
	// smbclient goes on after a command fails and may still end with 0:
	// an NT_STATUS in what it said is the failure.
	if err == nil {
		if i := strings.Index(text, "NT_STATUS_"); i >= 0 {
			err = fmt.Errorf("%s", strings.Fields(text[i:])[0])
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return text, fmt.Errorf("smbclient: %w", ctx.Err())
		}
		if strings.Contains(text, "NT_STATUS_LOGON_FAILURE") {
			return text, fmt.Errorf("smbclient: the server refused the user or the password")
		}
		return text, fmt.Errorf("smbclient: %v: %s", err, lastLines(text, 3))
	}
	return text, nil
}

func (s *smbBackend) remote(dir, name string) string {
	return path.Join(join(strings.TrimPrefix(s.d.Path, "/"), dir), name)
}

func (s *smbBackend) Put(ctx context.Context, dir, name, src string) error {
	if err := checkArgs(dir, name); err != nil {
		return err
	}
	// One folder at a time, each in a run of its own: smbclient's mkdir
	// of a folder that is there fails, and that is not a failure here.
	for _, d := range mkdirs(strings.TrimPrefix(s.d.Path, "/"), dir) {
		if _, err := s.run(ctx, "mkdir "+q(d)); err != nil && !strings.Contains(err.Error(), "COLLISION") {
			return err
		}
	}
	final := s.remote(dir, name)
	part := path.Join(path.Dir(final), "."+name+".part")
	if _, err := s.run(ctx, "put "+q(src)+" "+q(part)); err != nil {
		return err
	}
	_, _ = s.run(ctx, "del "+q(final))
	_, err := s.run(ctx, "rename "+q(part)+" "+q(final))
	return err
}

func (s *smbBackend) Get(ctx context.Context, dir, name, dst string) error {
	if err := checkArgs(dir, name); err != nil {
		return err
	}
	_, err := s.run(ctx, "get "+q(s.remote(dir, name))+" "+q(dst))
	return err
}

func (s *smbBackend) List(ctx context.Context, dir string) ([]Entry, error) {
	if err := checkArgs(dir, ""); err != nil {
		return nil, err
	}
	p := join(strings.TrimPrefix(s.d.Path, "/"), dir)
	pattern := "*"
	if p != "" {
		pattern = p + "/*"
	}
	out, err := s.run(ctx, "ls "+q(pattern))
	if err != nil {
		if strings.Contains(err.Error(), "NO_SUCH_FILE") || strings.Contains(err.Error(), "NOT_FOUND") {
			return []Entry{}, nil
		}
		return nil, err
	}
	return sortEntries(parseSmbList(out)), nil
}

// parseSmbList reads smbclient's ls:
//
//	copy.sql.gz                         A     1234  Tue Dec  1 08:00:00 2026
//	folder                              D        0  Tue Dec  1 08:00:00 2026
func parseSmbList(out string) []Entry {
	var es []Entry
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) < 7 {
			continue
		}
		// From the end: year, time, day, month, weekday, size, attributes.
		n := len(f)
		size, err := strconv.ParseInt(f[n-6], 10, 64)
		if err != nil {
			continue
		}
		attrs := f[n-7]
		if strings.Contains(attrs, "D") || !isAttrs(attrs) {
			continue
		}
		// The name is what comes before the attributes, spaces and all.
		trim := strings.TrimLeft(l, " \t")
		i := strings.LastIndex(trim, " "+attrs+" ")
		if i <= 0 {
			continue
		}
		name := strings.TrimSpace(trim[:i])
		if name == "." || name == ".." || name == "" {
			continue
		}
		at, _ := time.Parse("Mon Jan _2 15:04:05 2006", strings.Join(f[n-5:], " "))
		es = append(es, Entry{Name: filepath.Base(name), Size: size, MTime: at})
	}
	return es
}

func isAttrs(s string) bool {
	for _, c := range s {
		if !strings.ContainsRune("ADHSRNI", c) {
			return false
		}
	}
	return true
}

func (s *smbBackend) Delete(ctx context.Context, dir, name string) error {
	if err := checkArgs(dir, name); err != nil {
		return err
	}
	_, err := s.run(ctx, "del "+q(s.remote(dir, name)))
	if err != nil && (strings.Contains(err.Error(), "NO_SUCH_FILE") || strings.Contains(err.Error(), "NOT_FOUND")) {
		return nil
	}
	return err
}
