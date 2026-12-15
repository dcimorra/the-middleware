package push

import (
	"context"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/dcimorra/the-middleware/internal/events"
	"github.com/dcimorra/the-middleware/internal/geoip"
)

// The kinds of notification, a closed list: what a device can ask for,
// and the only things this house pushes.
const (
	// KindIntrusion is a guard rule of the intrusion level firing (the
	// site is stopped by then unless it keeps running: the rule acts
	// first, then tells).
	KindIntrusion = "intrusion"
	// KindCritical is something that needs looking at today: a panic in
	// the supervisor, a critical vulnerability in a site's dependencies.
	KindCritical = "critical"
	// KindRepo is a repository that stopped pulling (the first failure of
	// a streak, not every two minutes).
	KindRepo = "repo"
	// KindTurn is a conversation's turn ending, for whoever left the
	// panel while the agent worked.
	KindTurn = "turn"
	// KindAccess is a way into the house used or changed: a sign-in to
	// the panel, a passkey or token made, the panel's access rules or its
	// key changed, the panel opened from the shell. A stolen password is
	// only seen by whoever is told it was used.
	KindAccess = "access"
	// KindTest is the panel's "send a test", delivered whatever a device
	// chose.
	KindTest = "test"
)

// Kinds lists what a device can choose.
func Kinds() []string {
	return []string{KindIntrusion, KindAccess, KindCritical, KindRepo, KindTurn}
}

func validKind(k string) bool {
	for _, x := range Kinds() {
		if x == k {
			return true
		}
	}
	return false
}

// For maps an event to the notification it means, or ok false. Every
// push this house sends comes from here.
func For(e events.Event) (Message, bool) {
	site := e.Subject
	link := func(tab string) string {
		if site == "" {
			return "/#/events"
		}
		return "/#/sites/" + url.PathEscape(site) + "/" + tab
	}
	if m, ok := accessFor(e); ok {
		return m, true
	}
	switch e.Type {
	case "guard.intrusion":
		// Said in the title whether the site is down now: the operator
		// who reads "intrusion" and nothing else finds out it was
		// switched off when a visitor does.
		title := "Intrusion on " + orHouse(site)
		if stopped, _ := e.Data["stopped"].(bool); stopped {
			title = orHouse(site) + " was stopped: intrusion"
		} else if kept, _ := e.Data["kept_running"].(bool); kept {
			title = "Intrusion on " + orHouse(site) + ", kept running"
		}
		return Message{Kind: KindIntrusion, Title: title, Body: e.Message, URL: link("activity"), Tag: "intrusion-" + site}, true
	case "middleware.panic":
		return Message{Kind: KindCritical, Title: "The supervisor panicked", Body: e.Message, URL: "/#/events", Tag: "panic"}, true
	case "deps.critical":
		return Message{Kind: KindCritical, Title: "Critical vulnerability in " + orHouse(site), Body: e.Message, URL: link("overview"), Tag: "audit-" + site}, true
	case "site.network.warn", "site.network.limit":
		// A budget the owner set is about to be, or was, spent: with
		// cut on, the site is dark until someone raises it.
		title := "Network budget nearly spent on " + orHouse(site)
		if e.Type == "site.network.limit" {
			title = "Network budget reached on " + orHouse(site)
		}
		return Message{Kind: KindCritical, Title: title, Body: e.Message, URL: link("network"), Tag: "network-" + site}, true
	case "repo.failed":
		return Message{Kind: KindRepo, Title: "A repository stopped pulling", Body: e.Message, URL: "/#/repos", Tag: "repo-" + site}, true
	case "autopilot.ready":
		// A site it finished waits for the operator (publish: ask).
		return Message{Kind: KindTurn, Title: "A site is ready to publish", Body: site + ": the autonomous agent finished it and asks you to publish it", URL: "/#/agents/network", Tag: "autopilot-" + site}, true
	case "autopilot.proposal":
		// Something it found and may not change itself: the operator
		// decides, and only knows to if told.
		return Message{Kind: KindTurn, Title: "The autonomous agent proposes a fix", Body: orHouse(site) + ": " + e.Message, URL: "/#/agents/network", Tag: "autopilot-proposal"}, true
	case "autopilot.stood_down":
		return Message{Kind: KindCritical, Title: "The autonomous agent stood down here", Body: e.Message, URL: "/#/agents/network", Tag: "autopilot-down"}, true
	case "crew.request":
		// An agent of the crew asks the operator: urgent is a check only
		// a person can pass (an SMS code, a captcha), and it waits on it.
		name, _ := e.Data["name"].(string)
		if name == "" {
			name = site
		}
		rid, _ := e.Data["request"].(string)
		where := "/#/agents/" + url.PathEscape(site)
		if urgent, _ := e.Data["urgent"].(bool); urgent {
			title := name + " needs you now"
			if again, _ := e.Data["again"].(bool); again {
				title = name + " is still waiting for you"
			}
			return Message{Kind: KindCritical, Title: title, Body: e.Message, URL: where, Tag: "crew-" + site + "-" + rid}, true
		}
		return Message{Kind: KindTurn, Title: name + " asks you something", Body: e.Message, URL: where, Tag: "crew-" + site + "-" + rid}, true
	case "singularity.done", "singularity.gave_up":
		// The one thing the agent a site was handed to says to the
		// operator: how its goal ended. It may come months after the
		// switch, so it says which site and what, not only "done".
		title := site + ": the goal is met"
		if e.Type == "singularity.gave_up" {
			title = site + ": the goal cannot be met"
		}
		body, _ := e.Data["summary"].(string)
		if body == "" {
			body = e.Message
		}
		return Message{Kind: KindCritical, Title: title, Body: body, URL: link("singularity"), Tag: "singularity-" + site}, true
	case "agent.done", "agent.error":
		// The site door's conversations have a program on the other side,
		// not a person waiting.
		if o, _ := e.Data["origin"].(string); o == "site" {
			return Message{}, false
		}
		domain, id, _ := strings.Cut(site, "#")
		// Nor the autonomous agent's turns, or the ones it hands to sites:
		// it works all day with nobody waiting, and a push a turn would
		// bury the ones that matter. Its journal says what it did.
		if o, _ := e.Data["origin"].(string); o == "autopilot" || o == "singularity" || domain == "autopilot" || strings.HasPrefix(domain, "crew~") {
			return Message{}, false
		}
		where := "/#/sites/" + url.PathEscape(domain) + "/chat"
		if domain == "middleware" {
			where = "/#/house"
		}
		if id != "" {
			where += "?c=" + url.QueryEscape(id)
		}
		title, body := "The agent finished in "+domain, firstLine(e.Data["text"])
		if e.Type == "agent.error" {
			title, body = "The agent stopped with an error in "+domain, e.Message
		}
		return Message{Kind: KindTurn, Title: title, Body: body, URL: where, Tag: "turn-" + site}, true
	}
	return Message{}, false
}

