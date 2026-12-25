package api

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dcimorra/the-middleware/internal/auth"
	"github.com/dcimorra/the-middleware/internal/fsx"
)

// OAuth 2.1 for the MCP server (mcp.go): what a connector of an AI app
// (Claude's, on the web or a phone) goes through, since it is given an
// address and nothing else and cannot be handed a header. It finds the
// sign-in from the 401 of /api/v1/mcp (RFC 9728), registers itself
// (RFC 7591), sends the operator's browser to /oauth/authorize, where the
// operator, signed in to the panel, approves it, and exchanges the code
// with its PKCE verifier for an API token.
//
// The token is an ordinary API token of the operator's, named after the
// app: listed in Settings with the others, and revoked there. Nothing
// else is kept but the registered apps; a code lives five minutes in
// memory.
//
// With the panel behind its key, every address here carries the key as
// a path prefix (inbound.keyInPath): the hook takes it out and says so in
// X-Middleware-Base, and the addresses given back keep it, so the app
// reaches the panel with the key in its path and the token in its header.

// baseHeader is inbound.BaseHeader: the prefix the panel's key came in.
const baseHeader = "X-Middleware-Base"

const (
	oauthCodeTTL    = 5 * time.Minute
	oauthMaxClients = 100
)

type oauthClient struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Redirect []string  `json:"redirect_uris"`
	Created  time.Time `json:"created"`
}

type oauthCode struct {
	client, redirect, challenge string
	expires                     time.Time
}

type oauthState struct {
	mu    sync.Mutex
	codes map[string]oauthCode
}

var oauthCodes = &oauthState{codes: map[string]oauthCode{}}

// origin is the address the client reached the panel by, the key's
// prefix included.
func oauthOrigin(r *http.Request) (scheme, host, base string) {
	scheme = "http"
	if auth.IsHTTPS(r) {
		scheme = "https"
	}
	base = r.Header.Get(baseHeader)
	if !strings.HasPrefix(base, "/k/") || strings.ContainsAny(base[3:], "/?#\"<> ") {
		base = ""
	}
	return scheme, r.Host, base
}

// issuer is the authorization server's identifier, and the root of every
// address it gives.
func issuer(r *http.Request) string {
	sc, host, base := oauthOrigin(r)
	return sc + "://" + host + base
}

// resourceMetadata is where the 401 of /api/v1/mcp points (RFC 9728: the
// well-known name before the resource's path).
func resourceMetadata(r *http.Request) string {
	sc, host, base := oauthOrigin(r)
	return sc + "://" + host + "/.well-known/oauth-protected-resource" + base + Prefix + "/mcp"
}

// oauthPath says the panel's request is one of the sign-in's.
func oauthPath(p string) bool {
	return strings.HasPrefix(p, "/.well-known/oauth-protected-resource") || strings.HasPrefix(p, "/.well-known/oauth-authorization-server") || strings.HasPrefix(p, "/oauth/")
}

func (s *Server) serveOAuth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p := r.URL.Path
	switch {
	case strings.HasPrefix(p, "/.well-known/oauth-protected-resource") && r.Method == http.MethodGet:
		WriteJSON(w, http.StatusOK, map[string]any{
			"resource":                 issuer(r) + Prefix + "/mcp",
			"authorization_servers":    []string{issuer(r)},
			"bearer_methods_supported": []string{"header"},
			"resource_name":            "The Middleware",
		})
	case strings.HasPrefix(p, "/.well-known/oauth-authorization-server") && r.Method == http.MethodGet:
		is := issuer(r)
		WriteJSON(w, http.StatusOK, map[string]any{
			"issuer":                                is,
			"authorization_endpoint":                is + "/oauth/authorize",
			"token_endpoint":                        is + "/oauth/token",
			"registration_endpoint":                 is + "/oauth/register",
			"response_types_supported":              []string{"code"},
			"grant_types_supported":                 []string{"authorization_code"},
			"code_challenge_methods_supported":      []string{"S256"},
			"token_endpoint_auth_methods_supported": []string{"none"},
			"scopes_supported":                      []string{"middleware"},
		})
	case p == "/oauth/register" && r.Method == http.MethodPost:
		s.oauthRegister(w, r)
	case p == "/oauth/authorize" && (r.Method == http.MethodGet || r.Method == http.MethodPost):
		s.oauthAuthorize(w, r)
	case p == "/oauth/token" && r.Method == http.MethodPost:
		s.oauthToken(w, r)
	default:
		WriteJSON(w, http.StatusNotFound, map[string]string{"error": "no such route"})
	}
}

