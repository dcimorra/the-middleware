package settings

import (
	"os"

	"github.com/dcimorra/the-middleware/internal/cgroups"
	"github.com/dcimorra/the-middleware/internal/manifest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAFileWithoutTheAgentsSectionLoadsWithItsDefaults(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "data"), 0o755)
	os.WriteFile(Path(root), []byte(`{"panel_domain":"panel.test"}`), 0o644)
	s, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if s.PanelDomain != "panel.test" || s.Agents.MaxConcurrent != 0 || s.Agents.ReservedForHouse != 1 || s.Agents.DefaultProvider != "claude" || s.Agents.PerProvider["claude"] != 0 {
		t.Fatalf("settings = %+v", s)
	}
	// A partial section keeps what it says and fills the rest.
	os.WriteFile(Path(root), []byte(`{"agents":{"max_concurrent":2,"reserved_for_house":0}}`), 0o644)
	s, _ = Load(root)
	if s.Agents.MaxConcurrent != 2 || s.Agents.ReservedForHouse != 0 || s.Agents.DefaultProvider != "claude" || s.Agents.PerProvider == nil {
		t.Fatalf("partial section = %+v", s.Agents)
	}
}

func TestAListenAddressNeedsANumericPortInRange(t *testing.T) {
	for _, ok := range []string{"127.0.0.1:46100", ":8080", "[::1]:1", "localhost:65535"} {
		if err := ValidListen(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"127.0.0.1", "", "127.0.0.1:", "127.0.0.1:http", "127.0.0.1:0", "127.0.0.1:65536", "127.0.0.1:-1", "::1:80"} {
		if err := ValidListen(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestTheAgentsSectionIsValidatedAsAWhole(t *testing.T) {
	ok := DefaultAgents()
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, bad := range map[string]Agents{
		"negative cap":   {MaxConcurrent: -1, DefaultProvider: "claude"},
		"too many":       {MaxConcurrent: 65, DefaultProvider: "claude"},
		"reserved = max": {MaxConcurrent: 2, ReservedForHouse: 2, DefaultProvider: "claude"},
		"negative":       {MaxConcurrent: 2, ReservedForHouse: -1, DefaultProvider: "claude"},
		"provider < 0":   {MaxConcurrent: 2, PerProvider: map[string]int{"claude": -1}, DefaultProvider: "claude"},
		"no provider":    {MaxConcurrent: 2},
	} {
		if err := bad.Validate(); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// The cap is the agents' memory ceiling over 1.5 GiB a turn, from 2 to
// 64, and the ceiling a third of the machine unless the operator set one.
func TestTheCapIsComputedFromTheMachine(t *testing.T) {
	const gb = 1 << 30
	for _, c := range []struct {
		mem  int64
		want int
	}{{4 * gb, 2}, {24 * gb, 5}, {64 * gb, 14}, {128 * gb, 28}, {1024 * gb, 64}, {0, 8}} {
		m := cgroups.Machine{CPUs: 8, Memory: c.mem}
		n, computed := DefaultAgents().Concurrency(m)
		if n != c.want || !computed {
			t.Errorf("%d GiB: %d (computed %v), want %d", c.mem/gb, n, computed, c.want)
		}
	}
	m := cgroups.Machine{CPUs: 12, Memory: 64 * gb}
	// The operator's numbers win, and a lower memory ceiling brings the
	// computed cap and the squeeze point down with it.
	a := DefaultAgents()
	a.MemoryMax, a.CPUCores = "6g", 4
	if l := a.Limits(m); l.MemoryMax != 6*gb || l.MemoryHigh != 6*gb/4*3 || l.CPUCores != 4 {
		t.Fatalf("operator's limits = %+v", l)
	}
	if n, _ := a.Concurrency(m); n != 4 {
		t.Fatalf("cap under a 6g ceiling = %d, want 4", n)
	}
	a.MaxConcurrent = 11
	if n, computed := a.Concurrency(m); n != 11 || computed {
		t.Fatalf("operator's cap = %d %v", n, computed)
	}
	// Left alone, the machine decides: nine of twelve cores, a third and
	// a quarter of the memory.
	if l := DefaultAgents().Limits(m); l.CPUCores != 9 || l.MemoryMax != 64*gb/3 || l.MemoryHigh != 16*gb {
		t.Fatalf("computed limits = %+v", l)
	}
	// Reserved slots are held to the computed cap on the machine, and
	// kept under it when resolved.
	small := cgroups.Machine{CPUs: 2, Memory: 4 * gb}
	r := DefaultAgents()
	r.ReservedForHouse = 3
	if err := r.ValidateOn(small); err == nil {
		t.Fatal("3 reserved of a computed 2 accepted")
	}
	if got := r.Resolved(small); got.MaxConcurrent != 2 || got.ReservedForHouse != 1 {
		t.Fatalf("resolved = %+v", got)
	}
	for _, bad := range []Agents{{DefaultProvider: "claude", CPUCores: -1}, {DefaultProvider: "claude", MemoryMax: "lots"}, {DefaultProvider: "claude", MemoryMax: "10m"}} {
		if err := bad.ValidateOn(m); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}

// A file from before the cap could be computed holds the 8 every save
// wrote: that one becomes computed, any other number stays the
// operator's, and once the file is in the new shape 8 is a choice too.
func TestAnOldEightBecomesComputedAndAChosenNumberStays(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "data"), 0o755)
	load := func(body string) Agents {
		t.Helper()
		os.WriteFile(Path(root), []byte(body), 0o644)
		s, err := Load(root)
		if err != nil {
			t.Fatal(err)
		}
		return s.Agents
	}
	if a := load(`{"agents":{"max_concurrent":8,"reserved_for_house":1,"default_provider":"claude"}}`); a.MaxConcurrent != 0 {
		t.Fatalf("old default 8 = %d, want computed", a.MaxConcurrent)
	}
	if a := load(`{"agents":{"max_concurrent":3,"reserved_for_house":1,"default_provider":"claude"}}`); a.MaxConcurrent != 3 {
		t.Fatalf("operator's 3 = %d", a.MaxConcurrent)
	}
	if a := load(`{"format":2,"agents":{"max_concurrent":8,"reserved_for_house":1,"default_provider":"claude"}}`); a.MaxConcurrent != 8 {
		t.Fatalf("an 8 saved in the new shape = %d", a.MaxConcurrent)
	}
	// Saving writes the shape, so the 8 chosen after the upgrade survives
	// the next start.
	s := Defaults()
	s.Agents.MaxConcurrent = 8
	if err := Save(root, s); err != nil {
		t.Fatal(err)
	}
	if again, _ := Load(root); again.Agents.MaxConcurrent != 8 || again.Format != Format {
		t.Fatalf("after save: %+v", again)
	}
}

// The house's default budget is held to a manifest's rules, and absent
// by default: no site gets a ceiling it did not ask for on an upgrade.
func TestTheSitesDefaultLimitsAreEmptyAndCheckedLikeAManifest(t *testing.T) {
	if d := Defaults(); d.Sites.DefaultLimits != nil {
		t.Fatalf("default limits %+v", d.Sites.DefaultLimits)
	}
	if err := (Sites{DefaultLimits: &manifest.Limits{Memory: "2g", Pids: 2048}}).Validate(); err != nil {
		t.Fatal(err)
	}
	if err := (Sites{DefaultLimits: &manifest.Limits{Memory: "512m", MemoryHigh: "1g"}}).Validate(); err == nil || !strings.Contains(err.Error(), "sites.default_limits") {
		t.Fatalf("high above max: %v", err)
	}
}

func TestTheOperatorsRulesAreTextOfABoundedSize(t *testing.T) {
	a := DefaultAgents()
	a.Rules = "No emoji as icons.\nInterfaces are finished work."
	if err := a.Validate(); err != nil {
		t.Fatal(err)
	}
	a.Rules = strings.Repeat("x", MaxRules+1)
	if err := a.Validate(); err == nil {
		t.Error("rules over the size are accepted")
	}
	a.Rules = "a\x00b"
	if err := a.Validate(); err == nil {
		t.Error("a NUL is accepted")
	}
	a.Rules = string([]byte{0xff, 0xfe})
	if err := a.Validate(); err == nil {
		t.Error("bytes that are not text are accepted")
	}
}

// A proxy list is held to addresses and ranges, and one that would
// believe a whole slice of the internet is refused: every visitor in it
// could write its own address.
func TestProxiesTakeAddressesAndRangesButNotTheWholeInternet(t *testing.T) {
	ok := Proxies{Ranges: []string{"192.0.2.0/24", "2001:db8::/32", "198.51.100.7", " ", "::1"}}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, r := range []string{"0.0.0.0/0", "10.0.0.0/7", "::/0", "2000::/3", "proxy.example.com", "1.2.3.4/33"} {
		if err := (Proxies{Ranges: []string{r}}).Validate(); err == nil {
			t.Errorf("%q was taken", r)
		}
	}
	if !(Proxies{}).Cloudflare() || (Proxies{NoCloudflare: true}).Cloudflare() {
		t.Fatal("Cloudflare must be believed unless switched off")
	}
}

// The maintenance's schedule is one of three frequencies at a time of day,
// and its sizes are held to what it can keep to.
func TestMaintenanceScheduleAndLimits(t *testing.T) {
	for _, c := range []struct {
		m    Maintenance
		cron string
		ok   bool
	}{
		{Maintenance{}, "", true},
		{Maintenance{Every: "daily"}, "0 4 * * *", true},
		{Maintenance{Every: "weekly", At: "23:30"}, "30 23 * * 1", true},
		{Maintenance{Every: "monthly", At: "00:05"}, "5 0 1 * *", true},
		{Maintenance{Every: "hourly"}, "", false},
		{Maintenance{Every: "daily", At: "25:00"}, "", false},
		{Maintenance{Every: "daily", At: "4:00"}, "", false},
		{Maintenance{JournalMB: 10}, "", false},
		{Maintenance{AccessDays: -1}, "", false},
		{Maintenance{EventsDays: 5000}, "", false},
	} {
		err := c.m.Validate()
		if (err == nil) != c.ok {
			t.Errorf("%+v: %v", c.m, err)
		}
		if c.ok && c.m.Cron() != c.cron {
			t.Errorf("%+v: cron %q, want %q", c.m, c.m.Cron(), c.cron)
		}
	}
	if l := (Maintenance{}).Limits(); l.EventsDays != DefaultEventsDays || l.JournalMB != DefaultJournalMB || l.At != "04:00" || l.AccessDays != 0 {
		t.Fatalf("defaults: %+v", l)
	}
}

func TestTheProgramsCheckIntervalHasADayDefaultAndAMonthCeiling(t *testing.T) {
	if (Deps{}).Every() != 24*time.Hour || (Deps{EveryHours: 6}).Every() != 6*time.Hour {
		t.Fatal("every")
	}
	for _, h := range []int{0, 1, MaxDepsHours} {
		if err := (Deps{EveryHours: h}).Validate(); err != nil {
			t.Errorf("%d refused: %v", h, err)
		}
	}
	for _, h := range []int{-1, MaxDepsHours + 1} {
		if (Deps{EveryHours: h}).Validate() == nil {
			t.Errorf("%d accepted", h)
		}
	}
}
