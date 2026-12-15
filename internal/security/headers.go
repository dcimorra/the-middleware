package security

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

// HeaderRule asks a request to carry a header with one of a few values.
//
// It was written for an affiliate link door (go.<domain>) that robot
// networks were clicking 600,000 times a week: real browsers, thousands of
// addresses, every country, nothing the other lists could see. What they
// did not send was the Fetch Metadata a browser adds when a person clicks
// a link on a page (`Sec-Fetch-Site: same-site` or `cross-site`), and every
// sale had it. The User-Agent can be faked as easily as that header, but
// these networks do not, and the rule is the site's to write from its own
// data: the house only reads it, before the process pays for the request.
type HeaderRule struct {
	// Name is what the refusals, the report and the tally call it.
	Name string `json:"name"`
	// Hosts limits the rule to some of the site's names: a link door and
	// an API served by the same process are two different callers.
	// Empty is every name.
	Hosts []string `json:"hosts,omitempty"`
	// Methods are the ones Action applies to. Any other method that does
	// not carry the header is refused with a 403: redirecting a POST or a
	// HEAD sends nobody anywhere. Empty is every method.
	Methods []string `json:"methods,omitempty"`
	// Require is header name to the values accepted, compared without
	// case. Every header listed must be there with one of its values.
	Require map[string][]string `json:"require"`
	// Except are callers let through without the header: a robot's name
	// or any fragment of the User-Agent ("ChatGPT-User"), the assistants
	// that follow a link for a person and send no Fetch Metadata.
	Except []string `json:"except,omitempty"`
	// Action is "deny" (403, the default) or "redirect" (302 to To).
	Action string `json:"action,omitempty"`
	// To is the redirect's address, a template: {path} is the request's
	// path without its leading slash, {query} its whole query string,
	// {query.<name>} one parameter (escaped), {host} the name asked for.
	To string `json:"to,omitempty"`
	// Mode is "enforce" (the default) or "report": report lets
	// everything through and writes down what it would have done.
	Mode string `json:"mode,omitempty"`
}

// The actions and modes of a header rule.
const (
	ActionDeny     = "deny"
	ActionRedirect = "redirect"
	ModeEnforce    = "enforce"
	ModeReport     = "report"
)

// ByHeader is the reason of a request a header rule turned away.
const ByHeader = "header"

// The outcomes a header rule tallies.
const (
	HeaderPass   = "pass"
	HeaderFail   = "fail"
	HeaderExcept = "except"
)

type headerRule struct {
	name     string
	hosts    map[string]bool
	methods  map[string]bool
	require  []requirement
	vary     string
	except   []string
	redirect bool
	to       string
	report   bool
}

type requirement struct {
	header string // canonical
	values map[string]bool
}

var (
	ruleName    = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	hostName    = regexp.MustCompile(`^[a-z0-9*][a-z0-9.-]*$`)
	methodName  = regexp.MustCompile(`^[A-Z]+$`)
	placeholder = regexp.MustCompile(`\{([a-z]+)(?:\.([A-Za-z0-9_.\[\]-]+))?\}`)
)

func readHeaderRules(list []HeaderRule) ([]*headerRule, error) {
	var out []*headerRule
	seen := map[string]bool{}
	for i, r := range list {
		hr, err := readHeaderRule(r)
		if err != nil {
			if n := strings.TrimSpace(r.Name); n != "" {
				return nil, fmt.Errorf("[%d] %q: %w", i, n, err)
			}
			return nil, fmt.Errorf("[%d]: %w", i, err)
		}
		if seen[hr.name] {
			return nil, fmt.Errorf("[%d]: the name %q is used twice, and the tally could not tell them apart", i, hr.name)
		}
		seen[hr.name] = true
		out = append(out, hr)
	}
	return out, nil
}

