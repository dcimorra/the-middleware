package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func lookPath(name string) (string, error) { return exec.LookPath(name) }

// sshBackend is SFTP, SCP and rsync: the machine's OpenSSH and rsync,
// with the destination's own key and known hosts, never the house user's
// ~/.ssh (its config, its agent, its keys): -F /dev/null and
// IdentitiesOnly, so what works in the test works at 03:00 from systemd.
//
// The host's key is learnt on the first connection (accept-new) and
// required to be the same afterwards: a box that changes keys is a
// question for the operator, not a copy sent to whoever answers.
type sshBackend struct {
	d   Destination
	env Env
}

// sshOptions are what every ssh, sftp, scp and rsync -e is given.
func (s *sshBackend) sshOptions() []string {
	return []string{
		"-F", "/dev/null",
		"-o", "BatchMode=yes",
		"-o", "IdentitiesOnly=yes",
		"-o", "IdentityFile=" + s.env.Key,
		"-o", "UserKnownHostsFile=" + s.env.KnownHosts,
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "ConnectTimeout=20",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=4",
		"-o", "LogLevel=ERROR",
		"-o", "Port=" + strconv.Itoa(s.d.PortOrDefault()),
	}
}

func (s *sshBackend) target() string {
	h := s.d.Host
	if strings.Contains(h, ":") && !strings.HasPrefix(h, "[") {
		h = "[" + h + "]"
	}
	return s.d.User + "@" + h
}

// run runs a program to its end and gives back what it printed.
//
// Its output goes to buffers, which AGENTS.md warns about for supervised
// processes: those live for days and a grandchild can keep the pipe. These
// are one command each, bounded by ctx, and WaitDelay closes the pipes
// a lingering ssh multiplexer would hold, so Wait always returns.
func (s *sshBackend) run(ctx context.Context, stdin string, name string, args ...string) (string, error) {
	bin, err := s.env.Bin(name)
	if err != nil {
		return "", fmt.Errorf("%s is not installed on this machine (Settings → Requirements installs it)", name)
	}
	if s.env.Key == "" || !fileExists(s.env.Key) {
		return "", errors.New("this destination has no SSH key yet: save it again to make one")
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	cmd.WaitDelay = 5 * time.Second
	// A clean environment but for what finding programs needs: no
	// SSH_AUTH_SOCK, whose keys the operator's session would add.
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + filepath.Dir(s.env.KnownHosts), "LC_ALL=C"}
	err = cmd.Run()
	if err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = strings.TrimSpace(out.String())
		}
		if ctx.Err() != nil {
			return out.String(), fmt.Errorf("%s: %w", name, ctx.Err())
		}
		return out.String(), fmt.Errorf("%s: %v: %s", name, err, lastLines(msg, 3))
	}
	return out.String(), nil
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " | ")
}

func fileExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}

// missing says the error was the folder not being there.
func missing(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "no such file") || strings.Contains(s, "not found") || strings.Contains(s, "does not exist")
}

func (s *sshBackend) remote(dir, name string) string {
	return path.Join(join(s.d.Path, dir), name)
}

// sftp runs a batch of sftp commands. A line that begins with "-" may
// fail without failing the batch.
func (s *sshBackend) sftp(ctx context.Context, batch ...string) (string, error) {
	args := append(s.sshOptions(), "-q", "-b", "-", s.target())
	out, err := s.run(ctx, strings.Join(batch, "\n")+"\n", "sftp", args...)
	// sftp echoes every batch line as "sftp> …": what the house reads is
	// what came between them.
	var keep []string
	for _, l := range strings.Split(out, "\n") {
		if !strings.HasPrefix(l, "sftp>") {
			keep = append(keep, l)
		}
	}
	return strings.Join(keep, "\n"), err
}

// ssh runs one command on the other side's shell (scp's mkdir, ls, rm).
func (s *sshBackend) ssh(ctx context.Context, command string) (string, error) {
	args := append(s.sshOptions(), s.target(), command)
	return s.run(ctx, "", "ssh", args...)
}

