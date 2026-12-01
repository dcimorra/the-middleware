package storage

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"time"
)

// webdavBackend is WebDAV over HTTPS with basic authentication: PUT, GET,
// DELETE, MKCOL for each folder, MOVE to land a file under its name, and
// PROPFIND with depth 1 to list.
type webdavBackend struct {
	d    Destination
	base *url.URL
	// HTTP is for tests.
	HTTP *http.Client
}

func newWebDAV(d Destination) *webdavBackend {
	scheme := "https"
	if d.HTTP {
		scheme = "http"
	}
	host := d.Host
	if d.Port > 0 {
		host = net.JoinHostPort(strings.Trim(d.Host, "[]"), strconv.Itoa(d.Port))
	}
	p := "/" + strings.Trim(d.Path, "/")
	return &webdavBackend{d: d, base: &url.URL{Scheme: scheme, Host: host, Path: p}, HTTP: &http.Client{Timeout: 0}}
}

func (w *webdavBackend) url(dir, name string, folder bool) string {
	u := *w.base
	u.Path = path.Join(w.base.Path, dir, name)
	if folder && !strings.HasSuffix(u.Path, "/") {
		u.Path += "/"
	}
	return u.String()
}

func (w *webdavBackend) do(ctx context.Context, method, u string, body io.Reader, size int64, hdr map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	if size >= 0 && body != nil {
		req.ContentLength = size
	}
	req.SetBasicAuth(w.d.User, w.d.Password)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	return w.HTTP.Do(req)
}

func httpErr(method string, resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	msg := strings.TrimSpace(string(b))
	if len(msg) > 200 {
		msg = msg[:200]
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("%s: %s: the server refused the user or the password", method, resp.Status)
	}
	return fmt.Errorf("%s: %s %s", method, resp.Status, msg)
}

func (w *webdavBackend) Put(ctx context.Context, dir, name, src string) error {
	if err := checkArgs(dir, name); err != nil {
		return err
	}
	for _, p := range mkdirs(strings.Trim(w.d.Path, "/"), dir) {
		u := *w.base
		u.Path = "/" + p + "/"
		resp, err := w.do(ctx, "MKCOL", u.String(), nil, -1, nil)
		if err != nil {
			return err
		}
		resp.Body.Close()
		// 201 made, 405 there already; anything else is the server's no.
		if resp.StatusCode/100 != 2 && resp.StatusCode != http.StatusMethodNotAllowed {
			return httpErr("MKCOL", resp)
		}
	}
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	part := "." + name + ".part"
	resp, err := w.do(ctx, http.MethodPut, w.url(dir, part, false), f, info.Size(), nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return httpErr("PUT", resp)
	}
	resp, err = w.do(ctx, "MOVE", w.url(dir, part, false), nil, -1, map[string]string{"Destination": w.url(dir, name, false), "Overwrite": "T"})
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return httpErr("MOVE", resp)
	}
	return nil
}

func (w *webdavBackend) Get(ctx context.Context, dir, name, dst string) error {
	if err := checkArgs(dir, name); err != nil {
		return err
	}
	resp, err := w.do(ctx, http.MethodGet, w.url(dir, name, false), nil, -1, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return httpErr("GET", resp)
	}
	return writeFile(dst, resp.Body)
}

func writeFile(dst string, r io.Reader) error {
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, r)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

type davMultistatus struct {
	Responses []struct {
		Href  string `xml:"href"`
		Props []struct {
			Status string `xml:"status"`
			Prop   struct {
				Length   string `xml:"getcontentlength"`
				Modified string `xml:"getlastmodified"`
				Type     struct {
					Collection *struct{} `xml:"collection"`
				} `xml:"resourcetype"`
			} `xml:"prop"`
		} `xml:"propstat"`
	} `xml:"response"`
}

const propfindBody = `<?xml version="1.0" encoding="utf-8"?><d:propfind xmlns:d="DAV:"><d:prop><d:resourcetype/><d:getcontentlength/><d:getlastmodified/></d:prop></d:propfind>`

func (w *webdavBackend) List(ctx context.Context, dir string) ([]Entry, error) {
	if err := checkArgs(dir, ""); err != nil {
		return nil, err
	}
	resp, err := w.do(ctx, "PROPFIND", w.url(dir, "", true), strings.NewReader(propfindBody), int64(len(propfindBody)), map[string]string{"Depth": "1", "Content-Type": "application/xml"})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return []Entry{}, nil
	}
	if resp.StatusCode != http.StatusMultiStatus && resp.StatusCode != http.StatusOK {
		return nil, httpErr("PROPFIND", resp)
	}
	var ms davMultistatus
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&ms); err != nil {
		return nil, fmt.Errorf("PROPFIND: %w", err)
	}
	var es []Entry
	for _, r := range ms.Responses {
		href, err := url.PathUnescape(r.Href)
		if err != nil {
			href = r.Href
		}
		if u, err := url.Parse(href); err == nil && u.Path != "" {
			href = u.Path
		}
		if strings.HasSuffix(href, "/") {
			continue // the folder itself, or one in it
		}
		e := Entry{Name: path.Base(href), Size: -1}
		folder := false
		for _, ps := range r.Props {
			if !strings.Contains(ps.Status, " 200") && ps.Status != "" {
				continue
			}
			if ps.Prop.Type.Collection != nil {
				folder = true
			}
			if ps.Prop.Length != "" {
				e.Size, _ = strconv.ParseInt(ps.Prop.Length, 10, 64)
			}
			if ps.Prop.Modified != "" {
				e.MTime, _ = time.Parse(http.TimeFormat, ps.Prop.Modified)
			}
		}
		if !folder {
			es = append(es, e)
		}
	}
	return sortEntries(es), nil
}

func (w *webdavBackend) Delete(ctx context.Context, dir, name string) error {
	if err := checkArgs(dir, name); err != nil {
		return err
	}
	resp, err := w.do(ctx, http.MethodDelete, w.url(dir, name, false), nil, -1, nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode/100 == 2 {
		return nil
	}
	return httpErr("DELETE", resp)
}
