package storage

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
)

// s3Backend is the S3 API with Signature Version 4, which AWS and every
// S3-compatible store speak (Hetzner Object Storage, Backblaze B2,
// Cloudflare R2, Wasabi, MinIO, Scaleway, OVH…). A PUT is whole or not
// there, so a file goes straight to its name; a copy is one PUT, which
// S3 takes up to 5 GB.
type s3Backend struct {
	d Destination
	// HTTP and Now are for tests.
	HTTP *http.Client
	Now  func() time.Time
}

// maxSinglePut is S3's limit for one PUT.
const maxSinglePut = 5 << 30

func newS3(d Destination) *s3Backend {
	return &s3Backend{d: d, HTTP: &http.Client{}, Now: time.Now}
}

func (s *s3Backend) region() string {
	if s.d.Region == "" {
		return "us-east-1"
	}
	return s.d.Region
}

// key is the object's key: the destination's folder, dir and name.
func (s *s3Backend) key(dir, name string) string {
	return strings.TrimPrefix(path.Join(strings.Trim(s.d.Path, "/"), dir, name), "/")
}

// endpoint is the URL of an object (key) or of the bucket (key "").
func (s *s3Backend) endpoint(key string, query url.Values) *url.URL {
	scheme := "https"
	if s.d.HTTP {
		scheme = "http"
	}
	host := s.d.Host
	if s.d.Port > 0 {
		host = net.JoinHostPort(strings.Trim(s.d.Host, "[]"), strconv.Itoa(s.d.Port))
	}
	u := &url.URL{Scheme: scheme, Host: host, Path: "/" + key}
	if s.d.PathStyle {
		u.Path = "/" + s.d.Bucket + "/" + key
	} else {
		u.Host = s.d.Bucket + "." + host
	}
	// The path as SigV4 encodes it, sent as it was signed: Go's own
	// escaping keeps "+" and "@", which the signature encodes.
	u.RawPath = uriEncode(u.Path, false)
	if query != nil {
		u.RawQuery = query.Encode()
	}
	return u
}

func (s *s3Backend) do(ctx context.Context, method string, u *url.URL, body io.Reader, size int64, payloadHash string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.ContentLength = size
	}
	if payloadHash == "" {
		payloadHash = emptySHA256
	}
	sign(req, s.d.User, s.d.Password, s.region(), "s3", payloadHash, s.Now().UTC())
	return s.HTTP.Do(req)
}

const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// sign adds Signature Version 4 to req (AWS's documented algorithm:
// canonical request, string to sign, a key derived from the date, the
// region and the service).
func sign(req *http.Request, access, secret, region, service, payloadHash string, now time.Time) {
	amzDate := now.Format("20060102T150405Z")
	day := now.Format("20060102")
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	host := req.URL.Host
	req.Host = host

	headers := map[string]string{"host": host}
	for k, v := range req.Header {
		lk := strings.ToLower(k)
		if lk == "x-amz-date" || lk == "x-amz-content-sha256" || lk == "content-type" || strings.HasPrefix(lk, "x-amz-") {
			headers[lk] = strings.TrimSpace(strings.Join(v, ","))
		}
	}
	names := make([]string, 0, len(headers))
	for k := range headers {
		names = append(names, k)
	}
	sort.Strings(names)
	var canonHeaders strings.Builder
	for _, k := range names {
		canonHeaders.WriteString(k + ":" + headers[k] + "\n")
	}
	signed := strings.Join(names, ";")

	canonical := strings.Join([]string{
		req.Method,
		uriEncode(req.URL.Path, false),
		canonicalQuery(req.URL.Query()),
		canonHeaders.String(),
		signed,
		payloadHash,
	}, "\n")
	scope := day + "/" + region + "/" + service + "/aws4_request"
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hexSHA256([]byte(canonical))
	k := hmacSHA256([]byte("AWS4"+secret), day)
	k = hmacSHA256(k, region)
	k = hmacSHA256(k, service)
	k = hmacSHA256(k, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(k, toSign))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+access+"/"+scope+", SignedHeaders="+signed+", Signature="+sig)
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