func q(s string) string { return `"` + s + `"` }

// sq quotes for a POSIX shell.
func sq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// mkdirs are the folders from the top of base down to dir, each one
// level deeper, for protocols that make one at a time: the destination's
// own folder may not be there yet either, and the first copy makes it.
// Making one that is there fails, and the callers take that as done.
func mkdirs(base, dir string) []string {
	full := join(base, dir)
	var out []string
	cur := ""
	if strings.HasPrefix(full, "/") {
		cur = "/"
	}
	for _, p := range strings.Split(full, "/") {
		if p == "" {
			continue
		}
		cur = path.Join(cur, p)
		out = append(out, cur)
	}
	return out
}

func (s *sshBackend) Put(ctx context.Context, dir, name, src string) error {
	if err := checkArgs(dir, name); err != nil {
		return err
	}
	final := s.remote(dir, name)
	part := path.Join(path.Dir(final), "."+name+".part")
	switch s.d.Protocol {
	case SFTP:
		var batch []string
		for _, d := range mkdirs(s.d.Path, dir) {
			batch = append(batch, "-mkdir "+q(d))
		}
		batch = append(batch, "put "+q(src)+" "+q(part), "-rm "+q(final), "rename "+q(part)+" "+q(final))
		_, err := s.sftp(ctx, batch...)
		return err
	case SCP:
		if dir != "" {
			if _, err := s.ssh(ctx, "mkdir -p "+sq(join(s.d.Path, dir))); err != nil {
				return err
			}
		}
		args := append(s.sshOptions(), "-q", "-p", src, s.target()+":"+part)
		if _, err := s.run(ctx, "", "scp", args...); err != nil {
			return err
		}
		_, err := s.ssh(ctx, "mv -f "+sq(part)+" "+sq(final))
		return err
	case Rsync:
		// rsync makes only the last folder of a target: the folders
		// down to the file are sent first as an empty tree, from the
		// top of the destination's path, which works where no shell does
		// (a storage box's rsync). With no -t or -p, folders already
		// there are left as they are.
		full := join(s.d.Path, dir)
		if full != "" && full != "/" {
			tree, err := os.MkdirTemp("", "middleware-rsync-")
			if err != nil {
				return err
			}
			defer os.RemoveAll(tree)
			if err := os.MkdirAll(filepath.Join(tree, filepath.FromSlash(strings.TrimPrefix(full, "/"))), 0o700); err != nil {
				return err
			}
			top := ""
			if strings.HasPrefix(full, "/") {
				top = "/"
			}
			if _, err := s.rsync(ctx, "-r", tree+"/", s.target()+":"+top); err != nil {
				return err
			}
		}
		// rsync writes beside the file and renames it once whole.
		_, err := s.rsync(ctx, "-t", src, s.rsyncTarget(final, false))
		return err
	}
	return fmt.Errorf("%w: protocol %q", ErrInvalid, s.d.Protocol)
}

func (s *sshBackend) Get(ctx context.Context, dir, name, dst string) error {
	if err := checkArgs(dir, name); err != nil {
		return err
	}
	src := s.remote(dir, name)
	switch s.d.Protocol {
	case SFTP:
		_, err := s.sftp(ctx, "get "+q(src)+" "+q(dst))
		return err
	case SCP:
		args := append(s.sshOptions(), "-q", s.target()+":"+src, dst)
		_, err := s.run(ctx, "", "scp", args...)
		return err
	default:
		_, err := s.rsync(ctx, s.rsyncTarget(src, false), dst)
		return err
	}
}