func readHeaderRule(r HeaderRule) (*headerRule, error) {
	hr := &headerRule{name: strings.ToLower(strings.TrimSpace(r.Name))}
	if !ruleName.MatchString(hr.name) {
		return nil, fmt.Errorf("name %q: letters, digits, dot, dash or underscore, 64 at most", r.Name)
	}
	for _, h := range r.Hosts {
		h = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), "."))
		if h == "" {
			continue
		}
		if !hostName.MatchString(h) || strings.Contains(h, "..") {
			return nil, fmt.Errorf("hosts: %q is not a name", h)
		}
		if hr.hosts == nil {
			hr.hosts = map[string]bool{}
		}
		hr.hosts[h] = true
	}
	for _, m := range r.Methods {
		m = strings.ToUpper(strings.TrimSpace(m))
		if m == "" {
			continue
		}
		if !methodName.MatchString(m) {
			return nil, fmt.Errorf("methods: %q is not a method", m)
		}
		if hr.methods == nil {
			hr.methods = map[string]bool{}
		}
		hr.methods[m] = true
	}
	if len(r.Require) == 0 {
		return nil, fmt.Errorf("require: name at least one header and its values")
	}
	for name, values := range r.Require {
		name = strings.TrimSpace(name)
		if name == "" || strings.ContainsAny(name, " :\t\r\n") {
			return nil, fmt.Errorf("require: %q is not a header name", name)
		}
		req := requirement{header: http.CanonicalHeaderKey(name), values: map[string]bool{}}
		for _, v := range values {
			if v = strings.ToLower(strings.TrimSpace(v)); v != "" {
				req.values[v] = true
			}
		}
		// A header asked to be there with no value would accept anything
		// it says, which is a rule a robot passes by sending it empty.
		if len(req.values) == 0 {
			return nil, fmt.Errorf("require.%s: list the values accepted", name)
		}
		hr.require = append(hr.require, req)
	}
	// Map order: sorted, so the same rule always says the same Vary and
	// fails on the same header first.
	sort.Slice(hr.require, func(i, j int) bool { return hr.require[i].header < hr.require[j].header })
	names := make([]string, len(hr.require))
	for i, q := range hr.require {
		names[i] = q.header
	}
	hr.vary = strings.Join(names, ", ")
	var err error
	if hr.except, err = readFragments(r.Except); err != nil {
		return nil, fmt.Errorf("except: %w", err)
	}
	switch strings.ToLower(strings.TrimSpace(r.Action)) {
	case "", ActionDeny:
		if strings.TrimSpace(r.To) != "" {
			return nil, fmt.Errorf("to: only a redirect goes somewhere; set action to redirect")
		}
	case ActionRedirect:
		hr.redirect = true
		if hr.to, err = readTarget(r.To); err != nil {
			return nil, fmt.Errorf("to: %w", err)
		}
	default:
		return nil, fmt.Errorf("action %q is not deny or redirect", r.Action)
	}
	switch strings.ToLower(strings.TrimSpace(r.Mode)) {
	case "", ModeEnforce:
	case ModeReport:
		hr.report = true
	default:
		return nil, fmt.Errorf("mode %q is not enforce or report", r.Mode)
	}
	return hr, nil
}

// readTarget checks a redirect template. The scheme and the host are
// written out, never filled in: a {path} in the host is an open redirect
// anyone could use to send this site's visitors anywhere.
func readTarget(raw string) (string, error) {
	to := strings.TrimSpace(raw)
	if to == "" {
		return "", fmt.Errorf("a redirect needs an address")
	}
	if strings.ContainsAny(to, " \t\r\n") {
		return "", fmt.Errorf("%q has spaces", raw)
	}
	head := to
	switch {
	case strings.HasPrefix(to, "https://"), strings.HasPrefix(to, "http://"):
		rest := to[strings.Index(to, "//")+2:]
		end := strings.IndexAny(rest, "/?#")
		if end < 0 {
			end = len(rest)
		}
		head = rest[:end]
		if head == "" {
			return "", fmt.Errorf("%q names no host", raw)
		}
		if strings.ContainsAny(head, "{}@") {
			return "", fmt.Errorf("%q: the host is written out, not filled in", raw)
		}
	case strings.HasPrefix(to, "/") && !strings.HasPrefix(to, "//"):
		// The same name, another path. "//" would be another host.
	default:
		return "", fmt.Errorf("%q is not an http(s) address or a path", raw)
	}
	for _, m := range placeholder.FindAllStringSubmatch(to, -1) {
		switch m[1] {
		case "path", "host":
			if m[2] != "" {
				return "", fmt.Errorf("{%s.%s} is not a part of the request", m[1], m[2])
			}
		case "query":
		default:
			return "", fmt.Errorf("{%s} is not a part of the request (path, query, query.<name>, host)", m[1])
		}
	}
	if strings.Count(placeholder.ReplaceAllString(to, ""), "{") > 0 {
		return "", fmt.Errorf("%q has a { that is not a placeholder", raw)
	}
	return to, nil
}

