// Package downloadhttp restricts requests for media URLs supplied by clients and music providers.
package downloadhttp

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"

	"github.com/gabriel-vasile/mimetype"
)

type transport struct {
	hosts []string
	next  http.RoundTripper
}

func NewClient(hosts []string) *http.Client {
	base := http.DefaultTransport.(*http.Transport).Clone()
	// A proxy would resolve the target independently of the checked dialer.
	base.Proxy = nil
	// Concurrent audio ranges need independent connections to the CDN.
	base.ForceAttemptHTTP2 = false
	base.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	if base.TLSClientConfig == nil {
		base.TLSClientConfig = &tls.Config{}
	}
	base.TLSClientConfig.NextProtos = []string{"http/1.1"}
	dialer := &net.Dialer{
		Timeout: 30 * time.Second, KeepAlive: 30 * time.Second,
		ControlContext: func(_ context.Context, _, address string, _ syscall.RawConn) error {
			// net.Dialer calls this for each resolved IP, immediately before connect.
			peer, err := netip.ParseAddrPort(address)
			if err != nil || !publicIP(peer.Addr()) {
				return errors.New("download address is not publicly routable")
			}
			return nil
		},
	}
	base.DialContext = dialer.DialContext
	return &http.Client{Transport: &transport{hosts: hosts, next: base}}
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	// http.Client invokes RoundTrip for the original request and each redirect.
	if err := ValidateURL(req.URL, t.hosts); err != nil {
		return nil, err
	}
	return t.next.RoundTrip(req)
}

func ValidateURL(u *url.URL, hosts []string) error {
	if (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Hostname() == "" {
		return errors.New("download URL must use HTTP(S) with a host and no credentials")
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if ip, err := netip.ParseAddr(host); err == nil && !publicIP(ip) {
		return errors.New("download address is not publicly routable")
	}
	for _, rule := range hosts {
		rule = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(rule), "."))
		if rule != "" && (host == rule || (strings.HasPrefix(rule, "*.") && strings.HasSuffix(host, rule[1:]))) {
			return nil
		}
	}
	return fmt.Errorf("download host %q is not allowed", host)
}

// IsGlobalUnicast also includes special-use addresses that must not be dialed.
var reserved = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}

var globalIPv6 = netip.MustParsePrefix("2000::/3")

func publicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" || (ip.Is6() && !globalIPv6.Contains(ip)) {
		return false
	}
	for _, prefix := range reserved {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}

// ErrInvalidCover means the CDN supplied an unusable response body, not a transport error.
var ErrInvalidCover = errors.New("invalid cover image")

func DownloadCover(ctx context.Context, client *http.Client, rawURL, referer string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "image/avif,image/webp,image/apng,image/*,*/*;q=0.8")
	if referer != "" {
		req.Header.Set("Referer", referer)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cover download returned HTTP %d", resp.StatusCode)
	}
	const maxBytes = 32 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || len(data) > maxBytes {
		return nil, fmt.Errorf("%w: empty or exceeds 32 MiB", ErrInvalidCover)
	}
	// Some CDNs serve HTML error pages with HTTP 200, even with an image
	// Content-Type. Reject them here so optional artwork cannot fail tagging.
	if mime := mimetype.Detect(data).String(); !strings.HasPrefix(mime, "image/") {
		return nil, fmt.Errorf("%w: response body is %s", ErrInvalidCover, mime)
	}
	return data, nil
}
