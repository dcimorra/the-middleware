package auth

import (
	"errors"
	"fmt"
	"strings"
)

// A token with scopes is a service door: it opens a closed list of
// routes, optionally for one site, and nothing else. It exists for the
// programs that act on the house from outside (an app that builds a site
// and needs to restart it, a deploy script that reads logs), which V1
// gave a full token or a door of their own written route by route.
// A token without scopes is the operator's, and opens everything, as
// every token did before scopes existed.
//
// The list is closed and lives here, so what a scope opens is read in one
// place; the API asks Allows with the route it matched, never the caller.

// scopeRoutes are the routes each scope opens, as the API registers them.
var scopeRoutes = map[string][]string{
	"read": {
		"GET /api/v1/sites",
		"GET /api/v1/sites/{domain}",
		"GET /api/v1/sites/{domain}/logs",
		"POST /api/v1/sites/{domain}/validate",
		"GET /api/v1/sites/{domain}/routes",
		"GET /api/v1/sites/{domain}/ports",
		// Who the site takes in and who takes it in: where its turn may
		// go beyond its folder is something it has to be able to ask.
		"GET /api/v1/sites/{domain}/guests",
		"GET /api/v1/events",
		// Who calls and what the manifest's security refused: what a
		// security rule is written from, and the only way to see what it
		// did. Without them a site's agent kept crawlers out in the app.
		"GET /api/v1/sites/{domain}/security/seen",
		"GET /api/v1/sites/{domain}/security/blocks",
	},
	"restart": {
		"POST /api/v1/sites/{domain}/restart",
		"POST /api/v1/sites/{domain}/workers/{name}/restart",
		"POST /api/v1/sites/{domain}/services/{name}/restart",
	},
	"deploy": {
		"POST /api/v1/sites/{domain}/deploy",
		// A folder made elsewhere laid over the site's: a deploy whose
		// build happened on the caller's machine.
		"POST /api/v1/sites/{domain}/ship",
	},
	// exec is a one-off command where the site runs, inside its container
	// or a service's: what a site's turn needs for a docker site, whose
	// jail has no docker socket and must never have one (the socket is
	// root on the machine). The house runs it with the container's own
	// limits, as `middleware exec` would; it is no wider than deploy,
	// which already runs the site's code there.
	"exec": {
		"POST /api/v1/sites/{domain}/exec",
	},
	// tasks is a site's own scheduled work: the tasks whose site is that
	// one, and nothing under /tasks, which is every task of the house. The
	// routes check the task is the site's; the scope only lets the caller
	// ask. A site that can deploy its code already decides what runs in
	// its folder, and a task runs there and nowhere else.
	"tasks": {
		"GET /api/v1/sites/{domain}/tasks",
		"PUT /api/v1/sites/{domain}/tasks/{name}",
		"DELETE /api/v1/sites/{domain}/tasks/{name}",
		"POST /api/v1/sites/{domain}/tasks/{name}/run",
		"POST /api/v1/sites/{domain}/tasks/{name}/stop",
		"POST /api/v1/sites/{domain}/tasks/{name}/disable",
		"POST /api/v1/sites/{domain}/tasks/{name}/enable",
		"GET /api/v1/sites/{domain}/tasks/{name}/log",
	},
	// backups is a site's database copies: list them, take one, read the
	// log, download, delete and restore one. What is copied and when is
	// the manifest's, which the site writes already. The site's agent is
	// asked for "a copy of the database every night" and for "put back
	// yesterday's", and does both here.
	"backups": {
		"GET /api/v1/sites/{domain}/backups",
		"POST /api/v1/sites/{domain}/backups/{name}/run",
		"GET /api/v1/sites/{domain}/backups/{name}/log",
		"GET /api/v1/sites/{domain}/backups/{name}/copies/{id}",
		"DELETE /api/v1/sites/{domain}/backups/{name}/copies/{id}",
		"POST /api/v1/sites/{domain}/backups/{name}/copies/{id}/restore",
		"POST /api/v1/sites/{domain}/backups/{name}/copies/{id}/send",
		"GET /api/v1/sites/{domain}/backups/destinations",
	},
	// browsers is the node's pool of browsers as a site sees it: which
	// there are and who holds them, taking a free one and giving it back.
	// What the browser then opens is the internet, which the site's code
	// already reaches; the pool holds no other site's page (each lease
	// starts with an empty profile).
	"browsers": {
		"GET /api/v1/sites/{domain}/browsers",
		"POST /api/v1/sites/{domain}/browsers",
		"DELETE /api/v1/sites/{domain}/browsers",
	},
	// backups.read is the reading half of backups: what a site that
	// another takes in to read gets of that site's database (GuestScopes).
	// Taking a copy, deleting one and restoring one change the host.
	"backups.read": {
		"GET /api/v1/sites/{domain}/backups",
		"GET /api/v1/sites/{domain}/backups/{name}/log",
		"GET /api/v1/sites/{domain}/backups/{name}/copies/{id}",
		"GET /api/v1/sites/{domain}/backups/destinations",
	},
	// autopilot is the house's autonomous agent's own (AutopilotScopes):
	// creating a site, which the API holds to its weekly allowance and
	// its names, handing work to a site's conversation, saying a site it
	// made is finished, its own status and journal, and the visits that
	// tell it whether what it made brings anyone. Never a token's.
	"autopilot": {
		"POST /api/v1/sites",
		"GET /api/v1/sites/{domain}/visits",
		"GET /api/v1/autopilot",
		"GET /api/v1/autopilot/journal",
		"POST /api/v1/autopilot/ask",
		"GET /api/v1/autopilot/proposals",
		"POST /api/v1/autopilot/proposals",
		"POST /api/v1/autopilot/sites/{domain}/ready",
		// Its requests and vault, kept by the crew as agent
		// "network"; the API holds it to that one.
		"GET /api/v1/crew/{agent}",
		"GET /api/v1/crew/{agent}/requests",
		"POST /api/v1/crew/{agent}/requests",
		"GET /api/v1/crew/{agent}/vault",
		"PUT /api/v1/crew/{agent}/vault/{key}",
		"DELETE /api/v1/crew/{agent}/vault/{key}",
	},
	// crew is an agent of the operator's crew (CrewScopes): its own
	// status, journal, requests and its vault (it keeps there what it
	// creates: an account's password), for its own id
	// only (the API checks {agent} against the caller). Never a token's.
	"crew": {
		"GET /api/v1/crew/{agent}",
		"GET /api/v1/crew/{agent}/journal",
		"GET /api/v1/crew/{agent}/requests",
		"POST /api/v1/crew/{agent}/requests",
		"GET /api/v1/crew/{agent}/vault",
		"PUT /api/v1/crew/{agent}/vault/{key}",
		"DELETE /api/v1/crew/{agent}/vault/{key}",
	},
	// singularity is what the agent a site was handed to whole
	// (internal/singularity) opens beside the site's own TurnScopes, for
	// that site and the test copies that are its own: the site's numbers,
	// its test copies and its canary, which are the owner's to decide
	// and so, there, its; and its own mission, with the word that ends
	// it. Never a token's.
	"singularity": {
		"GET /api/v1/sites/{domain}/visits",
		"GET /api/v1/sites/{domain}/webvitals",
		"GET /api/v1/sites/{domain}/uptime",
		"GET /api/v1/sites/{domain}/network",
		"GET /api/v1/sites/{domain}/staging",
		"POST /api/v1/sites/{domain}/staging",
		"POST /api/v1/sites/{domain}/staging/promote",
		"POST /api/v1/sites/{domain}/staging/undo",
		"POST /api/v1/sites/{domain}/staging/refresh",
		"GET /api/v1/sites/{domain}/canary",
		"POST /api/v1/sites/{domain}/canary/promote",
		"POST /api/v1/sites/{domain}/canary/rollback",
		"GET /api/v1/sites/{domain}/singularity",
		"GET /api/v1/sites/{domain}/singularity/journal",
		"POST /api/v1/sites/{domain}/singularity/done",
		"POST /api/v1/sites/{domain}/singularity/give-up",
	},
	// chat.remote is a conversation handing work to its companions on
	// other nodes (chat/remote.go) and reading their answers. The route
	// holds a turn to its own conversation's; a guest or a token that has
	// it for a site reaches nothing it did not open itself.
	"chat.remote": {
		"POST /api/v1/sites/{domain}/chats/{id}/remote/{site}",
		"GET /api/v1/sites/{domain}/chats/{id}/remote/{site}",
	},
	// import is a site arriving from another installation (V1): its
	// bundle, its last copy, the commit, and seeing whether it came up or
	// removing it when it did not. Always for one site, and made to
	// expire (POST /relocate/import-token).
	"import": {
		"POST /api/v1/relocate/{domain}/check",
		"PUT /api/v1/relocate/{domain}",
		"PUT /api/v1/relocate/{domain}/delta",
		"POST /api/v1/relocate/{domain}/prepare",
		"GET /api/v1/relocate/{domain}/prepare",
		"POST /api/v1/relocate/{domain}/migrate",
		"GET /api/v1/relocate/{domain}/migrate",
		"POST /api/v1/relocate/{domain}/commit",
		"POST /api/v1/relocate/{domain}/placed",
		"POST /api/v1/relocate/{domain}/repair",
		"GET /api/v1/relocate/{domain}/repair",
		"POST /api/v1/sites/{domain}/publish",
		"DELETE /api/v1/relocate/{domain}",
		"GET /api/v1/sites/{domain}",
		"DELETE /api/v1/sites/{domain}",
	},
}

