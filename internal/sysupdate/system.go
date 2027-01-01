package sysupdate

import (
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/dcimorra/the-middleware/internal/fsx"
)

// The system's side: what only root may do about the machine's packages.
// It is `middleware sysupdate check|upgrade`, which the helper starts as
// root in a unit of its own (the helper's sysupdate.run) with nothing of
// it chosen by the caller but three booleans; it prints a Report as JSON
// and the house reads it. apt only: on another package manager it says
// so and does nothing.

// NeedrestartConf is the house's drop-in for needrestart, by its path
// under the machine's root. needrestart runs after every apt run and
// restarts the services whose processes still map a library the run
// replaced. The sites are processes of middleware.service (they live in
// its cgroup), so a site started before a libc or openssl update marked
// the supervisor; KillMode=process keeps the sites alive across that
// restart, so they stayed marked and every later apt step of the same
// run restarted it again: five times in a minute on one node, cutting
// the tasks and the backups under way. Restarting the supervisor never
// refreshes a site's libraries anyway; the house restarts its own units
// when it chooses to. The pattern covers every unit of the house (the
// helper, the maintenance's and this package's transient units).
const NeedrestartConf = "etc/needrestart/conf.d/50-middleware.conf"

// NeedrestartGuard is that drop-in's content.
const NeedrestartGuard = `# Written by middleware; it rewrites this file when it differs.
# needrestart never restarts the house's units: the sites are processes of
# middleware.service, a restart of it does not refresh their libraries
# (they outlive it, KillMode=process) and every apt step restarted it again.
$nrconf{override_rc}{qr(^middleware)} = 0;
`

// PeriodicConf is the drop-in that stops the distribution's own daily
// unattended upgrades while the house installs them; after the
// distribution's 20auto-upgrades, so it wins. Only that switch: the
// package lists are still refreshed as before.
const PeriodicConf = "etc/apt/apt.conf.d/52middleware-unattended"

// PeriodicGuard is its content.
const PeriodicGuard = `// Written by middleware: the house installs the system's updates on its
// own schedule (Sistema → Actualizaciones), so the distribution's daily
// run stays off. Switch "Managed by the house" off and this file goes.
APT::Periodic::Unattended-Upgrade "0";
`

// OriginOption is what the house puts on its own apt command line, so the
// history tells its runs from the others'.
const OriginOption = "Middleware::Origin=house"

// Package is one package in a list: pending, or what a run did.
type Package struct {
	Name     string `json:"name"`
	From     string `json:"from,omitempty"`
	To       string `json:"to,omitempty"`
	Security bool   `json:"security,omitempty"`
}

// Entry is one run of apt or dpkg, from the machine's history.
type Entry struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end,omitzero"`
	// Origin is who ran it: "house", "unattended" (the distribution's
	// automatic upgrades) or "operator" (anything else, by hand).
	Origin      string    `json:"origin"`
	Command     string    `json:"command,omitempty"`
	RequestedBy string    `json:"requested_by,omitempty"`
	Upgraded    []Package `json:"upgraded,omitempty"`
	Installed   []Package `json:"installed,omitempty"`
	Removed     []Package `json:"removed,omitempty"`
	Error       string    `json:"error,omitempty"`
}

