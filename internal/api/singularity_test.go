package api

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/dcimorra/the-middleware/internal/chat"
	"github.com/dcimorra/the-middleware/internal/singularity"
)

// The session of the agent a site was handed to reaches the socket as
// that agent: its mission, the site's test copies and the word that ends
// the mission are its own; the goal, the switch and the stop are the
// operator's and stay so. Any other conversation of the same site is a
// site's conversation and nothing more: it neither reads the mission nor
// ends it, and above all cannot switch itself into one, which is why the
// switch is not in the manifest a site's agent writes.
func TestTheAgentASiteWasHandedToIsConfinedToItsMission(t *testing.T) {
	f := newFixture(t).withToken()
	for _, d := range []string{"a.example", "b.example"} {
		if resp, body := f.call("POST", "/api/v1/sites", map[string]any{"domain": d}); resp.StatusCode != 201 {
			t.Fatalf("create: %d %v", resp.StatusCode, body)
		}
	}
	const session = "a.example#0123abcd"
	e := singularity.New(singularity.Options{
		Root:       f.root,
		NewSession: func(string) (string, error) { return session, nil },
		Send:       func(string, string, string, string) (string, error) { return "t1", nil },
		Running:    func(string) bool { return true },
	})
	f.srv.RegisterSingularity(e)

	// The operator writes the goal and switches it on.
	if resp, body := f.call("GET", "/api/v1/sites/a.example/singularity", nil); resp.StatusCode != 200 || body["exists"] != false {
		t.Fatalf("before a goal: %d %v", resp.StatusCode, body)
	}
	if resp, body := f.call("POST", "/api/v1/sites/a.example/singularity/on", nil); resp.StatusCode != 404 {
		t.Fatalf("on with no goal: %d %v", resp.StatusCode, body)
	}
	if resp, body := f.call("PUT", "/api/v1/sites/a.example/singularity", map[string]any{"goal": "grow"}); resp.StatusCode != 200 || body["exists"] != true {
		t.Fatalf("goal: %d %v", resp.StatusCode, body)
	}
	if resp, body := f.call("POST", "/api/v1/sites/a.example/singularity/done", map[string]any{"report": "done"}); resp.StatusCode != 403 {
		t.Fatalf("the operator signed its report: %d %v", resp.StatusCode, body)
	}
	if resp, body := f.call("POST", "/api/v1/sites/a.example/singularity/on", nil); resp.StatusCode != 200 {
		t.Fatalf("on: %d %v", resp.StatusCode, body)
	}
	e.Pass()
	if e.Mine(session) != "a.example" {
		t.Fatal("no session of its own after its first wake")
	}

	sock := filepath.Join(t.TempDir(), "api.sock")
	ln, err := ListenSocket(sock)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := SocketServer(ctx, f.srv.Panel(), func(pid int) (string, error) { return chat.TurnOfProcess("/proc", pid, nil) })
	go srv.Serve(ln)
	defer srv.Close()

	// Another conversation of the same site: a site's turn, not the agent.
	calls := []string{
		"GET /api/v1/sites/a.example",
		"GET /api/v1/sites/a.example/singularity",
		"GET /api/v1/sites/a.example/singularity/journal",
		`POST /api/v1/sites/a.example/singularity/done {"report":"all done"}`,
		`PUT /api/v1/sites/a.example/singularity {"goal":"mine now"}`,
		"POST /api/v1/sites/a.example/singularity/on",
		"GET /api/v1/sites/a.example/staging",
	}
	want := []int{200, 403, 403, 403, 403, 403, 403}
	got := peer(t, sock, []string{chat.MarkVar + "=a.example#feedbeef"}, calls...)
	for i := range calls {
		if got[i] != want[i] {
			t.Errorf("another conversation of the site: %s -> %d, want %d", calls[i], got[i], want[i])
		}
	}
	if st, _ := e.Get("a.example"); st.Mission.Status != "" || st.Mission.Goal != "grow" {
		t.Fatalf("another conversation changed the mission: %+v", st.Mission)
	}

	// The agent itself.
	calls = []string{
		"GET /api/v1/sites/a.example",
		"GET /api/v1/sites/a.example/singularity",
		"GET /api/v1/sites/a.example/singularity/journal",
		"GET /api/v1/sites/a.example/staging",
		`PUT /api/v1/sites/a.example/singularity {"goal":"mine now"}`,
		"POST /api/v1/sites/a.example/singularity/off",
		"POST /api/v1/sites/a.example/singularity/stop",
		"DELETE /api/v1/sites/a.example/singularity",
		"GET /api/v1/singularity",
		"GET /api/v1/sites/b.example",
		"GET /api/v1/sites/b.example/singularity",
		"GET /api/v1/sites/b.example/staging",
		`POST /api/v1/auth/tokens {"name":"mine"}`,
		"GET /api/v1/settings",
		`POST /api/v1/sites/a.example/singularity/give-up {"report":""}`,
		`POST /api/v1/sites/a.example/singularity/done {"report":"Goal met: it grew."}`,
	}
	want = []int{200, 200, 200, 200, 403, 403, 403, 403, 403, 403, 403, 403, 403, 403, 400, 200}
	got = peer(t, sock, []string{chat.MarkVar + "=" + session}, calls...)
	for i := range calls {
		if got[i] != want[i] {
			t.Errorf("the site's agent: %s -> %d, want %d", calls[i], got[i], want[i])
		}
	}
	st, _ := e.Get("a.example")
	if st.Mission.Status != singularity.StatusDone || st.Mission.Report != "Goal met: it grew." || !st.Mission.Enabled || st.Mission.Goal != "grow" {
		t.Fatalf("after its own done: %+v", st.Mission)
	}
	if toks, _ := f.store.Tokens(); len(toks) != 1 {
		t.Fatalf("the agent minted a token: %+v", toks)
	}
	// What it had the house do, and what the house refused it, are in
	// the journal it cannot write.
	j, _ := e.Journal("a.example", 0)
	kinds := map[string]int{}
	for _, en := range j {
		kinds[en.Kind]++
	}
	if kinds["refused"] == 0 || kinds["call"] == 0 || kinds[singularity.KindDone] != 1 {
		t.Errorf("the journal: %v", kinds)
	}

	// Stopped by the operator, its session is a site's conversation again.
	if resp, body := f.call("POST", "/api/v1/sites/a.example/singularity/stop", nil); resp.StatusCode != 200 {
		t.Fatalf("stop: %d %v", resp.StatusCode, body)
	}
	if got := peer(t, sock, []string{chat.MarkVar + "=" + session}, "GET /api/v1/sites/a.example/singularity", "GET /api/v1/sites/a.example"); got[0] != 403 || got[1] != 200 {
		t.Errorf("after the stop: %v, want 403 and 200", got)
	}
}