// Scopes is the closed list, for the panel and for the message that
// refuses a scope outside it. import is left out: it is made for one
// site by POST /relocate/import-token, never picked from a list.
func Scopes() []string {
	return []string{"read", "restart", "deploy", "exec", "tasks", "backups", "browsers"}
}

// TurnScopes are what a site's agent turn opens when it calls the house
// over the socket (the middleware CLI from one of its Bash calls): what a
// service door for that site opens, and not tokens, settings, the house's
// conversation or any other site. The turn runs as the supervisor's user,
// so the socket used to take it for the operator. Its site's tasks are
// in: before, the skill had the agent propose the task JSON and ask the
// person to add it, which made the person the courier of a file that
// runs in the folder the agent already writes and deploys. The routes
// keep it to tasks that run there.
func TurnScopes(site string) []string {
	return []string{"read:" + site, "restart:" + site, "deploy:" + site, "exec:" + site, "tasks:" + site, "backups:" + site, "browsers:" + site, "chat.remote:" + site}
}

// GuestScopes are what a site's turn opens, beside TurnScopes for its
// own site, for a site that takes it in (the host's manifest, `guests`):
// to read, what the house tells about the host (how it is, its logs, its
// events, the copies of its database, each of which it may download); to
// write, everything the host's own conversation has. Asking for a site's
// folder to be writable and then for the owner to restart it would make
// the owner the courier, as the tasks once did.
func GuestScopes(host string, write bool) []string {
	if write {
		return TurnScopes(host)
	}
	return []string{"read:" + host, "backups.read:" + host}
}

