package geoip

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const sample = `# a comment
1.0.0.0,1.0.0.255,AU
1.0.1.0,1.0.3.255,CN
1.0.4.0,1.0.7.255,AU
2.0.0.0,2.15.255.255,FR
10.0.0.0,10.255.255.255,ZZ
"5.5.0.0","5.5.255.255","es"
not,a,line
2001:200::,2001:200:ffff:ffff:ffff:ffff:ffff:ffff,JP
2a00:1450::,2a00:1450:ffff:ffff:ffff:ffff:ffff:ffff,US
2a00:1451::,2a00:1451:ffff:ffff:ffff:ffff:ffff:ffff,US
`

func gz(s string) []byte {
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	_, _ = w.Write([]byte(s))
	_ = w.Close()
	return b.Bytes()
}

func TestATableAnswersByRangeAndKnowsNothingOfPrivateAddresses(t *testing.T) {
	for name, raw := range map[string][]byte{"plain": []byte(sample), "gzip": gz(sample)} {
		tb, err := Parse(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		cases := map[string]string{
			"1.0.0.0": "AU", "1.0.0.255": "AU", "1.0.2.7": "CN", "1.0.7.255": "AU",
			"1.0.8.0": "", "2.10.1.1": "FR", "0.0.0.1": "", "10.1.2.3": "",
			"5.5.1.1": "ES", "255.255.255.255": "", "::ffff:2.0.0.1": "FR",
			"2001:200::1": "JP", "2a00:1450:4003::1": "US", "2a00:1451:9::": "US",
			"2a00:1452::": "", "::1": "",
		}
		for ip, want := range cases {
			if got := tb.Lookup(netip.MustParseAddr(ip)); got != want {
				t.Errorf("%s: %s is %q, want %q", name, ip, got, want)
			}
		}
		// The two US blocks touch and become one; the AU ones do not.
		if tb.Ranges() != 7 {
			t.Errorf("%s: %d ranges after merging, want 7", name, tb.Ranges())
		}
	}
}

func TestAPageThatIsNotATableIsRefused(t *testing.T) {
	if _, err := Parse(strings.NewReader("<html><body>Not found</body></html>")); !errors.Is(err, ErrEmpty) {
		t.Fatalf("got %v", err)
	}
}

func TestCountryIsEmptyWithoutATable(t *testing.T) {
	Use(nil)
	t.Cleanup(func() { Use(nil) })
	if c := Country(net.ParseIP("1.0.0.1")); c != "" {
		t.Fatalf("got %q", c)
	}
	tb, _ := Parse(strings.NewReader(sample))
	Use(tb)
	if c := Country(net.ParseIP("1.0.0.1")); c != "AU" {
		t.Fatalf("got %q", c)
	}
}

// server serves months by name and counts what it was asked.
func server(t *testing.T, months map[string]string) (*httptest.Server, *atomic.Int32) {
	var n atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		m := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/"), ".csv.gz")
		body, ok := months[m]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(gz(body))
	}))
	t.Cleanup(s.Close)
	return s, &n
}

func updater(t *testing.T, dir string, s *httptest.Server, now time.Time) *Updater {
	t.Cleanup(func() { Use(nil) })
	return &Updater{
		Dir: dir, Client: s.Client(), MinRanges: 1,
		URL: func(m string) string { return s.URL + "/" + m + ".csv.gz" },
		Now: func() time.Time { return now },
	}
}

func TestTheMonthIsDownloadedKeptOnDiskAndLoadedAfterARestart(t *testing.T) {
	Use(nil)
	dir := t.TempDir()
	s, asked := server(t, map[string]string{"2026-11": sample})
	u := updater(t, dir, s, time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
	if err := u.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c := Country(net.ParseIP("2.1.1.1")); c != "FR" {
		t.Fatalf("not in use after the download: %q", c)
	}
	if st := u.Status(); st.Month != "2026-11" || st.Ranges != 7 || st.Error != "" || st.Credit == "" {
		t.Fatalf("status %+v", st)
	}
	// Same month: nothing is asked again.
	before := asked.Load()
	if err := u.Check(context.Background()); err != nil || asked.Load() != before {
		t.Fatalf("asked again within the month (%v)", err)
	}
	// A restart reads the disk, with no network at all.
	Use(nil)
	u2 := &Updater{Dir: dir, Now: u.Now}
	if err := u2.Load(); err != nil {
		t.Fatal(err)
	}
	if tb := Current(); tb == nil || tb.Month != "2026-11" || Country(net.ParseIP("1.0.2.1")) != "CN" {
		t.Fatalf("the restart lost the table: %+v", tb)
	}
}

func TestTheFirstDaysOfAMonthTakeThePreviousOne(t *testing.T) {
	Use(nil)
	s, _ := server(t, map[string]string{"2026-11": sample})
	u := updater(t, t.TempDir(), s, time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC))
	if err := u.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if tb := Current(); tb == nil || tb.Month != "2026-11" {
		t.Fatalf("got %+v", tb)
	}
	// December still not out: no error to show, last month stays.
	if err := u.Check(context.Background()); err != nil || u.Status().Error != "" {
		t.Fatalf("a month not out yet showed as a fault: %v / %q", err, u.Status().Error)
	}
}

func TestAFailedDownloadKeepsTheTableInUse(t *testing.T) {
	Use(nil)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, FileName), gz(sample), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC)
	_ = os.Chtimes(filepath.Join(dir, FileName), old, old)
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "<html>busy</html>")
	}))
	t.Cleanup(bad.Close)
	u := updater(t, dir, bad, time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC))
	if err := u.Load(); err != nil {
		t.Fatal(err)
	}
	// A file dropped by hand counts as the month it was written in.
	if Current().Month != "2026-10" {
		t.Fatalf("month %q", Current().Month)
	}
	if err := u.Check(context.Background()); err == nil {
		t.Fatal("a page that is not a table was taken")
	}
	if c := Country(net.ParseIP("1.0.0.9")); c != "AU" {
		t.Fatalf("the table in use was lost: %q", c)
	}
	if u.Status().Error == "" {
		t.Fatal("the failure is not shown")
	}
	raw, _ := os.ReadFile(filepath.Join(dir, FileName))
	if !bytes.Equal(raw, gz(sample)) {
		t.Fatal("the file on disk was overwritten by the bad download")
	}
}

func TestTooFewRangesIsNotTheTable(t *testing.T) {
	Use(nil)
	s, _ := server(t, map[string]string{"2026-11": "1.0.0.0,1.0.0.255,AU\n"})
	u := updater(t, t.TempDir(), s, time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC))
	u.MinRanges = 100
	if err := u.Check(context.Background()); err == nil || Current() != nil {
		t.Fatalf("a one-line table was taken (%v)", err)
	}
}

// A month of DB-IP is about half a million lines; reading it is paid once
// at start, before the first request, and must stay a matter of a second
// or so.
func BenchmarkParseAMonth(b *testing.B) {
	var sb strings.Builder
	for i := 0; i < 500000; i++ {
		a := uint32(i) << 8
		fmt.Fprintf(&sb, "%d.%d.%d.0,%d.%d.%d.255,%c%c\n", a>>24, a>>16&255, a>>8&255, a>>24, a>>16&255, a>>8&255, 'A'+i%26, 'A'+i/26%26)
	}
	raw := gz(sb.String())
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := Parse(bytes.NewReader(raw)); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkLookup(b *testing.B) {
	tb, _ := Parse(strings.NewReader(sample))
	a := netip.MustParseAddr("2.10.1.1")
	for i := 0; i < b.N; i++ {
		_ = tb.Lookup(a)
	}
}
