package main

// This file signs outbound posts and keeps remote HTTP policy in one place.
// Tweet delivery in activitypub.go and key lookups in activitypub_verify.go
// use the same rules for destinations, redirects, and response sizes.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/go-ap/httpsig"
)

const maxRemoteBodyBytes = 1 << 20 // 1 MiB

func signedPost(ctx context.Context, inboxURL string, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, "POST", inboxURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/activity+json")
	req.Header.Set("Accept", "application/activity+json")

	sum := sha256.Sum256(body)
	req.Header.Set("Digest", "SHA-256="+base64.StdEncoding.EncodeToString(sum[:]))
	req.Header.Set("Date", time.Now().UTC().Format(http.TimeFormat))
	req.Host = req.URL.Host
	req.Header.Set("Host", req.URL.Host)

	headersToSign := []string{"(request-target)", "host", "date", "digest"}
	signer := httpsig.NewSigner(KeyID, apubPrivateKey, httpsig.RSASHA256, headersToSign)
	if err := signer.Sign(req); err != nil {
		return fmt.Errorf("failed to sign request: %w", err)
	}

	resp, err := outboundHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return fmt.Errorf("deliver %s: status %d: %s", inboxURL, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

func urlOrigin(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	port := u.Port()
	if port == "" {
		switch scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

func sameOrigin(a, b string) bool {
	oa := urlOrigin(a)
	ob := urlOrigin(b)
	return oa != "" && oa == ob
}

var blockedIPPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // RFC 1122 "this network"
	netip.MustParsePrefix("100.64.0.0/10"),   // RFC 6598 shared address space (CGNAT)
	netip.MustParsePrefix("192.0.0.0/24"),    // RFC 6890 IETF protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // RFC 5737 TEST-NET-1
	netip.MustParsePrefix("198.18.0.0/15"),   // RFC 2544 benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // RFC 5737 TEST-NET-2
	netip.MustParsePrefix("203.0.113.0/24"),  // RFC 5737 TEST-NET-3
	netip.MustParsePrefix("240.0.0.0/4"),     // RFC 1112 reserved
	netip.MustParsePrefix("100::/64"),        // RFC 6666 discard-only
	netip.MustParsePrefix("2001:db8::/32"),   // RFC 3849 documentation
	netip.MustParsePrefix("64:ff9b::/96"),    // RFC 6052 NAT64 well-known
	netip.MustParsePrefix("64:ff9b:1::/48"),  // RFC 8215 NAT64 local-use
	netip.MustParsePrefix("fec0::/10"),       // RFC 3879 deprecated site-local
}

func isPublicIP(ip netip.Addr) bool {
	if !ip.IsValid() || ip.Zone() != "" {
		return false
	}
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	for _, pfx := range blockedIPPrefixes {
		if pfx.Contains(ip) {
			return false
		}
	}
	return true
}

var localPublicHosts = []string{
	inboxHost,
	"nownownow.com",
	"sivers.org",
}

// Collected at init before OpenBSD pledge() restricts interface enumeration.
var localPublicIPs = collectLocalPublicIPs()

func collectLocalPublicIPs() map[netip.Addr]struct{} {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	res := make(map[netip.Addr]struct{})
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip == nil {
			continue
		}
		if addr, ok := netip.AddrFromSlice(ip); ok {
			addr = addr.Unmap()
			if isPublicIP(addr) {
				res[addr] = struct{}{}
			}
		}
	}
	return res
}

func isAllowedRemoteIP(ip netip.Addr) bool {
	if !isPublicIP(ip) {
		return false
	}
	_, isLocal := localPublicIPs[ip.Unmap()]
	return !isLocal
}

func isBlockedHostname(host string) bool {
	h := strings.TrimRight(strings.ToLower(host), ".")
	if h == "" || h == "localhost" ||
		strings.HasSuffix(h, ".localhost") ||
		strings.HasSuffix(h, ".local") ||
		strings.HasSuffix(h, ".internal") {
		return true
	}
	for _, localHost := range localPublicHosts {
		if h == localHost || strings.HasSuffix(h, "."+localHost) {
			return true
		}
	}
	return false
}

func validateRemoteURL(rawURL string) (*url.URL, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("parse url: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return nil, fmt.Errorf("scheme %q is not https", u.Scheme)
	}
	if u.Opaque != "" {
		return nil, fmt.Errorf("opaque url not allowed")
	}
	if u.User != nil {
		return nil, fmt.Errorf("userinfo not allowed in url")
	}
	host := u.Hostname()
	if host == "" {
		return nil, fmt.Errorf("missing host")
	}
	if p := u.Port(); p != "" && p != "443" {
		return nil, fmt.Errorf("port %q not allowed", p)
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if !isAllowedRemoteIP(ip) {
			return nil, fmt.Errorf("IP %s not allowed", ip)
		}
		return u, nil
	}
	if isBlockedHostname(host) {
		return nil, fmt.Errorf("host %q not allowed", host)
	}
	return u, nil
}

type netIPResolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

var errResponseBodyTooLarge = errors.New("remote response body too large")

type limitedReadCloser struct {
	rc        io.ReadCloser
	remaining int64
}

func (l *limitedReadCloser) Read(p []byte) (int, error) {
	if l.remaining <= 0 {
		var probe [1]byte
		n, err := l.rc.Read(probe[:])
		if n > 0 {
			return 0, errResponseBodyTooLarge
		}
		if err == nil {
			return 0, nil
		}
		return 0, err
	}
	if int64(len(p)) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.rc.Read(p)
	l.remaining -= int64(n)
	return n, err
}

func (l *limitedReadCloser) Close() error {
	return l.rc.Close()
}

type safeRoundTripper struct {
	base http.RoundTripper
}

func (rt *safeRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL == nil {
		return nil, fmt.Errorf("missing request url")
	}
	if _, err := validateRemoteURL(req.URL.String()); err != nil {
		return nil, err
	}
	resp, err := rt.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = &limitedReadCloser{rc: resp.Body, remaining: maxRemoteBodyBytes}
	return resp, nil
}

func disallowRedirects(_ *http.Request, _ []*http.Request) error {
	return fmt.Errorf("redirects are not allowed")
}

func safeDialContext(dialer *net.Dialer, resolver netIPResolver) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("invalid dial address %q: %w", addr, err)
		}
		if port != "443" {
			return nil, fmt.Errorf("blocked connection to non-443 port %q", port)
		}
		if ip, err := netip.ParseAddr(host); err == nil {
			if !isAllowedRemoteIP(ip) {
				return nil, fmt.Errorf("blocked connection to disallowed IP %s", ip)
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
		}
		if isBlockedHostname(host) {
			return nil, fmt.Errorf("blocked connection to host %q", host)
		}
		ips, err := resolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("no IP addresses resolved for host %q", host)
		}
		for _, ip := range ips {
			if !isAllowedRemoteIP(ip) {
				return nil, fmt.Errorf("blocked connection to host %q resolving to disallowed IP %s", host, ip)
			}
		}
		var lastErr error
		for _, ip := range ips {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		return nil, lastErr
	}
}

func newSafeTransport(resolver netIPResolver) http.RoundTripper {
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.Proxy = nil
	base.DialContext = safeDialContext(dialer, resolver)
	return &safeRoundTripper{base: base}
}
