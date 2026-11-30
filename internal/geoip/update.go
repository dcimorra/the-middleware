package geoip

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/dcimorra/the-middleware/internal/fsx"
)

// FileName is the table on disk, under the updater's Dir. An operator
// whose machine cannot reach db-ip.com puts the file there by hand
// (DB-IP's dbip-country-lite-YYYY-MM.csv.gz renamed, or any
// "start,end,CC" list) and restarts. It counts as the month it was
// written in, and is replaced only by a newer month that downloads.
const FileName = "country.csv.gz"

const stateName = "state.json"

// Source is where a month's table is downloaded from. DB-IP publishes
// the lite edition at the start of each month under the month's name,
// and the previous one stays up a while: on the first days of a month
// the new name may not exist yet, so the updater asks for the previous
// one too.
func Source(month string) string {
	return "https://download.db-ip.com/free/dbip-country-lite-" + month + ".csv.gz"
}

// Credit is the attribution the licence (CC BY 4.0) asks for, shown by
// the panel wherever it shows a country the table gave.
const (
	CreditText = "IP Geolocation by DB-IP"
	CreditURL  = "https://db-ip.com"
)

// Status is what the panel shows about the table: which month, how many
// ranges, when it was last tried and what went wrong.
type Status struct {
	Month   string    `json:"month,omitempty"`
	Ranges  int       `json:"ranges"`
	Loaded  time.Time `json:"loaded,omitzero"`
	Checked time.Time `json:"checked,omitzero"`
	Error   string    `json:"error,omitempty"`
	Credit  string    `json:"credit"`
	URL     string    `json:"credit_url"`
}

type state struct {
	Month   string    `json:"month"`
	Fetched time.Time `json:"fetched"`
}

// Updater keeps the table on disk current and in use. It loads what is
// on disk at once, so a restart has countries from its first request,
// and then asks for a new month on start and every Every after that,
// downloading only when the month on disk is not this one.
type Updater struct {
	Dir string
	// Client is the HTTP client; nil uses one with timeouts and the
	// environment's proxy.
	Client *http.Client
	// URL names a month's file; nil is Source.
	URL func(month string) string
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// Every is how often to look; 0 is six hours. A month changes once,
	// but a machine that was offline on the first should not wait a day.
	Every time.Duration
	// Delay is the wait before the first check; 0 is a minute.
	Delay time.Duration
	// MinRanges refuses a download with fewer ranges than this: DB-IP's
	// table has hundreds of thousands, and a few hundred means a page
	// that was not the table. 0 is 10000.
	MinRanges int
	// Log is told what happened, for the events bus; may be nil.
	Log func(level, msg string)

	mu      sync.Mutex
	checked time.Time
	lastErr string
}

var defaultClient = &http.Client{
	Timeout:   5 * time.Minute,
	Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, ResponseHeaderTimeout: 30 * time.Second},
}

// maxDownload bounds what is read: DB-IP's lite country file is a few
// megabytes compressed, and a server answering forever must not fill the
// memory of the machine that serves every site.
const maxDownload = 64 << 20

func (u *Updater) now() time.Time {
	if u.Now != nil {
		return u.Now()
	}
	return time.Now()
}

func (u *Updater) log(level, msg string) {
	if u.Log != nil {
		u.Log(level, msg)
	}
}

// Load puts the table on disk in use, if there is one. It is called before
// the first request, so its cost (a second or so for a full month) is
// paid at start, not by a visitor.
func (u *Updater) Load() error {
	path := filepath.Join(u.Dir, FileName)
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	t, err := Parse(f)
	if err != nil {
		return err
	}
	var st state
	if fsx.ReadJSON(filepath.Join(u.Dir, stateName), &st) == nil && st.Month != "" {
		t.Month = st.Month
	} else if fi, err := f.Stat(); err == nil {
		t.Month = fi.ModTime().UTC().Format("2006-01")
	}
	t.Loaded = u.now()
	Use(t)
	return nil
}

// Run checks a minute after it starts (a restart is busy enough, and a
// house started for a moment, a test's, never reaches out) and then every
// Every until ctx ends. Load is the caller's, before the first request:
// Run starts when the doors are already open.
func (u *Updater) Run(ctx context.Context) {
	every := u.Every
	if every <= 0 {
		every = 6 * time.Hour
	}
	wait := u.Delay
	if wait <= 0 {
		wait = time.Minute
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		_ = u.Check(ctx)
		wait = every
	}
}

// Check downloads this month's table when the one in use is from another
// month (or there is none), and puts it in use. A failure keeps the table
// in use: last month's countries are far better than none.
func (u *Updater) Check(ctx context.Context) error {
	now := u.now().UTC()
	month := now.Format("2006-01")
	if t := Current(); t != nil && t.Month == month {
		u.done(nil)
		return nil
	}
	prev := now.AddDate(0, 0, -now.Day()).Format("2006-01")
	tryMonths := []string{month, prev}
	// Already holding last month and this one is not out yet: only this
	// month is worth asking for.
	if t := Current(); t != nil && t.Month == prev {
		tryMonths = []string{month}
	}
	var err error
	for _, m := range tryMonths {
		var t *Table
		var raw []byte
		t, raw, err = u.fetch(ctx, m)
		if err != nil {
			continue
		}
		if werr := fsx.WriteAtomic(filepath.Join(u.Dir, FileName), raw, 0o644); werr != nil {
			u.log("warn", "the country table could not be saved: "+werr.Error())
		} else {
			_ = fsx.WriteJSON(filepath.Join(u.Dir, stateName), state{Month: m, Fetched: now}, 0o644)
		}
		t.Month = m
		t.Loaded = u.now()
		Use(t)
		u.log("", fmt.Sprintf("country table %s in use: %d ranges", m, t.Ranges()))
		u.done(nil)
		return nil
	}
	if Current() == nil {
		u.log("warn", "no country table yet, countries come only from Cloudflare: "+err.Error())
	} else if errors.Is(err, errNotYet) {
		// Last month's table in use and this month's not out: that is
		// the first days of every month, not a fault to show.
		err = nil
	}
	u.done(err)
	return err
}

func (u *Updater) done(err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.checked = u.now()
	u.lastErr = ""
	if err != nil {
		u.lastErr = err.Error()
	}
}

var errNotYet = errors.New("not published yet")

func (u *Updater) fetch(ctx context.Context, month string) (*Table, []byte, error) {
	src := Source
	if u.URL != nil {
		src = u.URL
	}
	client := u.Client
	if client == nil {
		client = defaultClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src(month), nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", "the-middleware")
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", month, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil, fmt.Errorf("%s: %w", month, errNotYet)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("%s: %s", month, resp.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxDownload+1))
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", month, err)
	}
	if len(raw) > maxDownload {
		return nil, nil, fmt.Errorf("%s: larger than %d MB", month, maxDownload>>20)
	}
	t, err := Parse(bytes.NewReader(raw))
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", month, err)
	}
	min := u.MinRanges
	if min <= 0 {
		min = 10000
	}
	if t.Ranges() < min {
		return nil, nil, fmt.Errorf("%s: only %d ranges, not the table", month, t.Ranges())
	}
	return t, raw, nil
}

// Status is the table in use and the last check.
func (u *Updater) Status() Status {
	s := Status{Credit: CreditText, URL: CreditURL}
	if t := Current(); t != nil {
		s.Month, s.Ranges, s.Loaded = t.Month, t.Ranges(), t.Loaded
	}
	if u != nil {
		u.mu.Lock()
		s.Checked, s.Error = u.checked, u.lastErr
		u.mu.Unlock()
	}
	return s
}