func hexSHA256(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// uriEncode is SigV4's encoding: every byte but A-Z a-z 0-9 - _ . ~
// percent-encoded, upper case, and "/" kept in a path.
func uriEncode(s string, encodeSlash bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		case c == '/' && !encodeSlash:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func canonicalQuery(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vs := append([]string(nil), q[k]...)
		sort.Strings(vs)
		for _, v := range vs {
			parts = append(parts, uriEncode(k, true)+"="+uriEncode(v, true))
		}
	}
	return strings.Join(parts, "&")
}

func (s *s3Backend) Put(ctx context.Context, dir, name, src string) error {
	if err := checkArgs(dir, name); err != nil {
		return err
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
	if info.Size() > maxSinglePut {
		return fmt.Errorf("s3: %d bytes is over the 5 GB one upload takes", info.Size())
	}
	// The payload's hash is signed: read once to hash, once to send.
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	resp, err := s.do(ctx, http.MethodPut, s.endpoint(s.key(dir, name), nil), f, info.Size(), hex.EncodeToString(h.Sum(nil)))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return s3Err("PUT", resp)
	}
	return nil
}

type s3Error struct {
	Code    string `xml:"Code"`
	Message string `xml:"Message"`
}

func s3Err(method string, resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var e s3Error
	if xml.Unmarshal(raw, &e) == nil && e.Code != "" {
		return fmt.Errorf("%s: %s: %s %s", method, resp.Status, e.Code, e.Message)
	}
	return fmt.Errorf("%s: %s", method, resp.Status)
}

func (s *s3Backend) Get(ctx context.Context, dir, name, dst string) error {
	if err := checkArgs(dir, name); err != nil {
		return err
	}
	resp, err := s.do(ctx, http.MethodGet, s.endpoint(s.key(dir, name), nil), nil, 0, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return s3Err("GET", resp)
	}
	return writeFile(dst, resp.Body)
}

type s3List struct {
	Contents []struct {
		Key          string `xml:"Key"`
		Size         int64  `xml:"Size"`
		LastModified string `xml:"LastModified"`
	} `xml:"Contents"`
	IsTruncated           bool   `xml:"IsTruncated"`
	NextContinuationToken string `xml:"NextContinuationToken"`
}

func (s *s3Backend) List(ctx context.Context, dir string) ([]Entry, error) {
	if err := checkArgs(dir, ""); err != nil {
		return nil, err
	}
	prefix := s.key(dir, "")
	if prefix != "" {
		prefix += "/"
	}
	var es []Entry
	token := ""
	for page := 0; page < 100; page++ {
		q := url.Values{"list-type": {"2"}, "prefix": {prefix}, "delimiter": {"/"}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		resp, err := s.do(ctx, http.MethodGet, s.endpoint("", q), nil, 0, "")
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			err := s3Err("LIST", resp)
			resp.Body.Close()
			return nil, err
		}
		var l s3List
		err = xml.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&l)
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("LIST: %w", err)
		}
		for _, c := range l.Contents {
			name := strings.TrimPrefix(c.Key, prefix)
			if name == "" || strings.Contains(name, "/") {
				continue
			}
			at, _ := time.Parse(time.RFC3339, c.LastModified)
			es = append(es, Entry{Name: name, Size: c.Size, MTime: at})
		}
		if !l.IsTruncated || l.NextContinuationToken == "" {
			break
		}
		token = l.NextContinuationToken
	}
	return sortEntries(es), nil
}

func (s *s3Backend) Delete(ctx context.Context, dir, name string) error {
	if err := checkArgs(dir, name); err != nil {
		return err
	}
	resp, err := s.do(ctx, http.MethodDelete, s.endpoint(s.key(dir, name), nil), nil, 0, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 == 2 || resp.StatusCode == http.StatusNotFound {
		return nil
	}
	return s3Err("DELETE", resp)
}
