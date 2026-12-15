package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"

	"github.com/dcimorra/the-middleware/internal/singularity"
)

const singularityUsage = `usage: middleware singularity <command> [<domain>]

  list                     the sites handed whole to an agent, and where each stands
  status <domain>          the goal, the switch, where its agent stands and how it ended
  journal <domain> [--limit N]
                           what its agent did, wake by wake
  goal <domain> [--provider p] [--model m] -
                           write the goal its agent works toward, read from stdin
  on | off | stop | wake <domain>
                           hand the site over (its agent looks at once), take it back,
                           stop its agent now, or have it look
  forget <domain>          remove the goal, the journal and the state
  done <domain> -          (its agent) say the goal is met, the report on stdin
  give-up <domain> -       (its agent) say the goal cannot be met, the report on stdin
`

// singularity is `middleware singularity`: the operator's commands for a
// site handed whole to an agent, and the agent's own (the ones
// chat.SingularityCommands names), over the same API; the house decides
// which caller may do what.
func (e *Env) singularity(args []string) error {
	if len(args) == 0 || args[0] == "help" {
		fmt.Fprint(e.Stderr, singularityUsage)
		return nil
	}
	sub, args := args[0], args[1:]
	fs := flag.NewFlagSet("singularity "+sub, flag.ContinueOnError)
	var c common
	c.bind(fs)
	limit := fs.Int("limit", 0, "journal: how many lines")
	provider := fs.String("provider", "", "goal: the agent that runs its turns")
	model := fs.String("model", "", "goal: its model")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	cl, err := e.client(c)
	if err != nil {
		return err
	}
	if sub == "list" || sub == "ls" {
		var raw []byte
		if err := cl.Do("GET", "/api/v1/singularity", nil, &raw); err != nil {
			return err
		}
		if c.json {
			e.printJSON(raw)
			return nil
		}
		var all []singularity.Status
		if err := json.Unmarshal(raw, &all); err != nil {
			return err
		}
		if len(all) == 0 {
			fmt.Fprintln(e.Stdout, "no site is handed to an agent: write a goal with `middleware singularity goal <domain> -`")
			return nil
		}
		rows := [][]string{}
		for _, st := range all {
			rows = append(rows, []string{st.Mission.Domain, singularityState(st), strconv.Itoa(st.State.Turns), st.State.LastResult})
		}
		Table(e.Stdout, []string{"SITE", "STATE", "TURNS", "LAST TURN"}, rows)
		return nil
	}
	if len(pos) == 0 {
		fmt.Fprint(e.Stderr, singularityUsage)
		return fmt.Errorf("singularity %s: a domain is required", sub)
	}
	domain := strings.ToLower(pos[0])
	base := "/api/v1/sites/" + url.PathEscape(domain) + "/singularity"
	stdin := func() (string, error) {
		if len(pos) < 2 || pos[1] != "-" {
			return "", fmt.Errorf("usage: middleware singularity %s %s - (the text on stdin)", sub, domain)
		}
		b, err := io.ReadAll(io.LimitReader(e.Stdin, 1<<20))
		return string(b), err
	}
	show := func(raw []byte) error {
		if c.json {
			e.printJSON(raw)
			return nil
		}
		var st struct {
			singularity.Status
			Exists bool `json:"exists"`
		}
		if err := json.Unmarshal(raw, &st); err != nil {
			return err
		}
		if !st.Exists {
			fmt.Fprintf(e.Stdout, "%s: no goal written; `middleware singularity goal %s -` writes one\n", domain, domain)
			return nil
		}
		fmt.Fprintf(e.Stdout, "%s: %s\n", domain, singularityState(st.Status))
		fmt.Fprintf(e.Stdout, "agent: %s %s\n", st.Mission.Provider, st.Mission.Model)
		if st.State.LastResult != "" {
			fmt.Fprintf(e.Stdout, "last turn: %s\n", st.State.LastResult)
		}
		for _, w := range st.Quota {
			fmt.Fprintf(e.Stdout, "subscription %s: %.0f%% used (it works below %.0f%%)\n", w.Name, w.Used, st.Mission.QuotaPercent)
		}
		if len(st.Mission.Copies) > 0 {
			fmt.Fprintf(e.Stdout, "its test copies: %s\n", strings.Join(st.Mission.Copies, ", "))
		}
		fmt.Fprintf(e.Stdout, "\ngoal:\n%s\n", strings.TrimSpace(st.Mission.Goal))
		if st.Mission.Report != "" {
			fmt.Fprintf(e.Stdout, "\nits report (%s):\n%s\n", st.Mission.Ended.Local().Format("2006-01-02 15:04"), strings.TrimSpace(st.Mission.Report))
		}
		return nil
	}
	switch sub {
	case "status":
		var raw []byte
		if err := cl.Do("GET", base, nil, &raw); err != nil {
			return err
		}
		return show(raw)
	case "journal", "log":
		n := *limit
		if n <= 0 {
			n = 50
		}
		var raw []byte
		if err := cl.Do("GET", base+"/journal?limit="+strconv.Itoa(n), nil, &raw); err != nil {
			return err
		}
		if c.json {
			e.printJSON(raw)
			return nil
		}
		var list []singularity.Entry
		if err := json.Unmarshal(raw, &list); err != nil {
			return err
		}
		for _, en := range list {
			fmt.Fprintf(e.Stdout, "%s  %-8s %s\n", en.At.Local().Format("2006-01-02 15:04"), en.Kind, en.Message)
			for _, cmd := range en.Commands {
				fmt.Fprintf(e.Stdout, "                            $ %s\n", cmd)
			}
		}
		return nil
	case "goal":
		text, err := stdin()
		if err != nil {
			return err
		}
		// What is not given stays as it is: the goal is rewritten far
		// more often than the model is chosen.
		var cur struct {
			singularity.Status
		}
		var raw []byte
		if err := cl.Do("GET", base, nil, &raw); err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &cur); err != nil {
			return err
		}
		body := cur.Mission
		body.Goal = strings.TrimSpace(text)
		if *provider != "" {
			body.Provider, body.Model = *provider, ""
		}
		if *model != "" {
			body.Model = *model
		}
		if err := cl.Do("PUT", base, body, &raw); err != nil {
			return err
		}
		return show(raw)
	case "on", "off", "stop", "wake":
		var raw []byte
		if err := cl.Do("POST", base+"/"+sub, nil, &raw); err != nil {
			return err
		}
		return show(raw)
	case "forget":
		return e.simple(c, cl, "DELETE", base, nil, domain+": its goal, journal and state are gone")
	case "done", "give-up":
		text, err := stdin()
		if err != nil {
			return err
		}
		said := "the goal is met"
		if sub == "give-up" {
			said = "the goal cannot be met"
		}
		return e.simple(c, cl, "POST", base+"/"+sub, map[string]string{"report": text}, "said: "+said+". The operator has been told; from here on keep the site healthy and change nothing else")
	}
	fmt.Fprint(e.Stderr, singularityUsage)
	return fmt.Errorf("singularity: unknown command %q", sub)
}

