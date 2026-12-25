package claude

import (
	"path/filepath"
	"testing"
)

func forgetLearned(t *testing.T) {
	t.Cleanup(func() {
		learned.Lock()
		learned.models = map[string]string{}
		learned.file = ""
		learned.Unlock()
	})
}

// A label kept by hand said Opus 5.5 while the CLI already ran 5.6: the
// turn's init line is what the label follows, and it survives a restart.
func TestAnAliasLabelFollowsTheModelATurnRan(t *testing.T) {
	forgetLearned(t)
	file := filepath.Join(t.TempDir(), "claude-models.json")
	RememberIn(file)
	p := New(Config{}).parserFor("opus")
	if evs, done := p.Line(`{"type":"system","subtype":"init","session_id":"s1","model":"claude-opus-9-1[1m]","tools":[]}`); len(evs) != 0 || done {
		t.Fatalf("init gave %v %v", evs, done)
	}
	if got := New(Config{}).ModelLabels()["opus"]; got != "claude-opus-9-1" {
		t.Fatalf("opus label %q", got)
	}
	if p.sessionID != "s1" {
		t.Fatalf("session %q", p.sessionID)
	}
	// A restart reads it back.
	learned.Lock()
	learned.models = map[string]string{}
	learned.Unlock()
	RememberIn(file)
	if got := Labels()["opus"]; got != "claude-opus-9-1" {
		t.Fatalf("after restart %q", got)
	}
}

func TestOnlyClaudesOwnAliasesAreLearned(t *testing.T) {
	forgetLearned(t)
	// A vendor through Claude Code: its init names its own model.
	v := New(Config{Key: "deepseek", Env: map[string]string{"ANTHROPIC_BASE_URL": "x"}}).parserFor("opus")
	v.Line(`{"type":"system","subtype":"init","model":"deepseek-chat"}`)
	// A full model name asked for is not an alias.
	New(Config{}).parserFor("claude-sonnet-5-6").Line(`{"type":"system","subtype":"init","model":"claude-sonnet-5-6"}`)
	// An alias that ran another family is not that family's label.
	New(Config{}).parserFor("haiku").Line(`{"type":"system","subtype":"init","model":"claude-opus-9-9"}`)
	if l := Labels(); l["opus"] != Aliases["opus"] || l["sonnet"] != Aliases["sonnet"] || l["haiku"] != Aliases["haiku"] {
		t.Fatalf("labels %v", l)
	}
}
