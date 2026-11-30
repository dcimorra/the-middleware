package publish

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func swapSources(t *testing.T, src []IPSource, addrs []net.Addr) {
	t.Helper()
	old, oldAddrs, oldClient := IPSources, InterfaceAddrs, ipClient
	IPSources = src
	InterfaceAddrs = func() ([]net.Addr, error) { return addrs, nil }
	ipClient = http.DefaultClient
	t.Cleanup(func() { IPSources, InterfaceAddrs, ipClient = old, oldAddrs, oldClient })
}

func cidr(s string) net.Addr {
	ip, n, _ := net.ParseCIDR(s)
	n.IP = ip
	return n
}

// Cloudflare's trace being down (or blocked) used to leave the ports door
// with no address: the next service answers.
func TestWhenOneServiceIsDownTheNextSaysTheAddress(t *testing.T) {
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "no", 503) }))
	defer down.Close()
	trace := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("fl=1\nh=x\nip=203.0.113.7\nts=1\n"))
	}))
	defer trace.Close()
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("198.51.100.4\n")) }))
	defer plain.Close()

	swapSources(t, []IPSource{{URL: down.URL}, {URL: plain.URL}, {URL: trace.URL, Prefix: "ip="}}, nil)
	if ip, err := DetectPublicIP(context.Background()); err != nil || ip != "198.51.100.4" {
		t.Fatalf("got %q, %v", ip, err)
	}
	swapSources(t, []IPSource{{URL: trace.URL, Prefix: "ip="}}, nil)
	if ip, err := DetectPublicIP(context.Background()); err != nil || ip != "203.0.113.7" {
		t.Fatalf("trace: got %q, %v", ip, err)
	}
}

// With no service reachable, a public address on the machine's own
// interface is the answer, and a private one (behind a NAT) never is.
func TestWithNoServiceTheInterfaceAnswersOnlyWhenItsAddressIsPublic(t *testing.T) {
	swapSources(t, []IPSource{{URL: "http://127.0.0.1:1/"}}, []net.Addr{cidr("127.0.0.1/8"), cidr("10.0.0.5/24"), cidr("100.70.1.1/10"), cidr("203.0.113.9/24")})
	if ip, err := DetectPublicIP(context.Background()); err != nil || ip != "203.0.113.9" {
		t.Fatalf("got %q, %v", ip, err)
	}
	swapSources(t, []IPSource{{URL: "http://127.0.0.1:1/"}}, []net.Addr{cidr("10.0.0.5/24"), cidr("192.168.1.2/24")})
	if ip, err := DetectPublicIP(context.Background()); err == nil {
		t.Fatalf("published a private address: %q", ip)
	}
}

// A service that answers something else (a captive portal's page, an
// IPv6 address) is not believed.
func TestAnAnswerThatIsNotAnIPv4AddressIsNotBelieved(t *testing.T) {
	v6 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("2001:db8::1")) }))
	defer v6.Close()
	html := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("<html>login</html>")) }))
	defer html.Close()
	swapSources(t, []IPSource{{URL: v6.URL}, {URL: html.URL}}, nil)
	if ip, err := DetectPublicIP(context.Background()); err == nil {
		t.Fatalf("believed %q", ip)
	}
}
