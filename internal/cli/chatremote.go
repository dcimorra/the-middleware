package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"
)

// chatMark is the variable every agent turn carries with its
// conversation's name (chat.MarkVar); the CLI reads it to know whose
// companions it is asking for.
const chatMark = "MIDDLEWARE_CHAT_ID"

// chatRemote is `middleware chat ask <site> -` and `middleware chat wait
// <site>`: from a turn of a conversation that works on sites of other
// nodes, hand work to the companion that works on them there, and wait
// for its answer (chat/remote.go). It waits less than the ten minutes an
// agent's shell command may last and says so when the answer is not
// there yet, so the agent asks again instead of having its call cut.
func (e *Env) chatRemote(sub string, args []string) error {
	fs := flag.NewFlagSet("chat "+sub, flag.ContinueOnError)
	var c common
	c.bind(fs)
	conv := fs.String("conversation", "", "the conversation, <site>#<id> (default: the turn's own)")
	wait := fs.Int("wait", 540, "seconds to wait for the answer (at most 540)")
	rest, err := parse(fs, args)
	if err != nil {
		return err
	}
	usage := "usage: middleware chat ask <site> - (the request on stdin) | middleware chat wait <site>"
	if (sub == "ask" && (len(rest) != 2 || rest[1] != "-")) || (sub == "wait" && len(rest) != 1) {
		return errors.New(usage)
	}
	name := *conv
	if name == "" {
		name = e.getenv(chatMark)
	}
	home, id, ok := strings.Cut(name, "#")
	if !ok || home == "" || id == "" {
		return errors.New("not in a conversation of several sites: run it from one of its turns, or name it with --conversation <site>#<id>")
	}
	site := strings.ToLower(rest[0])
	cl, err := e.client(c)
	if err != nil {
		return err
	}
	path := "/api/v1/sites/" + url.PathEscape(home) + "/chats/" + url.PathEscape(id) + "/remote/" + url.PathEscape(site) + fmt.Sprintf("?wait=%d", *wait)
	var out struct {
		Node    string    `json:"node"`
		Running bool      `json:"running"`
		Queued  bool      `json:"queued"`
		Answer  string    `json:"answer"`
		Error   bool      `json:"error"`
		At      time.Time `json:"at"`
	}
	if sub == "ask" {
		text, err := io.ReadAll(e.Stdin)
		if err != nil {
			return err
		}
		if strings.TrimSpace(string(text)) == "" {
			return errors.New("empty request: write it on stdin")
		}
		err = cl.Do("POST", path, map[string]string{"text": string(text)}, &out)
		if err != nil {
			return err
		}
	} else if err := cl.Do("GET", path, nil, &out); err != nil {
		return err
	}
	if out.Running || out.Queued {
		fmt.Fprintf(e.Stdout, "%s's agent on node %s is still working on it. Run `middleware chat wait %s` to wait for its answer.\n", site, out.Node, site)
		return nil
	}
	if strings.TrimSpace(out.Answer) == "" {
		fmt.Fprintf(e.Stdout, "%s's agent on node %s has not answered anything yet.\n", site, out.Node)
		return nil
	}
	what := "answered"
	if out.Error {
		what = "stopped with an error"
	}
	fmt.Fprintf(e.Stdout, "%s's agent on node %s %s:\n\n%s\n", site, out.Node, what, strings.TrimSpace(out.Answer))
	return nil
}