// AutopilotScopes are what a turn of the autonomous agent opens when it
// calls the house over the socket: every site's read, restart, deploy,
// tasks and backups (a site whose manifest keeps it out is refused
// by the API, which knows the manifests), and its own routes. Not
// settings, tokens, modules, users, nodes, deletion, publishing a site it
// did not make, or the conversations: whatever holds it back is out of
// its reach.
func AutopilotScopes() []string {
	return []string{"read", "restart", "deploy", "tasks", "backups", "autopilot"}
}

// SingularityScopes are what a turn of the agent a site was handed to
// opens for site (its own, or a test copy of its own) beside TurnScopes.
func SingularityScopes(site string) []string { return []string{"singularity:" + site} }

// CrewScopes are what a turn of a crew agent opens over the socket: its
// own routes, and no site, setting, token or other agent.
func CrewScopes() []string { return []string{"crew"} }

// ErrBadScope is a scope outside the list.
var ErrBadScope = errors.New("scope")

// CheckScopes validates "action" or "action:site" entries.
func CheckScopes(scopes []string, validSite func(string) bool) error {
	for _, sc := range scopes {
		action, site, hasSite := strings.Cut(sc, ":")
		if _, ok := scopeRoutes[action]; !ok {
			return fmt.Errorf("%w: %q is not one of %s", ErrBadScope, sc, strings.Join(Scopes(), ", "))
		}
		if hasSite && !validSite(site) {
			return fmt.Errorf("%w: %q names no valid site", ErrBadScope, sc)
		}
		if action == "crew" {
			return fmt.Errorf("%w: crew is the crew agents' own, never a token's", ErrBadScope)
		}
		if action == "singularity" {
			return fmt.Errorf("%w: singularity is a site's autonomous agent's own, never a token's", ErrBadScope)
		}
		if action == "autopilot" {
			return fmt.Errorf("%w: autopilot is the autonomous agent's own, never a token's", ErrBadScope)
		}
		if action == "import" && !hasSite {
			return fmt.Errorf("%w: import is for one site (import:<domain>)", ErrBadScope)
		}
	}
	return nil
}

// Allows says whether scopes open the route pattern (as the mux matched
// it, "POST /api/v1/sites/{domain}/restart") for the site in it, if any.
// Empty scopes open everything.
func Allows(scopes []string, pattern, site string) bool {
	if len(scopes) == 0 {
		return true
	}
	for _, sc := range scopes {
		action, only, hasSite := strings.Cut(sc, ":")
		if hasSite && only != site {
			continue
		}
		for _, p := range scopeRoutes[action] {
			if p == pattern {
				return true
			}
		}
	}
	return false
}

// ScopeRoutes is every route a scope opens, for the test that checks
// each one is still registered.
func ScopeRoutes() []string {
	var out []string
	for _, rs := range scopeRoutes {
		out = append(out, rs...)
	}
	return out
}
