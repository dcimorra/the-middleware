package api

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dcimorra/the-middleware/internal/cgroups"
	"github.com/dcimorra/the-middleware/internal/manifest"
)

// The «Recursos» card draws its bars from one answer: the machine as the
// scale, the manifest's limits, and what the site's group holds now; on a
// node that does not split its cgroup it says the limits wait.
func TestASitesResourcesComeWithTheMachineAndWhatItUses(t *testing.T) {
	f := newFixture(t).withToken()
	dir := filepath.Join(f.root, "sites", "a.test")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, manifest.FileName), []byte(`{"version":2,"run":{"command":["x"]},"limits":{"memory":"1g","cpu_weight":50}}`), 0o644)
	applied := false
	f.srv.RegisterSiteResources(cgroups.Machine{CPUs: 8, Memory: 16 << 30}, func() bool { return applied }, func(domain string) (cgroups.SiteMemory, bool) {
		return cgroups.SiteMemory{Current: 300 << 20, Held: 400 << 20, OOMKills: 2, CPUUsec: 1234}, domain == "a.test"
	})
	resp, out := f.call("GET", "/api/v1/sites/a.test/limits", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %v", resp.StatusCode, out)
	}
	if out["applied"] != false || out["use"] != nil {
		t.Fatalf("not split: %v", out)
	}
	if m := out["machine"].(map[string]any); m["cpus"] != 8.0 || m["memory"] != float64(16<<30) {
		t.Fatalf("machine %v", m)
	}
	if l := out["limits"].(map[string]any); l["memory"] != "1g" || l["cpu_weight"] != 50.0 {
		t.Fatalf("limits %v", l)
	}
	applied = true
	_, out = f.call("GET", "/api/v1/sites/a.test/limits", nil)
	u, _ := out["use"].(map[string]any)
	if out["applied"] != true || u["memory"] != float64(300<<20) || u["peak"] != float64(400<<20) || u["oom_kills"] != 2.0 || u["cpu_usec"] != 1234.0 {
		t.Fatalf("split: %v", out)
	}
	if resp, _ := f.call("GET", "/api/v1/sites/none.test/limits", nil); resp.StatusCode != 404 {
		t.Fatalf("a site that is not here: %d", resp.StatusCode)
	}
}

// A delegate's account changes its site's code, never what the site may
// take from the machine.
func TestADelegateCannotChangeItsSitesLimits(t *testing.T) {
	cur, _ := manifest.Parse([]byte(`{"version":2,"run":{"command":["x"]},"limits":{"memory":"512m"}}`))
	next, _ := manifest.Parse([]byte(`{"version":2,"run":{"command":["x"]},"limits":{"memory":"8g"}}`))
	if got := lockedChange(cur, next); got != "limits" {
		t.Fatalf("lockedChange = %q", got)
	}
	gone, _ := manifest.Parse([]byte(`{"version":2,"run":{"command":["x"]}}`))
	if got := lockedChange(cur, gone); got != "limits" {
		t.Fatalf("removing them: lockedChange = %q", got)
	}
}

// What the GitHub module's token reaches is the owner's to widen.
func TestADelegateCannotListARepositoryForTheToken(t *testing.T) {
	cur, _ := manifest.Parse([]byte(`{"version":2,"run":{"command":["x"]}}`))
	next, _ := manifest.Parse([]byte(`{"version":2,"run":{"command":["x"]},"repositories":[{"repository":"acme/other","path":"oss"}]}`))
	if got := lockedChange(cur, next); got != "repositories" {
		t.Fatalf("lockedChange = %q", got)
	}
}

