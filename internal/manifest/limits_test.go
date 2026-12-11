package manifest

import (
	"strings"
	"testing"

	"github.com/dcimorra/the-middleware/internal/cgroups"
)

func TestASitesLimitsAreHeldToTheirRules(t *testing.T) {
	ok := &Limits{Memory: "1g", MemoryHigh: "768m", CPUs: 1.5, CPUWeight: 100, Pids: 2048}
	if err := ok.Validate("limits"); err != nil {
		t.Fatal(err)
	}
	for name, bad := range map[string]*Limits{
		"negative cpus":   {CPUs: -1},
		"negative pids":   {Pids: -1},
		"docker's weight": {CPUWeight: 10240},
		"not a size":      {Memory: "lots"},
		"high above max":  {Memory: "512m", MemoryHigh: "1g"},
	} {
		if err := bad.Validate("limits"); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	m := &Manifest{Version: Version, Limits: &Limits{Memory: "64m", MemoryHigh: "1g"}}
	if err := m.Validate(); err == nil || !strings.Contains(err.Error(), "limits.memory_high") {
		t.Fatalf("manifest with high above max: %v", err)
	}
}

// The manifest wins field by field over the house's defaults, and a
// site's own ceiling drops the house's squeeze point rather than leaving
// it above.
func TestASitesLimitsGoOverTheHouseDefaults(t *testing.T) {
	def := &Limits{Memory: "2g", MemoryHigh: "1536m", Pids: 1000}
	got := (&Limits{Memory: "512m", CPUs: 2}).Over(def).Group()
	want := cgroups.SiteLimits{MemoryMax: 512 << 20, CPUs: 2, Pids: 1000}
	if got != want {
		t.Fatalf("over = %+v, want %+v", got, want)
	}
	var none *Limits
	if g := none.Over(def).Group(); g.MemoryMax != 2<<30 || g.MemoryHigh != 1536<<20 {
		t.Fatalf("defaults alone = %+v", g)
	}
	if g := none.Over(nil).Group(); g != (cgroups.SiteLimits{}) {
		t.Fatalf("nothing = %+v", g)
	}
}

// A network budget is sizes, a percent and a word; a cut with nothing to
// cut at, or a day's budget above the month's, is a manifest nobody meant.
func TestANetworkBudgetIsHeldToItsRules(t *testing.T) {
	ok := &Limits{Network: &NetworkLimits{Monthly: "500g", Daily: "40g", WarnAt: 90, Cut: true}}
	if err := ok.Validate("limits"); err != nil {
		t.Fatal(err)
	}
	if m, d := ok.Network.Bytes(); m != 500<<30 || d != 40<<30 {
		t.Fatalf("bytes %d, %d", m, d)
	}
	for name, bad := range map[string]*NetworkLimits{
		"not a size":           {Monthly: "lots"},
		"a day over the month": {Monthly: "1g", Daily: "2g"},
		"a share over 99":      {Monthly: "1g", WarnAt: 100},
		"a cut with no budget": {Cut: true},
	} {
		if err := (&Limits{Network: bad}).Validate("limits"); err == nil || !strings.Contains(err.Error(), "limits.network") {
			t.Errorf("%s: %v", name, err)
		}
	}
	// The site's block replaces the house's whole.
	def := &Limits{Network: &NetworkLimits{Monthly: "1t", Cut: true}}
	if got := (&Limits{Network: &NetworkLimits{Daily: "5g"}}).Over(def).Network; got.Monthly != "" || got.Cut || got.Daily != "5g" {
		t.Fatalf("over = %+v", got)
	}
	var none *Limits
	if got := none.Over(def).Network; got == nil || got.Monthly != "1t" {
		t.Fatalf("defaults alone = %+v", got)
	}
}

// A docker site's containers follow its limits block once it has one,
// and keep docker.* (and the revision they had) while it has none: the
// «Recursos» page held nothing on a docker site before.
func TestADockerSiteTakesItsLimitsBlockOnceItHasOne(t *testing.T) {
	dir := t.TempDir()
	run := func() *Run {
		return &Run{Command: []string{"serve"}, Runtime: "docker",
			Docker: &Docker{Image: "app:1", Memory: "512m", CPUs: 1, CPUWeight: 512, Pids: 200}}
	}
	old, err := Resolve("shop.test", dir, &Manifest{Version: Version, Run: run()})
	if err != nil {
		t.Fatal(err)
	}
	if d := old.Docker; d.Memory != "512m" || d.CPUs != 1 || d.CPUWeight != 512 || d.Pids != 200 {
		t.Fatalf("without a block docker.* changed: %+v", d)
	}
	// The revision of a site without a block is resolveRun's, the one it
	// had before the block reached containers: an update restarts nothing.
	plain, _ := resolveRun("shop.test", dir, "", run(), nil)
	if plain.Revision != old.Revision {
		t.Fatal("a site without a block got a new revision")
	}

	m := &Manifest{Version: Version, Run: run(), Limits: &Limits{Memory: "2g", MemoryHigh: "1g", CPUs: 3, CPUWeight: 200}}
	got, err := Resolve("shop.test", dir, m)
	if err != nil {
		t.Fatal(err)
	}
	if d := got.Docker; d.Memory != "2g" || d.CPUs != 3 || d.CPUWeight != 2048 || d.Pids != 0 || d.Image != "app:1" {
		t.Fatalf("with a block the container got %+v", d)
	}
	if got.Revision == old.Revision {
		t.Fatal("new limits did not make a new generation")
	}
	if m.Run.Docker.Memory != "512m" {
		t.Fatal("the manifest's own docker section was written over")
	}

	// {} is "no limits" said on the page: docker.* no longer counts.
	empty, err := Resolve("shop.test", dir, &Manifest{Version: Version, Run: run(), Limits: &Limits{}})
	if err != nil {
		t.Fatal(err)
	}
	if d := empty.Docker; d.Memory != "" || d.CPUs != 0 || d.CPUWeight != 0 || d.Pids != 0 {
		t.Fatalf("an empty block left %+v", d)
	}

	// A process run is the cgroup's business, not docker's.
	proc, err := Resolve("shop.test", dir, &Manifest{Version: Version, Run: &Run{Command: []string{"serve"}}, Limits: &Limits{Memory: "1g"}})
	if err != nil {
		t.Fatal(err)
	}
	if proc.Docker != nil {
		t.Fatalf("a process run got a docker section: %+v", proc.Docker)
	}
}

// A docker service's container takes its own entry, never the site's
// fields: a database and the node processes beside it are two numbers.
// Without an entry it keeps docker.*.
func TestADockerServiceTakesItsOwnEntryInTheLimitsBlock(t *testing.T) {
	m := &Manifest{Version: Version,
		Services: map[string]*Service{
			"db":  {Run: &Run{Command: []string{"postgres"}, Runtime: "docker", Docker: &Docker{Image: "postgres:17", Memory: "12g"}}},
			"web": {Run: &Run{Command: []string{"serve"}, Runtime: "docker", Docker: &Docker{Image: "web:1", Memory: "768m"}}, Domains: []string{"shop.test"}},
		},
		Limits: &Limits{Memory: "2g", CPUs: 2, Services: map[string]*ContainerLimits{"db": {Memory: "10g", CPUs: 4, CPUWeight: 200, Pids: 300}}}}
	if err := m.Limits.Validate("limits"); err != nil {
		t.Fatal(err)
	}
	addr := func(string, bool) (string, int, bool) { return "db", 5432, true }
	dir := t.TempDir()
	db, err := ServiceSpec("shop.test", dir, "db", m, addr)
	if err != nil {
		t.Fatal(err)
	}
	if d := db.Docker; d.Memory != "10g" || d.CPUs != 4 || d.CPUWeight != 2048 || d.Pids != 300 {
		t.Fatalf("db container got %+v", d)
	}
	web, err := ServiceSpec("shop.test", dir, "web", m, addr)
	if err != nil {
		t.Fatal(err)
	}
	if d := web.Docker; d.Memory != "768m" || d.CPUs != 0 {
		t.Fatalf("a service with no entry left docker.*: %+v", d)
	}
	// Its revision is the one it had with no block at all.
	bare := *m
	bare.Limits = nil
	before, _ := ServiceSpec("shop.test", dir, "web", &bare, addr)
	if before.Revision != web.Revision {
		t.Fatal("a service the block says nothing for got a new revision")
	}
	bad := &Limits{Services: map[string]*ContainerLimits{"db": {Memory: "lots"}}}
	if err := bad.Validate("limits"); err == nil || !strings.Contains(err.Error(), "limits.services.db.memory") {
		t.Fatalf("a bad entry: %v", err)
	}
	// A leftover entry for a service that is gone is no reason to refuse
	// the manifest.
	gone := &Manifest{Version: Version, Run: &Run{Command: []string{"x"}}, Limits: &Limits{Services: map[string]*ContainerLimits{"old": {Memory: "1g"}}}}
	if err := gone.Validate(); err != nil {
		t.Fatalf("leftover entry refused: %v", err)
	}
}

func TestDockerSharesAreTheCgroupWeightOnDockersScale(t *testing.T) {
	for w, want := range map[int]int{0: 0, 1: 10, 100: 1024, 50: 512, 10000: 102400} {
		if got := DockerShares(w); got != want {
			t.Errorf("DockerShares(%d) = %d, want %d", w, got, want)
		}
	}
}
