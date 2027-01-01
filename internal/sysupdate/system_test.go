package sysupdate

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// What Ubuntu 24.04 wrote on the morning the supervisor restarted five
// times, and an upgrade by hand with a new kernel.
const historyLog = `
Start-Date: 2026-12-30  06:03:50
Commandline: /usr/bin/unattended-upgrade
Upgrade: cryptsetup:amd64 (2:2.7.0-1ubuntu4.1, 2:2.7.0-1ubuntu4.2), libcryptsetup12:amd64 (2:2.7.0-1ubuntu4.1, 2:2.7.0-1ubuntu4.2)
End-Date: 2026-12-30  06:03:57

Start-Date: 2026-12-30  06:04:12
Commandline: /usr/bin/unattended-upgrade
Upgrade: sudo:amd64 (1.9.15p5-3ubuntu5.24.04.1, 1.9.15p5-3ubuntu5.24.04.2)
End-Date: 2026-12-30  06:04:16

Start-Date: 2026-12-31  10:00:00
Commandline: apt-get -y -q --with-new-pkgs -o Middleware::Origin=house upgrade
Install: linux-image-6.8.0-52-generic:amd64 (6.8.0-52.53, automatic)
Upgrade: curl:amd64 (8.5.0-2ubuntu10.5, 8.5.0-2ubuntu10.6)
End-Date: 2026-12-31  10:01:10

Start-Date: 2026-12-31  11:00:00
Commandline: apt remove nano
Requested-By: daniel (1000)
Remove: nano:amd64 (7.2-2build1)
Error: Sub-process /usr/bin/dpkg returned an error code (1)
End-Date: 2026-12-31  11:00:02
`

func TestTheHistoryIsReadWithWhoRanEachAndWhatChanged(t *testing.T) {
	h := ParseHistory(strings.NewReader(historyLog))
	if len(h) != 4 {
		t.Fatalf("%d entries: %+v", len(h), h)
	}
	first := h[0]
	if first.Origin != "unattended" || len(first.Upgraded) != 2 || first.Upgraded[0] != (Package{Name: "cryptsetup", From: "2:2.7.0-1ubuntu4.1", To: "2:2.7.0-1ubuntu4.2"}) {
		t.Fatalf("first: %+v", first)
	}
	if want := time.Date(2026, 12, 30, 6, 3, 50, 0, time.Local); !first.Start.Equal(want) || !first.End.Equal(want.Add(7*time.Second)) {
		t.Fatalf("times %v %v", first.Start, first.End)
	}
	house := h[2]
	if house.Origin != "house" || len(house.Installed) != 1 || house.Installed[0] != (Package{Name: "linux-image-6.8.0-52-generic", To: "6.8.0-52.53"}) || house.Upgraded[0].Name != "curl" {
		t.Fatalf("house: %+v", house)
	}
	by := h[3]
	if by.Origin != "operator" || by.RequestedBy != "daniel (1000)" || by.Removed[0] != (Package{Name: "nano", From: "7.2-2build1"}) || !strings.Contains(by.Error, "dpkg") {
		t.Fatalf("by hand: %+v", by)
	}
}

// The rotated copies are read too, gzipped or not, newest first, and
// nothing older than the window.
func TestTheHistoryReadsTheRotatedCopiesNewestFirst(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "history.log"), []byte("Start-Date: 2027-01-01  06:53:10\nCommandline: /usr/bin/unattended-upgrade\nUpgrade: libtirpc3t64:amd64 (1.3.4+ds-1.1build1, 1.3.4+ds-1.1ubuntu0.1)\nEnd-Date: 2027-01-01  06:53:22\n"), 0o644)
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	w.Write([]byte(historyLog))
	w.Close()
	os.WriteFile(filepath.Join(dir, "history.log.1.gz"), gz.Bytes(), 0o644)
	os.WriteFile(filepath.Join(dir, "term.log"), []byte("Start-Date: 2027-01-02  00:00:00\n"), 0o644)
	h := History(dir, time.Date(2026, 12, 31, 0, 0, 0, 0, time.Local))
	if len(h) != 3 || h[0].Upgraded[0].Name != "libtirpc3t64" || h[1].RequestedBy == "" || h[2].Origin != "house" {
		t.Fatalf("%+v", h)
	}
}

const simulation = `NOTE: This is only a simulation!
Reading package lists...
The following NEW packages will be installed:
  linux-image-6.8.0-52-generic
Inst libssl3t64 [3.0.13-0ubuntu3.4] (3.0.13-0ubuntu3.5 Ubuntu:24.04/noble-updates, Ubuntu:24.04/noble-security [amd64])
Inst linux-image-6.8.0-52-generic (6.8.0-52.53 Ubuntu:24.04/noble-updates [amd64])
Inst vim-common [2:9.1.0016-1ubuntu7.5] (2:9.1.0016-1ubuntu7.6 Ubuntu:24.04/noble-updates [all]) []
Conf libssl3t64 (3.0.13-0ubuntu3.5 Ubuntu:24.04/noble-updates, Ubuntu:24.04/noble-security [amd64])
`