func (s *Server) clientsFile() string {
	return filepath.Join(s.opts.Root, "data", "oauth", "clients.json")
}

func (s *Server) loadClients() []oauthClient {
	var out []oauthClient
	_ = fsx.ReadJSON(s.clientsFile(), &out)
	return out
}

var clientsMu sync.Mutex

func (s *Server) client(id string) (oauthClient, bool) {
	clientsMu.Lock()
	defer clientsMu.Unlock()
	for _, c := range s.loadClients() {
		if c.ID == id {
			return c, true
		}
	}
	return oauthClient{}, false
}

// redirectOK takes https anywhere, and http only back to this computer
// (a command-line client listening for its code).
func redirectOK(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Fragment != "" || u.User != nil {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	h := u.Hostname()
	return u.Scheme == "http" && (h == "localhost" || h == "127.0.0.1" || h == "::1")
}

func oauthErr(w http.ResponseWriter, status int, code, desc string) {
	WriteJSON(w, status, map[string]string{"error": code, "error_description": desc})
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Server) oauthRegister(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name     string   `json:"client_name"`
		Redirect []string `json:"redirect_uris"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
		oauthErr(w, http.StatusBadRequest, "invalid_client_metadata", err.Error())
		return
	}
	if len(body.Redirect) == 0 || len(body.Redirect) > 10 {
		oauthErr(w, http.StatusBadRequest, "invalid_redirect_uri", "one to ten redirect_uris")
		return
	}
	for _, u := range body.Redirect {
		if !redirectOK(u) {
			oauthErr(w, http.StatusBadRequest, "invalid_redirect_uri", u+": https, or http to localhost")
			return
		}
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		name = "AI app"
	}
	if len(name) > 80 {
		name = name[:80]
	}
	c := oauthClient{ID: "mw-" + randomHex(16), Name: name, Redirect: body.Redirect, Created: time.Now().UTC()}
	clientsMu.Lock()
	list := append(s.loadClients(), c)
	// Registering is open to whoever reaches the panel (it grants nothing
	// before the operator approves), so the list is kept short: the
	// oldest goes.
	sort.SliceStable(list, func(i, j int) bool { return list[i].Created.Before(list[j].Created) })
	if len(list) > oauthMaxClients {
		list = list[len(list)-oauthMaxClients:]
	}
	err := os.MkdirAll(filepath.Dir(s.clientsFile()), 0o700)
	if err == nil {
		err = fsx.WriteJSON(s.clientsFile(), list, 0o600)
	}
	clientsMu.Unlock()
	if err != nil {
		oauthErr(w, http.StatusInternalServerError, "server_error", err.Error())
		return
	}
	WriteJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  c.ID,
		"client_id_issued_at":        c.Created.Unix(),
		"client_name":                c.Name,
		"redirect_uris":              c.Redirect,
		"grant_types":                []string{"authorization_code"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	})
}

// operator says r comes from the operator's session in the panel.
func (s *Server) operator(r *http.Request) bool {
	if s.opts.Auth == nil {
		return false
	}
	c := s.opts.Auth.Resolve(r)
	return c.Via == auth.ViaCookie && !c.Delegate()
}

func (s *Server) oauthAuthorize(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		if err := r.ParseForm(); err != nil {
			s.oauthPage(w, r, http.StatusBadRequest, "The form could not be read.", "")
			return
		}
	}
	q := r.Form
	if r.Method == http.MethodGet {
		q = r.URL.Query()
	}
	c, ok := s.client(q.Get("client_id"))
	redirect := q.Get("redirect_uri")
	if !ok {
		s.oauthPage(w, r, http.StatusBadRequest, "This app is not registered here. Add the connector again.", "")
		return
	}
	known := false
	for _, u := range c.Redirect {
		known = known || u == redirect
	}
	if !known {
		// Never sent anywhere it did not register: that is what would
		// hand a code to whoever asked for one.
		s.oauthPage(w, r, http.StatusBadRequest, "The address this app asked to return to is not one it registered.", "")
		return
	}
	back := func(v url.Values) {
		v.Set("state", q.Get("state"))
		v.Set("iss", issuer(r))
		sep := "?"
		if strings.Contains(redirect, "?") {
			sep = "&"
		}
		http.Redirect(w, r, redirect+sep+v.Encode(), http.StatusFound)
	}
	if q.Get("response_type") != "code" {
		back(url.Values{"error": {"unsupported_response_type"}})
		return
	}
	if q.Get("code_challenge") == "" || q.Get("code_challenge_method") != "S256" {
		back(url.Values{"error": {"invalid_request"}, "error_description": {"PKCE with S256 is required"}})
		return
	}
	if !s.operator(r) {
		s.oauthSignIn(w, r)
		return
	}
	if r.Method == http.MethodGet {
		s.oauthConsent(w, r, c, redirect)
		return
	}
	// The cookie is SameSite=Strict, so a form posted from another site
	// does not carry it; a browser that says where the form came from
	// must say it came from here.
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
		s.oauthPage(w, r, http.StatusForbidden, "This approval did not come from the panel's own page.", "")
		return
	}
	if o := r.Header.Get("Origin"); o != "" && o != "null" {
		sc, host, _ := oauthOrigin(r)
		if o != sc+"://"+host {
			s.oauthPage(w, r, http.StatusForbidden, "This approval did not come from the panel's own page.", "")
			return
		}
	}
	if r.Form.Get("decision") != "allow" {
		back(url.Values{"error": {"access_denied"}})
		return
	}
	code := randomHex(32)
	oauthCodes.mu.Lock()
	now := time.Now()
	for k, v := range oauthCodes.codes {
		if now.After(v.expires) {
			delete(oauthCodes.codes, k)
		}
	}
	oauthCodes.codes[code] = oauthCode{client: c.ID, redirect: redirect, challenge: q.Get("code_challenge"), expires: now.Add(oauthCodeTTL)}
	oauthCodes.mu.Unlock()
	back(url.Values{"code": {code}})
}

func (s *Server) oauthToken(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		oauthErr(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	f := r.PostForm
	if f.Get("grant_type") != "authorization_code" {
		oauthErr(w, http.StatusBadRequest, "unsupported_grant_type", "only authorization_code")
		return
	}
	oauthCodes.mu.Lock()
	c, ok := oauthCodes.codes[f.Get("code")]
	delete(oauthCodes.codes, f.Get("code"))
	oauthCodes.mu.Unlock()
	if !ok || time.Now().After(c.expires) || c.client != f.Get("client_id") || c.redirect != f.Get("redirect_uri") {
		oauthErr(w, http.StatusBadRequest, "invalid_grant", "the code is unknown, used, expired or not this app's")
		return
	}
	sum := sha256.Sum256([]byte(f.Get("code_verifier")))
	if subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(c.challenge)) != 1 {
		oauthErr(w, http.StatusBadRequest, "invalid_grant", "the code_verifier does not match")
		return
	}
	cl, ok := s.client(c.client)
	if !ok || s.opts.Auth == nil {
		oauthErr(w, http.StatusBadRequest, "invalid_client", "this app is no longer registered")
		return
	}
	_, secret, err := s.opts.Auth.CreateToken("AI: " + cl.Name)
	if err != nil {
		oauthErr(w, http.StatusInternalServerError, "server_error", err.Error())
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"access_token": secret, "token_type": "Bearer", "scope": "middleware"})
}

const oauthCSS = `body{font:16px/1.5 system-ui,-apple-system,sans-serif;background:#0f1115;color:#e8e8ea;display:flex;min-height:100vh;align-items:center;justify-content:center;margin:0;padding:24px;box-sizing:border-box}
main{max-width:440px;width:100%;background:#181b22;border:1px solid #2a2f3a;border-radius:14px;padding:28px}
h1{font-size:20px;margin:0 0 12px}p{margin:0 0 14px;color:#b9bcc6}b{color:#fff}code{background:#0f1115;padding:2px 6px;border-radius:6px;word-break:break-all}
.row{display:flex;gap:12px;margin-top:20px}button,a.b{flex:1;font:inherit;padding:11px 14px;border-radius:10px;border:1px solid #2a2f3a;background:#222733;color:#e8e8ea;cursor:pointer;text-align:center;text-decoration:none}
button.go{background:#3b6cf6;border-color:#3b6cf6;color:#fff}`

func (s *Server) oauthPage(w http.ResponseWriter, r *http.Request, status int, msg, body string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<!DOCTYPE html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>The Middleware</title><style>%s</style></head><body><main>`, oauthCSS)
	if msg != "" {
		fmt.Fprintf(w, "<h1>The Middleware</h1><p>%s</p>", html.EscapeString(msg))
	}
	fmt.Fprint(w, body, "</main></body></html>")
}

// oauthSignIn answers an approval asked without the panel's session. The
// first arrival from the app is a navigation from another site, which a
// SameSite=Strict cookie does not travel with: following a link from
// this page does carry it, so the page offers one before it says to sign
// in.
func (s *Server) oauthSignIn(w http.ResponseWriter, r *http.Request) {
	_, _, base := oauthOrigin(r)
	again := issuer(r) + "/oauth/authorize?" + r.URL.RawQuery
	panel := "/"
	if key, ok := strings.CutPrefix(base, "/k/"); ok {
		panel = "/?access-token=" + url.QueryEscape(key)
	}
	s.oauthPage(w, r, http.StatusOK, "", fmt.Sprintf(`<h1>Connect an AI app</h1>
<p>To approve it, this browser must be signed in to the panel.</p>
<div class="row"><a class="b" href="%s" target="_blank" rel="noopener">Sign in to the panel</a><a class="b" href="%s">Continue</a></div>
<p style="margin-top:16px;font-size:14px">Already signed in? Continue. If not, sign in in the tab that opens, then come back here and continue.</p>`, html.EscapeString(panel), html.EscapeString(again)))
}

func (s *Server) oauthConsent(w http.ResponseWriter, r *http.Request, c oauthClient, redirect string) {
	u, _ := url.Parse(redirect)
	var hidden strings.Builder
	for _, k := range []string{"client_id", "redirect_uri", "response_type", "code_challenge", "code_challenge_method", "state", "scope", "resource"} {
		fmt.Fprintf(&hidden, `<input type="hidden" name="%s" value="%s">`, k, html.EscapeString(r.URL.Query().Get(k)))
	}
	s.oauthPage(w, r, http.StatusOK, "", fmt.Sprintf(`<h1>Connect %s?</h1>
<p><b>%s</b> asks to act on this house as you: see every node and site, create sites and talk to the sites' agents, and everything else the panel's API does.</p>
<p>It will get its code back at <code>%s</code>. Approve only if you just added this connector yourself.</p>
<p style="font-size:14px">It gets an API token named “AI: %s”, which Settings lists and revokes.</p>
<form method="post" action="%s/oauth/authorize">%s<div class="row"><button name="decision" value="deny">Deny</button><button class="go" name="decision" value="allow">Allow</button></div></form>`,
		html.EscapeString(c.Name), html.EscapeString(c.Name), html.EscapeString(u.Host), html.EscapeString(c.Name), html.EscapeString(issuer(r)), hidden.String()))
}
