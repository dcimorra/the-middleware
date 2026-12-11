package runtime

import (
	"strings"
	"testing"

	"github.com/dcimorra/the-middleware/internal/manifest"
)

// A docker site's limits block reaches the container's flags: the path
// from the «Recursos» page to `docker run`, crossed, since the container
// lives in the daemon's cgroup and the site's group never sees it.
func TestADockerSitesLimitsBlockIsWhatItsContainerRunsWith(t *testing.T) {
	m := &manifest.Manifest{Version: manifest.Version,
		Run:    &manifest.Run{Command: []string{"serve"}, Runtime: "docker", Docker: &manifest.Docker{Image: "app:1", Memory: "512m", CPUs: 1, Pids: 200}},
		Limits: &manifest.Limits{Memory: "2g", CPUs: 3, CPUWeight: 200}}
	spec, err := manifest.Resolve("shop.test", t.TempDir(), m)
	if err != nil {
		t.Fatal(err)
	}
	// A user that is set keeps defaultUser from asking a real daemon.
	spec.Docker.User = "1000:1000"
	args, err := Docker{}.walls(spec)
	if err != nil {
		t.Fatal(err)
	}
	got := " " + strings.Join(args, " ") + " "
	for _, want := range []string{" --memory 2g ", " --cpus 3 ", " --cpu-shares 2048 ", " --pids-limit 1024 "} {
		if !strings.Contains(got, want) {
			t.Errorf("flags %q lack %q", got, want)
		}
	}
	if strings.Contains(got, "512m") {
		t.Errorf("docker.memory still in the flags: %q", got)
	}
}
