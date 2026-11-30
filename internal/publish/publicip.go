package publish

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

// IPSources are asked in turn for the address this machine comes from,
// until one answers with a public IPv4 address. Each is a different
// company's, so one being down or blocked does not leave the ports door
// without an address. Cloudflare's trace went first and alone until the
// house stopped depending on Cloudflare: an installation that cannot reach
// it (a network that blocks it, an outage) published nothing.
//
// Cloudflare's is reached by address so it needs no DNS; the others name
// a host. Each answers over IPv4 because the A record is what this is
// for. Tests replace the list.
var IPSources = []IPSource{
	{URL: "https://1.1.1.1/cdn-cgi/trace", Prefix: "ip="},
	{URL: "https://api.ipify.org/"},
	{URL: "https://checkip.amazonaws.com/"},
	{URL: "https://ifconfig.me/ip"},
}

// IPSource is one service that tells a caller its address: the whole body
// is the address, or the line that starts with Prefix is.
type IPSource struct {
	URL    string
	Prefix string
}

// InterfaceAddrs lists the machine's own addresses; tests replace it.
var InterfaceAddrs = net.InterfaceAddrs

// DetectPublicIP asks the sources in turn which address this machine
// comes from. When none answers, a public IPv4 address on one of the
// machine's own interfaces is the answer: on a server with its address
// on the interface (most VPS) that is right without asking anyone, and
// behind a NAT there is none, so nothing wrong is published.
func DetectPublicIP(ctx context.Context) (string, error) {
	var errs []error
	for _, src := range IPSources {
		ip, err := askSource(ctx, src)
		if err == nil {
			return ip, nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", src.URL, err))
	}
	if ip := interfaceIP(); ip != "" {
		return ip, nil
	}
	return "", fmt.Errorf("no service said this machine's address, and no interface holds a public one: %w", errors.Join(errs...))
}

func askSource(ctx context.Context, src IPSource) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src.URL, nil)
	if err != nil {
		return "", err
	}
	resp, err := ipClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("answered %s", resp.Status)
	}
	sc := bufio.NewScanner(io.LimitReader(resp.Body, 8<<10))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if src.Prefix != "" {
			v, ok := strings.CutPrefix(line, src.Prefix)
			if !ok {
				continue
			}
			line = strings.TrimSpace(v)
		}
		if a, err := netip.ParseAddr(line); err == nil && a.Unmap().Is4() {
			return a.Unmap().String(), nil
		}
		if src.Prefix == "" {
			break
		}
	}
	return "", errors.New("the answer did not hold an IPv4 address")
}

// ipClient dials over IPv4 only: a machine with both would otherwise be
// told its IPv6 address by the services that answer on both, and an A
// record cannot hold it.
var ipClient = &http.Client{Transport: func() http.RoundTripper {
	t := http.DefaultTransport.(*http.Transport).Clone()
	d := &net.Dialer{Timeout: 10 * time.Second}
	t.DialContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
		return d.DialContext(ctx, "tcp4", addr)
	}
	return t
}()}

// interfaceIP is the first public IPv4 address of the machine's own
// interfaces, or "".
func interfaceIP() string {
	addrs, err := InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		pfx, err := netip.ParsePrefix(a.String())
		if err != nil {
			continue
		}
		ip := pfx.Addr().Unmap()
		if ip.Is4() && ip.IsGlobalUnicast() && !ip.IsPrivate() && !sharedSpace.Contains(ip) {
			return ip.String()
		}
	}
	return ""
}

// sharedSpace is carrier-grade NAT (RFC 6598): not private by netip's
// reckoning, and not reachable from the internet either.
var sharedSpace = netip.MustParsePrefix("100.64.0.0/10")
