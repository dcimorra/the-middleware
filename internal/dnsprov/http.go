package dnsprov

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// apiError is a provider's refusal, with its status so callers can tell
// "not there" from "not allowed".
type apiError struct {
	Provider string
	Status   int
	Body     string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("%s answered %d: %s", e.Provider, e.Status, strings.TrimSpace(e.Body))
}

func notFound(err error) bool {
	ae, ok := err.(*apiError)
	return ok && ae.Status == http.StatusNotFound
}

// call sends one JSON request and decodes the answer into out (when not
// nil). A 429 is waited out once, as long as the provider asks for no
// more than half a minute: deSEC counts writes per minute, and a pass
// that publishes several names reaches it.
func call(ctx context.Context, client *http.Client, provider, method, url string, auth func(*http.Request), body, out any) (http.Header, error) {
	for attempt := 0; ; attempt++ {
		var rd io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				return nil, err
			}
			rd = bytes.NewReader(b)
		}
		req, err := http.NewRequestWithContext(ctx, method, url, rd)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/json")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		auth(req)
		c := client
		if c == nil {
			c = &http.Client{Timeout: 30 * time.Second}
		}
		resp, err := c.Do(req)
		if err != nil {
			return nil, err
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		if resp.StatusCode == http.StatusTooManyRequests && attempt == 0 {
			wait, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
			if wait > 0 && wait <= 30 {
				select {
				case <-time.After(time.Duration(wait) * time.Second):
					continue
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
		}
		if resp.StatusCode >= 300 {
			return resp.Header, &apiError{Provider: provider, Status: resp.StatusCode, Body: string(data)}
		}
		if out != nil && len(bytes.TrimSpace(data)) > 0 {
			if err := json.Unmarshal(data, out); err != nil {
				return resp.Header, fmt.Errorf("%s: unexpected answer: %w", provider, err)
			}
		}
		return resp.Header, nil
	}
}

// relative is name inside zone as the APIs write it: "@" for the apex.
func relative(zone, name string) string {
	zone, name = clean(zone), clean(name)
	if name == zone {
		return "@"
	}
	return strings.TrimSuffix(name, "."+zone)
}

// toAPI writes a value in zone-file form, as both APIs take it: a TXT
// quoted (and split at 255 bytes), a host name with its dot.
func toAPI(typ, v string) string {
	switch strings.ToUpper(typ) {
	case "TXT":
		var parts []string
		for len(v) > 255 {
			parts = append(parts, strconv.Quote(v[:255]))
			v = v[255:]
		}
		return strings.Join(append(parts, strconv.Quote(v)), " ")
	case "CNAME":
		return clean(v) + "."
	}
	return v
}

// fromAPI reads a value back in the form the house compares.
func fromAPI(typ, v string) string {
	switch strings.ToUpper(typ) {
	case "TXT":
		var sb strings.Builder
		rest := strings.TrimSpace(v)
		if !strings.HasPrefix(rest, `"`) {
			return rest
		}
		for rest != "" {
			q, err := strconv.QuotedPrefix(rest)
			if err != nil {
				return v
			}
			s, _ := strconv.Unquote(q)
			sb.WriteString(s)
			rest = strings.TrimSpace(rest[len(q):])
		}
		return sb.String()
	case "CNAME":
		return clean(v)
	}
	return v
}