// Status is the machine's packages as root sees them.
type Status struct {
	Checked time.Time `json:"checked"`
	// Root is whether it ran as root; by hand as another user the lists
	// are not refreshed and the history may not be readable.
	Root      bool   `json:"root"`
	Supported bool   `json:"supported"`
	Reason    string `json:"reason,omitempty"`
	Distro    string `json:"distro,omitempty"`
	Kernel    string `json:"kernel,omitempty"`
	// KernelNewest is the newest kernel installed in /boot; a different
	// one than Kernel waits for a reboot.
	KernelNewest string `json:"kernel_newest,omitempty"`
	// Pending is what an upgrade would install now, security first.
	Pending      []Package `json:"pending"`
	RefreshError string    `json:"refresh_error,omitempty"`
	// RebootRequired is the distribution's flag file; RebootPackages are
	// the packages that asked for it, RebootSince when it was raised.
	RebootRequired  bool      `json:"reboot_required"`
	RebootPackages  []string  `json:"reboot_packages,omitempty"`
	RebootSince     time.Time `json:"reboot_since,omitzero"`
	RebootScheduled time.Time `json:"reboot_scheduled,omitzero"`
	// Booted is when the machine started; Boots every start the journal
	// remembers, newest first.
	Booted time.Time   `json:"booted,omitzero"`
	Boots  []time.Time `json:"boots,omitempty"`
	// History is the machine's apt runs, newest first.
	History []Entry `json:"history"`
	// Unattended is whether the distribution's daily upgrades are on;
	// UnattendedInstalled whether the package is there at all.
	Unattended          bool `json:"unattended"`
	UnattendedInstalled bool `json:"unattended_installed"`
	// Managed is whether the house's drop-in that stops them is there.
	Managed bool `json:"managed"`
	// Needrestart is whether needrestart is installed; Guarded whether it
	// is told to leave the house's units alone.
	Needrestart bool `json:"needrestart"`
	Guarded     bool `json:"guarded"`
	// Guards are what this run wrote or removed of the two drop-ins.
	Guards []string `json:"guards,omitempty"`
}

// Report is what `middleware sysupdate` prints.
type Report struct {
	Action   string    `json:"action"` // check or upgrade
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished"`
	// OK is an upgrade that ended well; Error why not.
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
	// Output is the end of what apt printed.
	Output string `json:"output,omitempty"`
	Status Status `json:"status"`
}

// SystemOptions are what the system's side may be told.
type SystemOptions struct {
	// Managed writes the drop-in that stops the distribution's daily
	// upgrades; false removes it.
	Managed bool
	// Security installs only the security updates (unattended-upgrade,
	// with the distribution's own list of origins).
	Security bool
	// Base is "/" but in tests.
	Base string
	Now  func() time.Time
	// Run runs a command with extra environment and returns its output;
	// nil runs it for real.
	Run func(ctx context.Context, env []string, name string, args ...string) (string, error)
	// Kernel is the running kernel; nil asks uname.
	Kernel func() string
	// IsRoot says whether this runs as root, which refreshing the lists
	// needs; nil asks the process.
	IsRoot func() bool
}

// HistoryDays is how far back the history is read.
const HistoryDays = 90

// HistoryMax is the most entries kept.
const HistoryMax = 300

var errMissing = errors.New("not installed")