func TestThePendingUpdatesComeFromTheSimulationSecurityFirst(t *testing.T) {
	p := ParseSimulation(simulation)
	want := []Package{
		{Name: "libssl3t64", From: "3.0.13-0ubuntu3.4", To: "3.0.13-0ubuntu3.5", Security: true},
		{Name: "linux-image-6.8.0-52-generic", To: "6.8.0-52.53"},
		{Name: "vim-common", From: "2:9.1.0016-1ubuntu7.5", To: "2:9.1.0016-1ubuntu7.6"},
	}
	if len(p) != len(want) {
		t.Fatalf("%+v", p)
	}
	for i := range want {
		if p[i] != want[i] {
			t.Errorf("%d: %+v, want %+v", i, p[i], want[i])
		}
	}
}

func TestTheBootsComeFromTheJournalNewestFirst(t *testing.T) {
	out := `IDX BOOT ID                          FIRST ENTRY                 LAST ENTRY
 -2 0b5b1c3e2a2d4ce4a8c1b9cb9e1a2f11 Tue 2026-12-01 09:10:11 UTC Mon 2026-12-15 08:00:00 UTC
 -1 1c6b1c3e2a2d4ce4a8c1b9cb9e1a2f12 Mon 2026-12-15 08:01:02 UTC Wed 2026-12-24 06:32:00 UTC
  0 2d7b1c3e2a2d4ce4a8c1b9cb9e1a2f13 Wed 2026-12-24 06:33:40 UTC Fri 2027-01-01 07:00:00 UTC
`
	b := ParseBoots(out)
	if len(b) != 3 || b[0].Format("2006-01-02 15:04:05") != "2026-12-24 06:33:40" || b[2].Format("2006-01-02") != "2026-12-01" {
		t.Fatalf("%v", b)
	}
}

func TestKernelsCompareByTheirNumbers(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"vmlinuz-6.8.0-52-generic", "vmlinuz-6.8.0-100-generic", "vmlinuz-6.8.0-9-generic", "vmlinuz", "config-6.8.0-200-generic"} {
		os.WriteFile(filepath.Join(dir, n), nil, 0o644)
	}
	if got := newestKernel(dir); got != "6.8.0-100-generic" {
		t.Fatalf("%q", got)
	}
}

// fakeMachine is a machine under a temporary root: apt there, needrestart
// installed, the distribution's daily run on.
func fakeMachine(t *testing.T) (string, *[]string, func(ctx context.Context, env []string, name string, args ...string) (string, error)) {
	t.Helper()
	base := t.TempDir()
	for _, d := range []string{"usr/bin", "etc/needrestart/conf.d", "etc/apt/apt.conf.d", "var/log/apt", "boot", "proc", "run"} {
		os.MkdirAll(filepath.Join(base, d), 0o755)
	}
	for _, f := range []string{"usr/bin/apt-get", "usr/bin/unattended-upgrade"} {
		os.WriteFile(filepath.Join(base, f), nil, 0o755)
	}
	os.WriteFile(filepath.Join(base, "etc/os-release"), []byte("NAME=\"Ubuntu\"\nPRETTY_NAME=\"Ubuntu 24.04.5 LTS\"\n"), 0o644)
	os.WriteFile(filepath.Join(base, "proc/stat"), []byte("cpu 1 2 3\nbtime 1735012420\n"), 0o644)
	os.WriteFile(filepath.Join(base, "var/log/apt/history.log"), []byte(historyLog), 0o644)
	var calls []string
	run := func(_ context.Context, env []string, name string, args ...string) (string, error) {
		line := strings.TrimSpace(strings.Join(env, " ") + " " + name + " " + strings.Join(args, " "))
		calls = append(calls, line)
		switch {
		case name == "apt-config":
			if _, err := os.Stat(filepath.Join(base, PeriodicConf)); err == nil {
				return "U='0'\n", nil
			}
			return "U='1'\n", nil
		case name == "apt-get" && args[0] == "-s":
			return simulation, nil
		case name == "journalctl":
			return "", errors.New("no journal")
		}
		return "ok\n", nil
	}
	return base, &calls, run
}