// accessFor maps the events that say a way into the house was used or
// changed. Each has its own tag, so two sign-ins are two notifications and
// neither replaces the other on the device.
func accessFor(e events.Event) (Message, bool) {
	ip, _ := e.Data["ip"].(string)
	from := ""
	if ip != "" {
		from = "From " + ip
		if cc := geoip.Country(net.ParseIP(ip)); cc != "" {
			from += " (" + cc + ")"
		}
		from += ". "
	}
	msg := func(title, body, where string) (Message, bool) {
		return Message{Kind: KindAccess, Title: title, Body: strings.TrimSpace(from + body), URL: where,
			Tag: "access-" + e.Type + "-" + e.Time.UTC().Format(time.RFC3339Nano)}, true
	}
	const notYou = "Not you? Change the password and remove what you do not know in Settings → Access."
	switch e.Type {
	case "auth.login":
		return msg("Someone signed in to the panel", e.Message+". "+notYou, "/#/settings")
	case "auth.user_login":
		name, _ := e.Data["name"].(string)
		return msg("User "+name+" signed in", e.Message+".", "/#/settings")
	case "auth.passkey_added":
		return msg("A passkey was added to the panel", e.Message+". "+notYou, "/#/settings")
	case "auth.token_created":
		name, _ := e.Data["name"].(string)
		return msg("An API token was created", "Token "+name+": it opens the API without a password. "+notYou, "/#/settings")
	case "auth.password_set":
		return msg("The panel's password was changed", "Every open session of the operator was closed.", "/#/settings")
	case "auth.panel_access":
		return msg("The panel's access rules changed", e.Message+".", "/#/settings")
	case "auth.panel_opened":
		return msg("The panel was opened from the shell", e.Message+": its address lists and closed password are lifted until then.", "/#/settings")
	case "inbound.panel_key":
		return msg("The panel's key changed", e.Message+".", "/#/settings")
	}
	return Message{}, false
}

func orHouse(site string) string {
	if site == "" {
		return "the house"
	}
	return site
}

func firstLine(v any) string {
	s, _ := v.(string)
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 160 {
		s = s[:157] + "…"
	}
	return s
}

// Notifier pushes what For maps, as the events happen.
type Notifier struct {
	Bus    *events.Bus
	Sender *Sender
	// OnError reports a failed delivery (an event, by the caller).
	OnError func(error)
}

// Run follows the bus until ctx ends. Deliveries run one at a time in
// their own goroutine, so a slow push service never holds the bus.
func (n *Notifier) Run(ctx context.Context) {
	ch, stop := n.Bus.Subscribe()
	defer stop()
	queue := make(chan Message, 64)
	go func() {
		for m := range queue {
			c, cancel := context.WithTimeout(ctx, 30*time.Second)
			if _, err := n.Sender.Send(c, m); err != nil && n.OnError != nil {
				n.OnError(err)
			}
			cancel()
		}
	}()
	defer close(queue)
	for {
		select {
		case <-ctx.Done():
			return
		case e, ok := <-ch:
			if !ok {
				return
			}
			if m, ok := For(e); ok {
				select {
				case queue <- m:
				default: // a burst beyond 64 waiting pushes drops, not blocks
				}
			}
		}
	}
}
