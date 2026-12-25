package claude

import (
	"strings"
	"sync"

	"github.com/dcimorra/the-middleware/internal/fsx"
)

// Aliases are the model each of Claude Code's aliases runs, as known when
// this binary was built: the CLI resolves them to the newest of each
// family, which is why they are what is offered, but "opus" on a screen
// does not say which Opus. These are only the starting labels: the first
// turn that runs an alias reads the model it really ran from the CLI's
// init line and the label follows (Learn). Before that was learned, a
// label kept by hand said Opus 5.5 for weeks after the CLI ran 5.6, and
// the operator read it as the house being unable to reach the new model.
var Aliases = map[string]string{
	"opus":   "claude-opus-5-6",
	"sonnet": "claude-sonnet-5-6",
	"haiku":  "claude-haiku-5-5",
	"fable":  "claude-fable-5-2",
}

var learned = struct {
	sync.Mutex
	models map[string]string
	file   string
}{models: map[string]string{}}

// RememberIn keeps what is learned in file, and reads what an earlier run
// learned: a restart must not put the label back a model.
func RememberIn(file string) {
	learned.Lock()
	defer learned.Unlock()
	learned.file = file
	var m map[string]string
	if err := fsx.ReadJSON(file, &m); err == nil {
		for k, v := range m {
			if valid(k, v) {
				learned.models[k] = v
			}
		}
	}
}

// valid says model is a Claude model of alias's family: a turn whose
// settings point the alias elsewhere (a vendor's Anthropic-compatible
// API) must not relabel Claude's.
func valid(alias, model string) bool {
	if _, ok := Aliases[alias]; !ok {
		return false
	}
	return strings.HasPrefix(model, "claude-"+alias+"-")
}

// Learn records that alias ran model.
func Learn(alias, model string) {
	// "claude-opus-5-6[1m]" is the same model with a larger window.
	if i := strings.IndexByte(model, '['); i > 0 {
		model = model[:i]
	}
	if !valid(alias, model) {
		return
	}
	learned.Lock()
	defer learned.Unlock()
	if learned.models[alias] == model {
		return
	}
	learned.models[alias] = model
	if learned.file != "" {
		_ = fsx.WriteJSON(learned.file, learned.models, 0o600)
	}
}

// Labels is the model behind each alias: what a turn last ran, or the
// built-in label until one has.
func Labels() map[string]string {
	learned.Lock()
	defer learned.Unlock()
	out := make(map[string]string, len(Aliases))
	for k, v := range Aliases {
		out[k] = v
		if l := learned.models[k]; l != "" {
			out[k] = l
		}
	}
	return out
}

// parserFor is the parser of a turn that asked for model.
func (p *Provider) parserFor(model string) *parser {
	if p.cfg.Key != "claude" || len(p.cfg.Env) > 0 {
		return &parser{}
	}
	if _, ok := Aliases[model]; !ok {
		return &parser{}
	}
	return &parser{alias: model}
}