func (s *sshBackend) List(ctx context.Context, dir string) ([]Entry, error) {
	if err := checkArgs(dir, ""); err != nil {
		return nil, err
	}
	p := join(s.d.Path, dir)
	var out string
	var err error
	switch s.d.Protocol {
	case SFTP:
		if p == "" {
			p = "."
		}
		out, err = s.sftp(ctx, "ls -ln "+q(p))
	case SCP:
		if p == "" {
			p = "."
		}
		out, err = s.ssh(ctx, "ls -ln "+sq(p))
	default:
		out, err = s.rsync(ctx, "--list-only", s.rsyncTarget(p, true))
		if err == nil {
			return sortEntries(parseRsyncList(out)), nil
		}
	}
	if err != nil {
		if missing(err) {
			return []Entry{}, nil
		}
		return nil, err
	}
	return sortEntries(parseLsLong(out)), nil
}

func (s *sshBackend) Delete(ctx context.Context, dir, name string) error {
	if err := checkArgs(dir, name); err != nil {
		return err
	}
	p := s.remote(dir, name)
	switch s.d.Protocol {
	case SFTP:
		_, err := s.sftp(ctx, "-rm "+q(p))
		return err
	case SCP:
		_, err := s.ssh(ctx, "rm -f "+sq(p))
		return err
	default:
		// rsync deletes what a folder sent does not have: an empty one,
		// with every other file kept out of it by the filter.
		empty, err := os.MkdirTemp("", "middleware-rsync-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(empty)
		_, err = s.rsync(ctx, "-r", "--delete", "--include=/"+name, "--exclude=*", empty+"/", s.rsyncTarget(join(s.d.Path, dir), true))
		return err
	}
}

// rsync runs rsync over ssh, with arguments protected from the other
// side's shell (-s): a folder with a space is one folder.
func (s *sshBackend) rsync(ctx context.Context, args ...string) (string, error) {
	sshBin, err := s.env.Bin("ssh")
	if err != nil {
		return "", errors.New("ssh is not installed on this machine (Settings → Requirements installs it)")
	}
	e := []string{sshBin}
	for _, o := range s.sshOptions() {
		e = append(e, sq(o))
	}
	all := append([]string{"-s", "--timeout=120", "-e", strings.Join(e, " ")}, args...)
	return s.run(ctx, "", "rsync", all...)
}

// rsyncTarget is user@host:path; a folder ends in a slash so rsync reads
// its contents, and "" is the account's own folder.
func (s *sshBackend) rsyncTarget(p string, folder bool) string {
	if folder && p != "" && !strings.HasSuffix(p, "/") {
		p += "/"
	}
	return s.target() + ":" + p
}

// parseLsLong reads `ls -ln` as sftp and a shell print it:
// -rw-r--r--    1 1000  1000   1234 Dec  1 08:00 name
func parseLsLong(out string) []Entry {
	var es []Entry
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) < 9 || !strings.HasPrefix(f[0], "-") {
			continue // folders, links, "total N"
		}
		size, err := strconv.ParseInt(f[4], 10, 64)
		if err != nil {
			continue
		}
		name := nthField(l, 8)
		if name == "" || strings.Contains(name, "/") {
			name = path.Base(name)
		}
		es = append(es, Entry{Name: name, Size: size})
	}
	return es
}

// parseRsyncList reads `rsync --list-only`:
// -rw-r--r--          1,234 2026/12/01 08:00:00 name
func parseRsyncList(out string) []Entry {
	var es []Entry
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) < 5 || !strings.HasPrefix(f[0], "-") {
			continue
		}
		size, err := strconv.ParseInt(strings.NewReplacer(",", "", ".", "").Replace(f[1]), 10, 64)
		if err != nil {
			continue
		}
		at, _ := time.Parse("2006/01/02 15:04:05", f[2]+" "+f[3])
		es = append(es, Entry{Name: nthField(l, 4), Size: size, MTime: at})
	}
	return es
}

// nthField is the rest of the line from its nth field (0-based) on, so a
// name with spaces stays whole.
func nthField(l string, n int) string {
	l = strings.TrimLeft(l, " \t")
	for i := 0; i < n; i++ {
		j := strings.IndexAny(l, " \t")
		if j < 0 {
			return ""
		}
		l = strings.TrimLeft(l[j:], " \t")
	}
	return strings.TrimRight(l, "\r")
}