// A check refreshes the lists, lists what an upgrade would install,
// reads who ran what, and keeps needrestart off the house's units
// whatever the setting; the daily run stays the distribution's until the
// house is handed the updates.
func TestACheckSeesTheMachineAndKeepsNeedrestartOffTheHouse(t *testing.T) {
	base, calls, run := fakeMachine(t)
	os.WriteFile(filepath.Join(base, "run/reboot-required"), nil, 0o644)
	os.WriteFile(filepath.Join(base, "run/reboot-required.pkgs"), []byte("linux-image-6.8.0-52-generic\nlibc6\nlibc6\n"), 0o644)
	os.MkdirAll(filepath.Join(base, "run/systemd/shutdown"), 0o755)
	os.WriteFile(filepath.Join(base, "run/systemd/shutdown/scheduled"), []byte("USEC=1735714800000000\nWARN_WALL=1\nMODE=reboot\n"), 0o644)
	now := time.Date(2027, 1, 1, 8, 0, 0, 0, time.Local)
	r := Check(context.Background(), SystemOptions{Base: base, Run: run, Now: func() time.Time { return now }, Kernel: func() string { return "6.8.0-51-generic" }, IsRoot: yes})
	s := r.Status
	if !s.Supported || s.Distro != "Ubuntu 24.04.5 LTS" || s.Kernel != "6.8.0-51-generic" || len(s.Pending) != 3 || !s.Pending[0].Security {
		t.Fatalf("%+v", s)
	}
	if !s.RebootRequired || strings.Join(s.RebootPackages, ",") != "linux-image-6.8.0-52-generic,libc6" || s.RebootScheduled.Unix() != 1735714800 || s.Booted.Unix() != 1735012420 {
		t.Fatalf("reboot: %+v", s)
	}
	if !s.Guarded || !s.Needrestart || s.Managed || !s.Unattended || len(s.History) != 4 {
		t.Fatalf("guards: %+v", s)
	}
	if b, _ := os.ReadFile(filepath.Join(base, NeedrestartConf)); string(b) != NeedrestartGuard {
		t.Fatalf("needrestart drop-in %q", b)
	}
	if _, err := os.Stat(filepath.Join(base, PeriodicConf)); err == nil {
		t.Fatal("a check not handed the updates stopped the distribution's daily run")
	}
	joined := strings.Join(*calls, "\n")
	for _, want := range []string{"apt-get update -q", "apt-get -s -q --with-new-pkgs -o Debug::NoLocking=1 upgrade"} {
		if !strings.Contains(joined, want) {
			t.Errorf("no %q in\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "apt-get -y") || strings.Contains(joined, "unattended-upgrade -v") {
		t.Errorf("a check installed something:\n%s", joined)
	}

	// Handed to the house: the daily run goes off; taken back, it is on again.
	r = Check(context.Background(), SystemOptions{Base: base, Run: run, Managed: true, Kernel: func() string { return "" }})
	if !r.Status.Managed || r.Status.Unattended {
		t.Fatalf("managed: %+v", r.Status)
	}
	r = Check(context.Background(), SystemOptions{Base: base, Run: run, Kernel: func() string { return "" }})
	if r.Status.Managed || !r.Status.Unattended {
		t.Fatalf("given back: %+v", r.Status)
	}
}

// An upgrade is apt's own, unattended, keeping configuration files, and
// tagged so the history says it was the house's; the security ones go
// through unattended-upgrade.
func TestAnUpgradeIsAptsOwnTaggedAsTheHouses(t *testing.T) {
	base, calls, run := fakeMachine(t)
	r := Upgrade(context.Background(), SystemOptions{Base: base, Run: run, Managed: true, Kernel: func() string { return "" }})
	if !r.OK || r.Error != "" {
		t.Fatalf("%+v", r)
	}
	joined := strings.Join(*calls, "\n")
	want := "DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=a APT_LISTCHANGES_FRONTEND=none apt-get -y -q --with-new-pkgs -o DPkg::Lock::Timeout=600 -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold -o Middleware::Origin=house upgrade"
	if !strings.Contains(joined, want) {
		t.Fatalf("no %q in\n%s", want, joined)
	}
	if !r.Status.Managed || !r.Status.Guarded {
		t.Fatalf("guards after: %+v", r.Status)
	}
	*calls = nil
	r = Upgrade(context.Background(), SystemOptions{Base: base, Run: run, Security: true, Kernel: func() string { return "" }})
	if !r.OK || !strings.Contains(strings.Join(*calls, "\n"), "unattended-upgrade -v") || strings.Contains(strings.Join(*calls, "\n"), "apt-get -y") {
		t.Fatalf("security: %+v\n%v", r, *calls)
	}

	// A failed apt says so, and the report still says what the machine is.
	failing := func(ctx context.Context, env []string, name string, args ...string) (string, error) {
		if name == "apt-get" && args[0] == "-y" {
			return "E: Could not get lock /var/lib/dpkg/lock-frontend\n", errors.New("exit status 100")
		}
		return run(ctx, env, name, args...)
	}
	r = Upgrade(context.Background(), SystemOptions{Base: base, Run: failing, Kernel: func() string { return "" }})
	if r.OK || r.Error != "exit status 100" || !strings.Contains(r.Output, "Could not get lock") || r.Status.Distro == "" {
		t.Fatalf("failed: %+v", r)
	}
}

func TestAMachineWithoutAptIsSaidSoAndLeftAlone(t *testing.T) {
	base := t.TempDir()
	r := Upgrade(context.Background(), SystemOptions{Base: base, Run: func(_ context.Context, _ []string, name string, _ ...string) (string, error) {
		if strings.HasPrefix(name, "apt") || name == "unattended-upgrade" {
			t.Fatalf("ran %s on a machine without apt", name)
		}
		return "", errors.New("missing")
	}, Kernel: func() string { return "" }})
	if r.OK || !strings.Contains(r.Error, "no apt") || r.Status.Supported {
		t.Fatalf("%+v", r)
	}
}

func yes() bool { return true }