func runReal(ctx context.Context, env []string, name string, args ...string) (string, error) {
	bin, err := exec.LookPath(name)
	if err != nil {
		return "", errMissing
	}
	c, cancel := context.WithTimeout(ctx, 90*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(c, bin, args...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = nil
	b, err := cmd.CombinedOutput()
	return string(b), err
}

// aptEnv is a run nobody watches: apt asks nothing, needrestart restarts
// what it marks by itself (the house's units are out of its reach by the
// drop-in), and the changelogs are not paged.
var aptEnv = []string{"DEBIAN_FRONTEND=noninteractive", "NEEDRESTART_MODE=a", "APT_LISTCHANGES_FRONTEND=none"}

func (o *SystemOptions) fill() {
	if o.Base == "" {
		o.Base = "/"
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Run == nil {
		o.Run = runReal
	}
	if o.IsRoot == nil {
		o.IsRoot = func() bool { return os.Geteuid() == 0 }
	}
	if o.Kernel == nil {
		o.Kernel = func() string {
			b, err := exec.Command("uname", "-r").Output()
			if err != nil {
				return ""
			}
			return strings.TrimSpace(string(b))
		}
	}
}

func (o *SystemOptions) at(p string) string { return filepath.Join(o.Base, p) }

// Check refreshes the package lists and says what is pending, what ran,
// when the machine started and whether it waits for a reboot.
func Check(ctx context.Context, o SystemOptions) Report {
	o.fill()
	r := Report{Action: "check", Started: o.Now()}
	r.Status = status(ctx, &o, true)
	r.OK = r.Status.Supported && r.Status.RefreshError == ""
	if !r.Status.Supported {
		r.Error = r.Status.Reason
	}
	r.Finished = o.Now()
	return r
}

// Upgrade installs the pending updates (or only the security ones) and
// says what the machine is like after.
func Upgrade(ctx context.Context, o SystemOptions) Report {
	o.fill()
	r := Report{Action: "upgrade", Started: o.Now()}
	guards := ensureGuards(&o)
	if !fileExists(o.at("usr/bin/apt-get")) && !onPath(o, "apt-get") {
		r.Error = "this machine has no apt: the house installs the system's updates only on Debian and Ubuntu"
		r.Status = status(ctx, &o, false)
		r.Finished = o.Now()
		return r
	}
	if _, err := o.Run(ctx, aptEnv, "apt-get", "update", "-q", "-o", "DPkg::Lock::Timeout=600"); err != nil && !errors.Is(err, errMissing) {
		// A mirror down is not a reason to install nothing: the lists
		// from the last refresh are still good.
		r.Output = "apt-get update: " + err.Error() + "\n"
	}
	var out string
	var err error
	if o.Security {
		out, err = o.Run(ctx, aptEnv, "unattended-upgrade", "-v")
		if errors.Is(err, errMissing) {
			err = errors.New("unattended-upgrades is not installed, and it is what tells the security updates apart: install everything instead, or apt-get install unattended-upgrades")
		}
	} else {
		out, err = o.Run(ctx, aptEnv, "apt-get", "-y", "-q", "--with-new-pkgs",
			"-o", "DPkg::Lock::Timeout=600",
			"-o", "Dpkg::Options::=--force-confdef", "-o", "Dpkg::Options::=--force-confold",
			"-o", OriginOption, "upgrade")
	}
	r.Output += tail(out, 80)
	if err != nil {
		r.Error = err.Error()
	} else {
		r.OK = true
	}
	r.Status = status(ctx, &o, false)
	r.Status.Guards = append(guards, r.Status.Guards...)
	r.Finished = o.Now()
	return r
}

func onPath(o SystemOptions, name string) bool {
	if o.Base != "/" {
		return false
	}
	_, err := exec.LookPath(name)
	return err == nil
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// status is the machine now; refresh asks apt for fresh lists first.
func status(ctx context.Context, o *SystemOptions, refresh bool) Status {
	s := Status{Checked: o.Now(), Root: o.IsRoot(), Pending: []Package{}, History: []Entry{}}
	s.Distro = distro(o.at("etc/os-release"))
	s.Kernel = o.Kernel()
	s.KernelNewest = newestKernel(o.at("boot"))
	s.Booted = bootTime(o.at("proc/stat"))
	if refresh {
		s.Guards = ensureGuards(o)
	}
	s.Needrestart = fileExists(o.at("etc/needrestart"))
	s.Guarded = readFile(o.at(NeedrestartConf)) == NeedrestartGuard
	s.Managed = readFile(o.at(PeriodicConf)) == PeriodicGuard
	s.UnattendedInstalled = fileExists(o.at("usr/bin/unattended-upgrade"))
	s.RebootRequired = fileExists(o.at("run/reboot-required")) || fileExists(o.at("var/run/reboot-required"))
	if s.RebootRequired {
		for _, p := range []string{"run/reboot-required", "var/run/reboot-required"} {
			if fi, err := os.Stat(o.at(p)); err == nil {
				s.RebootSince = fi.ModTime()
				break
			}
		}
		for _, p := range []string{"run/reboot-required.pkgs", "var/run/reboot-required.pkgs"} {
			if b := readFile(o.at(p)); b != "" {
				s.RebootPackages = uniqueLines(b)
				break
			}
		}
	}
	s.RebootScheduled = ScheduledReboot(o.Base)
	s.History = History(o.at("var/log/apt"), o.Now().AddDate(0, 0, -HistoryDays))
	if out, err := o.Run(ctx, nil, "journalctl", "--list-boots", "--no-pager", "-q"); err == nil {
		s.Boots = ParseBoots(out)
	}
	if !fileExists(o.at("usr/bin/apt-get")) && !onPath(*o, "apt-get") {
		s.Reason = "this machine has no apt: the house follows the system's updates only on Debian and Ubuntu"
		return s
	}
	s.Supported = true
	if out, err := o.Run(ctx, nil, "apt-config", "shell", "U", "APT::Periodic::Unattended-Upgrade"); err == nil {
		v := strings.Trim(strings.TrimPrefix(strings.TrimSpace(out), "U="), "'\"")
		s.Unattended = s.UnattendedInstalled && v != "" && v != "0"
	}
	if refresh && s.Root {
		if out, err := o.Run(ctx, aptEnv, "apt-get", "update", "-q", "-o", "DPkg::Lock::Timeout=600"); err != nil {
			s.RefreshError = strings.TrimSpace(err.Error() + ": " + lastLine(out))
		}
	}
	// The simulation of the upgrade the house would run: what apt list
	// --upgradable says, plus the new packages an upgrade brings along
	// (a new kernel is one), minus what phasing holds back.
	if out, err := o.Run(ctx, aptEnv, "apt-get", "-s", "-q", "--with-new-pkgs", "-o", "Debug::NoLocking=1", "upgrade"); err == nil {
		s.Pending = ParseSimulation(out)
	} else if s.RefreshError == "" {
		s.RefreshError = strings.TrimSpace(err.Error() + ": " + lastLine(out))
	}
	return s
}

// ensureGuards writes the needrestart drop-in where needrestart is
// installed, and writes or removes the one that stops the distribution's
// daily run. Both are fixed files with fixed contents: nothing of them
// comes from the caller but Managed.
func ensureGuards(o *SystemOptions) []string {
	var did []string
	if fileExists(o.at("etc/needrestart")) {
		p := o.at(NeedrestartConf)
		if readFile(p) != NeedrestartGuard {
			if err := writeFile(p, NeedrestartGuard); err != nil {
				did = append(did, "needrestart: "+err.Error())
			} else {
				did = append(did, "wrote "+p)
			}
		}
	}
	if fileExists(o.at("etc/apt/apt.conf.d")) {
		p := o.at(PeriodicConf)
		switch {
		case o.Managed && readFile(p) != PeriodicGuard:
			if err := writeFile(p, PeriodicGuard); err != nil {
				did = append(did, "unattended: "+err.Error())
			} else {
				did = append(did, "wrote "+p)
			}
		case !o.Managed && fileExists(p):
			if err := os.Remove(p); err != nil {
				did = append(did, "unattended: "+err.Error())
			} else {
				did = append(did, "removed "+p)
			}
		}
	}
	return did
}

func writeFile(p, content string) error {
	return fsx.WriteAtomic(p, []byte(content), 0o644)
}

func readFile(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return string(b)
}

func uniqueLines(s string) []string {
	seen := map[string]bool{}
	var out []string
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimSpace(l)
		if l != "" && !seen[l] {
			seen[l] = true
			out = append(out, l)
		}
	}
	return out
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

func tail(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func distro(path string) string {
	for _, l := range strings.Split(readFile(path), "\n") {
		if v, ok := strings.CutPrefix(l, "PRETTY_NAME="); ok {
			return strings.Trim(v, `"'`)
		}
	}
	return ""
}

func bootTime(path string) time.Time {
	for _, l := range strings.Split(readFile(path), "\n") {
		if v, ok := strings.CutPrefix(l, "btime "); ok {
			if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
				return time.Unix(n, 0)
			}
		}
	}
	return time.Time{}
}

// ScheduledReboot is a reboot shutdown -r +N left waiting, zero if none:
// systemd writes it in /run/systemd/shutdown/scheduled.
func ScheduledReboot(base string) time.Time {
	if base == "" {
		base = "/"
	}
	b := readFile(filepath.Join(base, "run/systemd/shutdown/scheduled"))
	var usec int64
	mode := ""
	for _, l := range strings.Split(b, "\n") {
		if v, ok := strings.CutPrefix(l, "USEC="); ok {
			usec, _ = strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		}
		if v, ok := strings.CutPrefix(l, "MODE="); ok {
			mode = strings.TrimSpace(v)
		}
	}
	if usec == 0 || (mode != "" && mode != "reboot") {
		return time.Time{}
	}
	return time.UnixMicro(usec)
}

var kernelFile = regexp.MustCompile(`^vmlinuz-(\d.*)$`)

func newestKernel(boot string) string {
	ents, _ := os.ReadDir(boot)
	var vs []string
	for _, e := range ents {
		if m := kernelFile.FindStringSubmatch(e.Name()); m != nil && !e.IsDir() {
			vs = append(vs, m[1])
		}
	}
	sort.Slice(vs, func(i, j int) bool { return versionLess(vs[i], vs[j]) })
	if len(vs) == 0 {
		return ""
	}
	return vs[len(vs)-1]
}

// versionLess compares kernel versions by their numbers: 6.8.0-100 is
// after 6.8.0-52, which a string comparison gets wrong.
func versionLess(a, b string) bool {
	na, nb := numbers(a), numbers(b)
	for i := 0; i < len(na) && i < len(nb); i++ {
		if na[i] != nb[i] {
			return na[i] < nb[i]
		}
	}
	if len(na) != len(nb) {
		return len(na) < len(nb)
	}
	return a < b
}

var digits = regexp.MustCompile(`\d+`)

func numbers(s string) []int {
	var out []int
	for _, d := range digits.FindAllString(s, -1) {
		n, _ := strconv.Atoi(d)
		out = append(out, n)
	}
	return out
}

// instLine is one package of apt-get -s upgrade:
//
//	Inst libssl3t64 [3.0.13-0ubuntu3.4] (3.0.13-0ubuntu3.5 Ubuntu:24.04/noble-updates, Ubuntu:24.04/noble-security [amd64])
//	Inst linux-image-6.8.0-52-generic (6.8.0-52.53 Ubuntu:24.04/noble-updates [amd64])
var instLine = regexp.MustCompile(`^Inst (\S+)(?: \[([^\]]+)\])? \((\S+) ([^\[]*?)(?: \[[^\]]*\])?\)`)

// ParseSimulation is the packages an `apt-get -s upgrade` would install,
// the security ones first.
func ParseSimulation(out string) []Package {
	list := []Package{}
	for _, l := range strings.Split(out, "\n") {
		m := instLine.FindStringSubmatch(strings.TrimSpace(l))
		if m == nil {
			continue
		}
		list = append(list, Package{Name: m[1], From: m[2], To: m[3], Security: strings.Contains(m[4], "-security")})
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].Security && !list[j].Security })
	return list
}

var bootDate = regexp.MustCompile(`\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}`)

// ParseBoots is the machine's starts from journalctl --list-boots,
// newest first. The first date of a line is its boot's first entry; the
// journal writes it in the machine's local time.
func ParseBoots(out string) []time.Time {
	var boots []time.Time
	for _, l := range strings.Split(out, "\n") {
		d := bootDate.FindString(l)
		if d == "" {
			continue
		}
		if t, err := time.ParseInLocation("2006-01-02 15:04:05", d, time.Local); err == nil {
			boots = append(boots, t)
		}
	}
	sort.Slice(boots, func(i, j int) bool { return boots[i].After(boots[j]) })
	if len(boots) > 30 {
		boots = boots[:30]
	}
	return boots
}

// History reads apt's history.log and its rotated copies (plain or
// gzipped), newest first, back to since.
func History(dir string, since time.Time) []Entry {
	ents, _ := os.ReadDir(dir)
	var files []string
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), "history.log") {
			files = append(files, filepath.Join(dir, e.Name()))
		}
	}
	out := []Entry{}
	for _, f := range files {
		fh, err := os.Open(f)
		if err != nil {
			continue
		}
		var r io.Reader = fh
		if strings.HasSuffix(f, ".gz") {
			gz, err := gzip.NewReader(fh)
			if err != nil {
				fh.Close()
				continue
			}
			r = gz
		}
		for _, e := range ParseHistory(r) {
			if !e.Start.Before(since) {
				out = append(out, e)
			}
		}
		fh.Close()
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Start.After(out[j].Start) })
	if len(out) > HistoryMax {
		out = out[:HistoryMax]
	}
	return out
}

