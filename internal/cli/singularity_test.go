package cli

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dcimorra/the-middleware/internal/api"
	"github.com/dcimorra/the-middleware/internal/auth"
	"github.com/dcimorra/the-middleware/internal/chat"
	"github.com/dcimorra/the-middleware/internal/engine"
	"github.com/dcimorra/the-middleware/internal/events"
	"github.com/dcimorra/the-middleware/internal/manifest"
	"github.com/dcimorra/the-middleware/internal/netuse"
	"github.com/dcimorra/the-middleware/internal/settings"
	"github.com/dcimorra/the-middleware/internal/singularity"
	"github.com/dcimorra/the-middleware/internal/sites"
	"github.com/dcimorra/the-middleware/internal/status"
	"github.com/dcimorra/the-middleware/internal/visits"
	"github.com/dcimorra/the-middleware/internal/webvitals"
)

// singularServer is a real API with a.test handed to its agent and every
// socket connection taken for that agent's session, the caller its turns
// are when they run the CLI. other.test is there to be refused, and
// staging.a.test is a test copy the operator had made before.
func singularServer(t *testing.T) (*Client, *singularity.Engine, string) {
	t.Helper()
	root := t.TempDir()
	for d, mf := range map[string]string{
		"a.test":         `{"version": 2, "static": {"root": "."}}`,
		"other.test":     `{"version": 2, "static": {"root": "."}}`,
		"staging.a.test": `{"version": 2, "static": {"root": "."}, "staging": {"of": "a.test"}}`,
	} {
		os.MkdirAll(filepath.Join(root, "sites", d), 0o755)
		os.WriteFile(filepath.Join(root, "sites", d, "site.json"), []byte(mf), 0o644)
	}
	bus := events.New("")
	cur := settings.Defaults()
	data := filepath.Join(root, "data")
	srv := api.New(api.Options{Root: root, Version: "test", Auth: auth.New(root, bus), Sites: sites.New(root, nil, bus), Bus: bus,
		Engine:   engine.New(engine.Options{SitesDir: filepath.Join(root, "sites"), DataDir: data, Bus: bus}),
		Settings: func() settings.Settings { return cur }})
	srv.RegisterVisits(visits.New(filepath.Join(data, "visits")))
	srv.RegisterWebVitals(webvitals.New(filepath.Join(data, "webvitals")))
	srv.RegisterStatus(status.New(filepath.Join(data, "status")))
	srv.RegisterNetUse(netuse.New(netuse.Options{Dir: filepath.Join(data, "netuse")}), func() []string { return []string{"a.test"} })
	const session = "a.test#0123abcd"
	e := singularity.New(singularity.Options{
		Root: root, Bus: bus,
		CopiesOf: func(domain string) []string {
			var out []string
			ents, _ := os.ReadDir(filepath.Join(root, "sites"))
			for _, ent := range ents {
				if mf, err := manifest.Load(filepath.Join(root, "sites", ent.Name())); err == nil && mf.Staging != nil && mf.Staging.Of == domain {
					out = append(out, ent.Name())
				}
			}
			return out
		},
		NewSession: func(string) (string, error) { return session, nil },
		Send:       func(string, string, string, string) (string, error) { return "t1", nil },
		Running:    func(string) bool { return true },
	})
	if _, err := e.Set("a.test", singularity.Mission{Goal: "Grow it."}); err != nil {
		t.Fatal(err)
	}
	if err := e.SetEnabled("a.test", true); err != nil {
		t.Fatal(err)
	}
	e.Pass()
	srv.RegisterSingularity(e)
	ln, err := api.ListenSocket(api.SocketPath(root))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	hs := &http.Server{Handler: srv.Panel(), BaseContext: func(net.Listener) context.Context { return auth.WithSocketTurn(ctx, session) }}
	go hs.Serve(ln)
	t.Cleanup(func() { cancel(); hs.Close() })
	return SocketClient(api.SocketPath(root)), e, root
}

