package api

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dcimorra/the-middleware/internal/manifest"
)

// The tools an AI app uses to do a site's work itself, where it is, and
// have the house only take the files and put them online: the other way
// round from start_conversation, where the site's own agent writes the
// code. They are the panel's file manager and its "run a command", called
// in-process with the app's token like every other tool.

// mcpFileText is how much of a file read_file gives back.
const mcpFileText = 200000

func sitePath(site, rest string) string {
	return "/sites/" + url.PathEscape(strings.ToLower(site)) + rest
}

func mcpListFiles(c *mcpCall) (string, error) {
	site, err := c.need("site")
	if err != nil {
		return "", err
	}
	var v any
	if err := c.get(c.str("node"), sitePath(site, "/files?path="+url.QueryEscape(c.str("path"))), &v); err != nil {
		return "", err
	}
	return pretty(v), nil
}

func mcpReadFile(c *mcpCall) (string, error) {
	site, err := c.need("site")
	if err != nil {
		return "", err
	}
	p, err := c.need("path")
	if err != nil {
		return "", err
	}
	code, raw, err := c.s.dispatch(c.r, c.str("node"), "GET", sitePath(site, "/file?path="+url.QueryEscape(p)), nil)
	if err != nil {
		return "", err
	}
	if code >= 400 {
		return "", &apiError{Status: code, Message: strings.TrimSpace(string(raw))}
	}
	if !utf8.Valid(raw) {
		return fmt.Sprintf("%s: %d bytes, not text; base64:\n%s", p, len(raw), clip(base64.StdEncoding.EncodeToString(raw), mcpFileText)), nil
	}
	return clip(string(raw), mcpFileText), nil
}

// mcpWriteFiles writes each file through /upload, which renames it into
// place only once it is whole, so a site never serves half of one. A big
// file goes in pieces over several calls: offset is what was sent of it
// already, done false on every piece but the last. The site's own
// site.json goes through PUT /file instead, which checks it.
func mcpWriteFiles(c *mcpCall) (string, error) {
	site, err := c.need("site")
	if err != nil {
		return "", err
	}
	node := c.str("node")
	files, _ := c.args["files"].([]any)
	if len(files) == 0 {
		return "", errors.New("files: give at least one {path, content}")
	}
	var b strings.Builder
	for _, f := range files {
		m, _ := f.(map[string]any)
		p, _ := m["path"].(string)
		p = strings.TrimSpace(p)
		if p == "" {
			return b.String(), errors.New("every file needs a path")
		}
		content, _ := m["content"].(string)
		data := []byte(content)
		if enc, _ := m["encoding"].(string); strings.EqualFold(enc, "base64") {
			if data, err = base64.StdEncoding.DecodeString(content); err != nil {
				return b.String(), fmt.Errorf("%s: base64: %v", p, err)
			}
		}
		offset, _ := m["offset"].(float64)
		done := true
		if v, ok := m["done"].(bool); ok {
			done = v
		}
		if strings.TrimPrefix(p, "/") == manifest.FileName {
			if offset != 0 || !done {
				return b.String(), errors.New("site.json goes in one piece")
			}
			if _, err := c.s.callJSON(c.r, node, "PUT", sitePath(site, "/file?path="+url.QueryEscape(p)), data, nil); err != nil {
				return b.String(), fmt.Errorf("%s: %w", p, err)
			}
			fmt.Fprintf(&b, "%s: written (%d bytes), checked as a manifest\n", p, len(data))
			continue
		}
		q := url.Values{"path": {p}, "offset": {fmt.Sprint(int64(offset))}}
		if done {
			q.Set("done", "1")
		}
		if _, err := c.s.callJSON(c.r, node, "POST", sitePath(site, "/upload?"+q.Encode()), data, nil); err != nil {
			return b.String(), fmt.Errorf("%s: %w", p, err)
		}
		if done {
			fmt.Fprintf(&b, "%s: written (%d bytes)\n", p, int64(offset)+int64(len(data)))
		} else {
			fmt.Fprintf(&b, "%s: %d bytes so far; send the next piece with offset %d\n", p, int64(offset)+int64(len(data)), int64(offset)+int64(len(data)))
		}
	}
	if c.flag("restart") {
		if _, err := c.s.callJSON(c.r, node, "POST", sitePath(site, "/restart"), nil, nil); err != nil {
			fmt.Fprintf(&b, "restart: %v\n", err)
		} else {
			b.WriteString("restarted: a new generation of the site took over\n")
		}
	}
	return strings.TrimSpace(b.String()), nil
}