// HeaderVerdict is what a header rule says of a request.
type HeaderVerdict struct {
	// Rule is the rule's name; empty when no rule applied.
	Rule string
	// Outcome is HeaderPass, HeaderFail or HeaderExcept.
	Outcome string
	// Act is what to do with a failed request: ActionDeny or
	// ActionRedirect, with the address in To.
	Act string
	To  string
	// Report is true when the rule only writes down.
	Report bool
	// What says what was missing, for the panel.
	What string
	// Vary names the headers the answer depended on.
	Vary string
}

// HeaderRules says whether the filter has any.
func (f *Filter) HeaderRules() bool { return f != nil && len(f.headers) > 0 }

// DecideHeaders runs every header rule that applies to the request, in
// order, and returns each one's verdict. A rule that does not apply (other
// name) returns nothing; the first failure that enforces is the last one
// looked at, since the request goes no further.
func (f *Filter) DecideHeaders(r *http.Request, host string) []HeaderVerdict {
	if f == nil || len(f.headers) == 0 {
		return nil
	}
	var out []HeaderVerdict
	var lowerUA string
	uaRead := false
	for _, hr := range f.headers {
		if hr.hosts != nil && !hr.hosts[host] && !wildcardHost(hr.hosts, host) {
			continue
		}
		v := HeaderVerdict{Rule: hr.name, Outcome: HeaderPass, Report: hr.report, Vary: hr.vary}
		for _, req := range hr.require {
			got := strings.ToLower(strings.TrimSpace(r.Header.Get(req.header)))
			if !req.values[got] {
				v.Outcome = HeaderFail
				if got == "" {
					v.What = req.header + " missing"
				} else {
					v.What = req.header + ": " + short(got)
				}
				break
			}
		}
		if v.Outcome == HeaderFail && len(hr.except) > 0 {
			if !uaRead {
				lowerUA, uaRead = strings.ToLower(r.UserAgent()), true
			}
			if containsAny(lowerUA, hr.except) {
				v.Outcome = HeaderExcept
			}
		}
		if v.Outcome == HeaderFail {
			v.Act = ActionDeny
			if hr.redirect && (hr.methods == nil || hr.methods[r.Method]) {
				v.Act, v.To = ActionRedirect, expand(hr.to, r, host)
			}
		}
		out = append(out, v)
		if v.Outcome == HeaderFail && !hr.report {
			break
		}
	}
	return out
}

// wildcardHost matches "*.example.com" entries.
func wildcardHost(hosts map[string]bool, host string) bool {
	for h := host; ; {
		i := strings.IndexByte(h, '.')
		if i < 0 {
			return false
		}
		h = h[i+1:]
		if hosts["*."+h] {
			return true
		}
	}
}

func short(s string) string {
	if len(s) > 60 {
		return s[:60] + "…"
	}
	return s
}

// expand fills a redirect template. The path keeps its escaping and loses
// its leading slash, so "/item/{path}" of "/X" is "/item/X"; a parameter is
// escaped as a query value, wherever it lands.
func expand(to string, r *http.Request, host string) string {
	var q url.Values
	return placeholder.ReplaceAllStringFunc(to, func(m string) string {
		p := placeholder.FindStringSubmatch(m)
		switch p[1] {
		case "path":
			return strings.TrimLeft(r.URL.EscapedPath(), "/")
		case "host":
			return url.PathEscape(host)
		case "query":
			if p[2] == "" {
				return r.URL.RawQuery
			}
			if q == nil {
				q = r.URL.Query()
			}
			return url.QueryEscape(q.Get(p[2]))
		}
		return ""
	})
}