// A docker site's card is told what its containers were written with,
// so it can say docker.* still holds them; saving "no limits" on it keeps
// an empty block, the word that moves the containers to the page.
func TestADockerSitesResourcesSayWhatHoldsItsContainers(t *testing.T) {
	f := newFixture(t).withToken()
	dir := filepath.Join(f.root, "sites", "d.test")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, manifest.FileName), []byte(`{"version":2,"run":{"command":["x"],"runtime":"docker","docker":{"image":"app:1","memory":"512m","cpus":1}}}`), 0o644)
	f.srv.RegisterSiteResources(cgroups.Machine{CPUs: 8, Memory: 16 << 30}, func() bool { return true }, func(string) (cgroups.SiteMemory, bool) { return cgroups.SiteMemory{}, false })
	resp, out := f.call("GET", "/api/v1/sites/d.test/limits", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %v", resp.StatusCode, out)
	}
	pieces, _ := out["docker"].([]any)
	if len(pieces) != 1 || out["limits"] != nil {
		t.Fatalf("docker %v, limits %v", out["docker"], out["limits"])
	}
	if d := pieces[0].(map[string]any); d["memory"] != "512m" || d["cpus"] != 1.0 || d["service"] != nil {
		t.Fatalf("piece %v", d)
	}
	if resp, out := f.call("PATCH", "/api/v1/sites/d.test/manifest", map[string]any{"limits": map[string]any{}}); resp.StatusCode != 200 {
		t.Fatalf("save: %d %v", resp.StatusCode, out)
	}
	_, out = f.call("GET", "/api/v1/sites/d.test/limits", nil)
	if l, ok := out["limits"].(map[string]any); !ok || len(l) != 0 {
		t.Fatalf("an empty block was not kept: %v", out["limits"])
	}
	m, err := manifest.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	spec, err := manifest.Resolve("d.test", dir, m)
	if err != nil {
		t.Fatal(err)
	}
	if spec.Docker.Memory != "" || spec.Docker.CPUs != 0 {
		t.Fatalf("after the save the container still starts with docker.*: %+v", spec.Docker)
	}
}

// A site with a docker database beside process services: the card is
// told the database's docker.*, and a save with an entry for it moves
// the database to the page without touching its revision when the
// numbers are the same.
func TestASitesDockerServiceGetsItsOwnLimits(t *testing.T) {
	f := newFixture(t).withToken()
	dir := filepath.Join(f.root, "sites", "s.test")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, manifest.FileName), []byte(`{"version":2,"services":{
		"db":{"run":{"command":["postgres"],"runtime":"docker","docker":{"image":"postgres:17","memory":"12g","port":5432}},"internal":true},
		"web":{"run":{"command":["node","server.js"]},"domains":["s.test"]}}}`), 0o644)
	f.srv.RegisterSiteResources(cgroups.Machine{CPUs: 8, Memory: 32 << 30}, func() bool { return true }, func(string) (cgroups.SiteMemory, bool) { return cgroups.SiteMemory{}, false })
	_, out := f.call("GET", "/api/v1/sites/s.test/limits", nil)
	pieces, _ := out["docker"].([]any)
	if len(pieces) != 1 {
		t.Fatalf("docker %v", out["docker"])
	}
	if d := pieces[0].(map[string]any); d["service"] != "db" || d["memory"] != "12g" {
		t.Fatalf("piece %v", d)
	}
	addr := func(string, bool) (string, int, bool) { return "db", 5432, true }
	m, _ := manifest.Load(dir)
	before, err := manifest.ServiceSpec("s.test", dir, "db", m, addr)
	if err != nil {
		t.Fatal(err)
	}
	save := map[string]any{"limits": map[string]any{"memory": "4g", "services": map[string]any{"db": map[string]any{"memory": "12g"}}}}
	if resp, out := f.call("PATCH", "/api/v1/sites/s.test/manifest", save); resp.StatusCode != 200 {
		t.Fatalf("save: %d %v", resp.StatusCode, out)
	}
	m, _ = manifest.Load(dir)
	after, err := manifest.ServiceSpec("s.test", dir, "db", m, addr)
	if err != nil {
		t.Fatal(err)
	}
	if after.Docker.Memory != "12g" || after.Revision != before.Revision {
		t.Fatalf("the same 12g restarted the database: %s → %s (%+v)", before.Revision, after.Revision, after.Docker)
	}
	save = map[string]any{"limits": map[string]any{"memory": "4g", "services": map[string]any{"db": map[string]any{"memory": "10g"}}}}
	f.call("PATCH", "/api/v1/sites/s.test/manifest", save)
	m, _ = manifest.Load(dir)
	after, _ = manifest.ServiceSpec("s.test", dir, "db", m, addr)
	if after.Docker.Memory != "10g" {
		t.Fatalf("the page's 10g did not reach the database: %+v", after.Docker)
	}
	if m.Limits.Group().MemoryMax != 4<<30 {
		t.Fatalf("the site's processes: %+v", m.Limits.Group())
	}
}