// singularityState is one line on where a mission stands.
func singularityState(st singularity.Status) string {
	var s string
	switch {
	case st.Running:
		s = "working now"
	case !st.Mission.Enabled:
		s = "off"
	case st.State.Skipped != "":
		s = "held: " + st.State.Skipped
	case !st.State.NextWake.IsZero():
		s = "sleeping until " + st.State.NextWake.Local().Format("2006-01-02 15:04")
	default:
		s = "on"
	}
	switch st.Mission.Status {
	case singularity.StatusDone:
		s += "; goal met, now maintaining"
	case singularity.StatusGaveUp:
		s += "; gave up, now maintaining"
	}
	return s
}

// siteRead is the `middleware site` commands that only print what the
// house holds about a site, as JSON: what an agent reads, and a person
// has a panel tab for.
func (e *Env) siteRead(cl *Client, domain, what string) error {
	var raw []byte
	if err := cl.Do("GET", "/api/v1/sites/"+url.PathEscape(domain)+"/"+what, nil, &raw); err != nil {
		return err
	}
	e.printJSON(raw)
	return nil
}

// siteCanary is `middleware site canary <domain> [promote | rollback]`.
func (e *Env) siteCanary(c common, cl *Client, domain string, args []string) error {
	if len(args) == 0 || args[0] == "status" {
		return e.siteRead(cl, domain, "canary")
	}
	if len(args) > 1 || (args[0] != "promote" && args[0] != "rollback") {
		return fmt.Errorf("usage: middleware site canary <domain> [promote | rollback]")
	}
	done := "the canary of " + domain + " takes all the traffic now"
	if args[0] == "rollback" {
		done = "the canary of " + domain + " was stopped; the generation that served keeps everything"
	}
	return e.simple(c, cl, "POST", "/api/v1/sites/"+url.PathEscape(domain)+"/canary/"+args[0], nil, done)
}