func mcpDeleteFiles(c *mcpCall) (string, error) {
	site, err := c.need("site")
	if err != nil {
		return "", err
	}
	paths := c.strs("paths")
	if len(paths) == 0 {
		return "", errors.New("paths: give at least one")
	}
	var b strings.Builder
	for _, p := range paths {
		if _, err := c.s.callJSON(c.r, c.str("node"), "DELETE", sitePath(site, "/file?path="+url.QueryEscape(p)), nil, nil); err != nil {
			return b.String(), fmt.Errorf("%s: %w", p, err)
		}
		fmt.Fprintf(&b, "%s: deleted\n", p)
	}
	return strings.TrimSpace(b.String()), nil
}

func mcpRestartSite(c *mcpCall) (string, error) {
	site, err := c.need("site")
	if err != nil {
		return "", err
	}
	if _, err := c.s.callJSON(c.r, c.str("node"), "POST", sitePath(site, "/restart"), nil, nil); err != nil {
		return "", err
	}
	return "restarted: a new generation of " + site + " took over (get_site says whether it answers)", nil
}

// mcpRunCommand is the panel's "run a command" with the time an app
// gives a tool call: what is left of mcpMaxWait.
func mcpRunCommand(c *mcpCall) (string, error) {
	site, err := c.need("site")
	if err != nil {
		return "", err
	}
	command, err := c.need("command")
	if err != nil {
		return "", err
	}
	d := c.wait()
	if d < time.Second {
		return "", errors.New("no time left in this call")
	}
	body := map[string]any{"command": command, "timeout": d.Truncate(time.Second).String()}
	if v := c.str("service"); v != "" {
		body["service"] = v
	}
	var res struct {
		ExitCode  int     `json:"exit_code"`
		Output    string  `json:"output"`
		Truncated bool    `json:"truncated"`
		Seconds   float64 `json:"seconds"`
		TimedOut  bool    `json:"timed_out"`
	}
	if _, err := c.s.callJSON(c.r, c.str("node"), "POST", sitePath(site, "/exec"), body, &res); err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "exit %d in %.1f s", res.ExitCode, res.Seconds)
	if res.TimedOut {
		fmt.Fprintf(&b, " (cut at %s: a longer job goes in a site task, or is done before shipping the files)", d.Truncate(time.Second))
	}
	b.WriteString("\n")
	b.WriteString(clip(res.Output, mcpFileText))
	return b.String(), nil
}

// mcpShipLink gives a link that ships a whole folder into the site in one
// request, and the command that does it from a shell: the way for an app
// that has the folder on disk (Claude Code) instead of sending it file by
// file through its own context.
func mcpShipLink(c *mcpCall) (string, error) {
	site, err := c.need("site")
	if err != nil {
		return "", err
	}
	node := c.str("node")
	q := url.Values{}
	if p := c.str("path"); p != "" {
		q.Set("path", p)
	}
	if c.flag("restart") {
		q.Set("restart", "1")
	}
	var link struct {
		Path    string    `json:"path"`
		Expires time.Time `json:"expires"`
	}
	if _, err := c.s.callJSON(c.r, node, "POST", sitePath(site, "/ship/link?"+q.Encode()), nil, &link); err != nil {
		return "", err
	}
	id, err := c.s.nodeID(node)
	if err != nil {
		return "", err
	}
	u := issuer(c.r)
	if id != "" {
		u += Prefix + "/nodes/" + url.PathEscape(id) + strings.TrimPrefix(link.Path, Prefix)
	} else {
		u += link.Path
	}
	return fmt.Sprintf(`%s

Valid until %s, as many times as needed. From the folder to put online:

tar czf - --exclude=node_modules --exclude=.git . | curl -fsS -X POST -H 'Content-Type: application/gzip' --data-binary @- '%s'

What the archive carries replaces what the site has under the same name; the rest stays (delete_files removes it). A site.json at its root is checked before it applies. One request carries what the WAF's max_body lets through (20 MB unless raised): leave out what an install or a build on the node gives back.`, u, link.Expires.UTC().Format(time.RFC3339), u), nil
}