// ParseHistory reads the blocks of one history.log:
//
//	Start-Date: 2026-12-30  06:03:50
//	Commandline: /usr/bin/unattended-upgrade
//	Upgrade: cryptsetup:amd64 (2:2.7.0-1ubuntu4.1, 2:2.7.0-1ubuntu4.2)
//	End-Date: 2026-12-30  06:04:00
func ParseHistory(r io.Reader) []Entry {
	var out []Entry
	var cur *Entry
	flush := func() {
		if cur != nil && !cur.Start.IsZero() {
			cur.Origin = origin(cur.Command)
			out = append(out, *cur)
		}
		cur = nil
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		key, val, ok := strings.Cut(line, ": ")
		if !ok {
			continue
		}
		switch key {
		case "Start-Date":
			flush()
			cur = &Entry{Start: histTime(val)}
		case "End-Date":
			if cur != nil {
				cur.End = histTime(val)
				flush()
			}
		case "Commandline":
			if cur != nil {
				cur.Command = val
			}
		case "Requested-By":
			if cur != nil {
				cur.RequestedBy = val
			}
		case "Error":
			if cur != nil {
				cur.Error = val
			}
		case "Upgrade":
			if cur != nil {
				cur.Upgraded = append(cur.Upgraded, histPackages(val, true)...)
			}
		case "Install", "Reinstall":
			if cur != nil {
				cur.Installed = append(cur.Installed, histPackages(val, false)...)
			}
		case "Remove", "Purge":
			if cur != nil {
				for _, p := range histPackages(val, false) {
					cur.Removed = append(cur.Removed, Package{Name: p.Name, From: p.To})
				}
			}
		}
	}
	flush()
	return out
}

func histTime(v string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04:05", strings.Join(strings.Fields(v), " "), time.Local)
	if err != nil {
		return time.Time{}
	}
	return t
}

var histPackage = regexp.MustCompile(`([^\s,()]+) \(([^)]*)\)`)

// histPackages reads "name:arch (v1, v2), name:arch (v, automatic)". With
// upgrade the two versions are from and to; otherwise the one is to.
func histPackages(v string, upgrade bool) []Package {
	var out []Package
	for _, m := range histPackage.FindAllStringSubmatch(v, -1) {
		name, _, _ := strings.Cut(m[1], ":")
		parts := strings.Split(m[2], ", ")
		p := Package{Name: name}
		if upgrade && len(parts) >= 2 {
			p.From, p.To = parts[0], parts[1]
		} else if parts[0] != "automatic" {
			p.To = parts[0]
		}
		out = append(out, p)
	}
	return out
}

func origin(cmd string) string {
	switch {
	case strings.Contains(cmd, OriginOption):
		return "house"
	case strings.Contains(cmd, "unattended-upgrade"):
		return "unattended"
	}
	return "operator"
}
