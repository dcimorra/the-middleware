package main

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/dcimorra/the-middleware/internal/agent"
	"github.com/dcimorra/the-middleware/internal/app"
	"github.com/dcimorra/the-middleware/internal/chat"
	"github.com/dcimorra/the-middleware/internal/singularity"
)

// buildSingularity gives the sites handed whole to an agent
// (internal/singularity) the house's parts: the chat for its sessions,
// which are conversations of the site itself, the usage book for the
// subscription's windows, and the sites for which copies are whose. The
// chat is told back which copies such a session reaches.
func buildSingularity(a *app.App) *singularity.Engine {
	e := singularity.New(singularity.Options{
		Root: a.Root,
		Bus:  a.Bus,
		Site: func(domain string) bool {
			st, err := os.Stat(filepath.Join(a.Root, "sites", domain))
			return err == nil && st.IsDir()
		},
		CopiesOf: func(domain string) []string {
			var out []string
			for _, sn := range a.Engine.Sites() {
				// A copy imported from another node's export names a
				// production that is not this node's, whatever is called
				// the same here.
				if sn.Manifest == nil || sn.Manifest.Staging == nil {
					continue
				}
				if st := sn.Manifest.Staging; st.Of == domain && st.Node == "" {
					out = append(out, sn.Domain)
				}
			}
			sort.Strings(out)
			return out
		},
		NewSession: func(domain string) (string, error) {
			chatManager.Prune(domain, chat.OriginSingularity, keptSessions)
			return chatManager.Create(domain, chat.CreateOptions{Origin: chat.OriginSingularity, Title: "Singularity · " + time.Now().UTC().Format("2006-01-02 15:04")})
		},
		Send: func(name, prompt, provider, model string) (string, error) {
			return chatManager.SendWith(name, prompt, chat.SendOptions{Provider: provider, Model: model})
		},
		Stop:    chatManager.Stop,
		Running: chatManager.Running,
		Actions: func(name, turnID string) []string {
			conv, err := chatManager.Conversation(name)
			if err != nil {
				return nil
			}
			for _, t := range conv.Turns {
				if t.ID == turnID && t.Role != "user" {
					return actionsOf(t.Steps)
				}
			}
			return nil
		},
		Usage: func(provider string) []agent.Window {
			u, ok := usageBook(a.Root).Get(provider)
			if !ok {
				return nil
			}
			return u.Windows
		},
	})
	chatManager.SetCopies(e.Copies)
	return e
}

// actionsOf is what a turn did, for a journal the operator reads months
// later: the commands it ran, as commandsOf gives them, and the files it
// wrote with its editing tools, which run no command.
func actionsOf(steps []chat.Step) []string {
	var out []string
	seen := map[string]bool{}
	for _, st := range steps {
		if st.Tool == nil {
			continue
		}
		var line string
		switch st.Tool.Name {
		case "Bash":
			line = strings.Join(strings.Fields(asString(st.Tool.Input["command"])), " ")
		case "Edit", "MultiEdit", "Write", "NotebookEdit":
			if p := asString(st.Tool.Input["file_path"]); p != "" {
				line = "edit " + p
			} else if p := asString(st.Tool.Input["notebook_path"]); p != "" {
				line = "edit " + p
			}
			// A file edited ten times in a turn is one line.
			if seen[line] {
				continue
			}
			seen[line] = true
		}
		if line == "" {
			continue
		}
		if r := []rune(line); len(r) > 300 {
			line = string(r[:300]) + "…"
		}
		out = append(out, line)
		if len(out) >= 200 {
			break
		}
	}
	return out
}

func asString(v any) string { s, _ := v.(string); return s }