// Every command the agent a site was handed to is told it has runs here
// as its turns run it, and none is refused for want of permission: it
// works with nobody to ask, so a command the house promised and then
// refused would be a path closed with no one to open it. And what is the
// operator's, or another site's, is refused to it.
func TestTheAgentASiteWasHandedToHasItsMenuAndNothingElse(t *testing.T) {
	cl, e, root := singularServer(t)
	tries := []struct {
		args  string
		stdin string
		try   []string
	}{
		{"singularity status <domain>", "", []string{"singularity", "status", "a.test"}},
		{"singularity journal <domain> [--limit 50]", "", []string{"singularity", "journal", "a.test", "--limit", "5"}},
		{"site visits <domain> [--days 30]", "", []string{"site", "visits", "a.test", "--days", "30"}},
		{"site webvitals <domain>", "", []string{"site", "webvitals", "a.test"}},
		{"site uptime <domain>", "", []string{"site", "uptime", "a.test"}},
		{"site network <domain> [--days 7]", "", []string{"site", "network", "a.test"}},
		{"site staging <domain> [status | create [--name <copy>] | undo]", "", []string{"site", "staging", "a.test"}},
		{"site staging <domain> [status | create [--name <copy>] | undo]", "", []string{"site", "staging", "a.test", "create", "--name", "try.a.test", "--publish", "false"}},
		{"site staging <domain> [status | create [--name <copy>] | undo]", "", []string{"site", "staging", "a.test", "undo"}},
		{"site staging <copy> [promote | refresh]", "", []string{"site", "staging", "staging.a.test", "refresh"}},
		{"site staging <copy> [promote | refresh]", "", []string{"site", "staging", "try.a.test", "promote"}},
		{"site canary <domain> [promote | rollback]", "", []string{"site", "canary", "a.test"}},
		{"site canary <domain> [promote | rollback]", "", []string{"site", "canary", "a.test", "rollback"}},
		{"singularity give-up <domain> -", "", []string{"singularity", "give-up", "a.test", "-"}},
		{"singularity done <domain> -", "The goal is met: it grew.", []string{"singularity", "done", "a.test", "-"}},
	}
	covered := map[string]bool{}
	for _, tr := range tries {
		covered[tr.args] = true
		out, err := runIn(t, cl, tr.stdin, tr.try...)
		var apiErr *APIError
		if err != nil && errorsAs(err, &apiErr) && apiErr.Status == http.StatusForbidden {
			t.Errorf("%s: refused to the site's agent: %v (%s)", strings.Join(tr.try, " "), err, out)
		}
	}
	for _, c := range chat.SingularityCommands {
		if !covered[c.Args] {
			t.Errorf("its session promises `middleware %s` and nothing here runs it as the agent", c.Args)
		}
	}
	// And every command of a site's conversation is still its own.
	if _, err := run(t, cl, "site", "show", "a.test"); err != nil {
		t.Errorf("site show: %v", err)
	}
	if _, err := run(t, cl, "site", "show", "try.a.test"); err != nil {
		t.Errorf("the copy it made is not its own: %v", err)
	}

	// The copy it made is recorded as its own, and promoted into the site.
	st, _ := e.Get("a.test")
	if strings.Join(st.Mission.Copies, " ") != "staging.a.test try.a.test" {
		t.Errorf("its copies: %v", st.Mission.Copies)
	}
	if _, err := os.Stat(filepath.Join(root, "sites", "try.a.test", "site.json")); err != nil {
		t.Errorf("the copy was not made: %v", err)
	}
	if st.Mission.Status != singularity.StatusDone || st.Mission.Report != "The goal is met: it grew." {
		t.Errorf("its own done: %+v", st.Mission)
	}

	for _, try := range [][]string{
		{"singularity", "list"},
		{"singularity", "off", "a.test"},
		{"singularity", "stop", "a.test"},
		{"singularity", "forget", "a.test"},
		{"singularity", "status", "other.test"},
		{"site", "visits", "other.test"},
		{"site", "staging", "other.test"},
		{"site", "show", "other.test"},
		{"site", "list"},
		{"site", "rm", "a.test"},
		{"token", "list"},
	} {
		_, err := run(t, cl, try...)
		var apiErr *APIError
		if !errorsAs(err, &apiErr) || apiErr.Status != http.StatusForbidden {
			t.Errorf("%s: not refused to the site's agent: %v", strings.Join(try, " "), err)
		}
	}
	if _, err := runIn(t, cl, "Mine now.", "singularity", "goal", "a.test", "-"); err == nil {
		t.Error("the agent rewrote its own goal")
	}
	if st, _ := e.Get("a.test"); st.Mission.Goal != "Grow it." || !st.Mission.Enabled {
		t.Errorf("the mission after what was refused: %+v", st.Mission)
	}
}
