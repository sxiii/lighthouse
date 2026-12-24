// Package checker implements the monitoring scheduler and probes.
package checker

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	probing "github.com/prometheus-community/pro-bing"
)

// certWarn is how close a TLS certificate expiry gets us to "degraded".
const certWarn = 14 * 24 * time.Hour

// DNS resolution overrides for probes. Some service domains are missing from
// public DNS (split-horizon setups); dns_overrides pins host -> IP and
// dns_server points probes at an internal resolver instead of the system one.
var (
	dnsMu        sync.RWMutex
	dnsOverrides = map[string]string{}
	dnsServer    string
)

// SetDNS configures the probe resolver. Called by the scheduler on every
// config reload; safe for concurrent use.
func SetDNS(server string, overrides map[string]string) {
	dnsMu.Lock()
	defer dnsMu.Unlock()
	dnsServer = server
	dnsOverrides = overrides
	if dnsOverrides == nil {
		dnsOverrides = map[string]string{}
	}
}

// resolveHost maps a hostname to an IP for dialing: static overrides win,
// then the configured DNS server, then the system resolver.
func resolveHost(ctx context.Context, host string) (string, error) {
	dnsMu.RLock()
	ov, dnsSrv := dnsOverrides[host], dnsServer
	dnsMu.RUnlock()
	if ov != "" {
		return ov, nil
	}
	if ip := net.ParseIP(host); ip != nil {
		return host, nil
	}
	if dnsSrv != "" {
		r := &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
				d := net.Dialer{Timeout: 2 * time.Second}
				return d.DialContext(ctx, "udp", net.JoinHostPort(dnsSrv, "53"))
			},
		}
		ips, err := r.LookupHost(ctx, host)
		if err != nil {
			return "", err
		}
		return ips[0], nil
	}
	ips, err := net.DefaultResolver.LookupHost(ctx, host)
	if err != nil {
		return "", err
	}
	return ips[0], nil
}

// ErrNoCapability marks checks that cannot run due to missing privileges
// (ICMP without CAP_NET_RAW). They do not count as node failures.
var ErrNoCapability = errors.New("checker: missing capability (need CAP_NET_RAW for icmp)")

// ProbeResult is one endpoint outcome.
type ProbeResult struct {
	OK         bool
	Latency    time.Duration
	CertExpiry time.Time // zero if not applicable / not https
	NoCap      bool      // ErrNoCapability
}

// ProbeHTTP performs a HEAD request, falling back to GET with a 1 KB body
// limit on 405/501. Captures the server TLS certificate expiry on https.
// An empty expect list accepts 2xx-3xx.
func ProbeHTTP(ctx context.Context, rawurl string, timeout time.Duration, expect []int) (ProbeResult, error) {
	u, err := url.Parse(rawurl)
	if err != nil {
		return ProbeResult{}, fmt.Errorf("bad url %q: %w", rawurl, err)
	}
	https := u.Scheme == "https"

	// Capture the leaf certificate expiry during the TLS handshake.
	// NOTE: TLS must be configured via TLSClientConfig, NOT by handshaking
	// inside DialContext — the transport wraps DialContext conns in TLS
	// itself for https URLs, and a manual handshake would get double-wrapped
	// ("server gave HTTP response to HTTPS client").
	var certExpiry time.Time
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if https {
		tlsCfg.ServerName = u.Hostname() // SNI keeps the real hostname
		tlsCfg.VerifyPeerCertificate = func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			if len(rawCerts) > 0 {
				if certs, perr := x509.ParseCertificates(rawCerts[0]); perr == nil && len(certs) > 0 {
					certExpiry = certs[0].NotAfter
				}
			}
			return nil // chain validation already done by the transport
		}
	}
	defaultPort := "80"
	if https {
		defaultPort = "443"
	}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			d := net.Dialer{Timeout: timeout}
			// Route through DNS overrides / custom resolver; plain TCP only.
			host, port, err := net.SplitHostPort(addr)
			if err == nil {
				if ip, rerr := resolveHost(ctx, host); rerr == nil && ip != host {
					addr = net.JoinHostPort(ip, port)
				}
			} else {
				if ip, rerr := resolveHost(ctx, addr); rerr == nil && ip != addr {
					addr = net.JoinHostPort(ip, defaultPort)
				}
			}
			return d.DialContext(ctx, "tcp", addr)
		},
		TLSClientConfig:     tlsCfg,
		TLSHandshakeTimeout: timeout,
		// Probes are one-shot; never keep connections alive so per-probe
		// transports cannot leak sockets.
		DisableKeepAlives: true,
	}
	client := &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	do := func(method string) (time.Duration, *http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, rawurl, nil)
		if err != nil {
			return 0, nil, err
		}
		start := time.Now()
		resp, err := client.Do(req)
		lat := time.Since(start)
		if err != nil {
			return lat, nil, err
		}
		if method == http.MethodGet {
			// Enforce the 1 KB body limit before discarding.
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
		}
		resp.Body.Close()
		return lat, resp, nil
	}

	lat, resp, err := do(http.MethodHead)
	if err != nil {
		return ProbeResult{}, err
	}
	if resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotImplemented {
		lat, resp, err = do(http.MethodGet)
		if err != nil {
			return ProbeResult{}, err
		}
	}

	ok := statusAccepted(resp.StatusCode, expect)
	return ProbeResult{OK: ok, Latency: lat, CertExpiry: certExpiry}, nil
}

func statusAccepted(code int, expect []int) bool {
	if len(expect) == 0 {
		return code >= 200 && code < 400
	}
	for _, c := range expect {
		if c == code {
			return true
		}
	}
	return false
}

// ProbeTCP dials address with a timeout.
func ProbeTCP(ctx context.Context, address string, timeout time.Duration) (ProbeResult, error) {
	d := net.Dialer{Timeout: timeout}
	// Hostnames (if any) go through overrides / custom DNS too.
	if h, p, err := net.SplitHostPort(address); err == nil {
		if ip, rerr := resolveHost(ctx, h); rerr == nil && ip != h {
			address = net.JoinHostPort(ip, p)
		}
	}
	start := time.Now()
	conn, err := d.DialContext(ctx, "tcp", address)
	lat := time.Since(start)
	if err != nil {
		return ProbeResult{Latency: lat}, err
	}
	_ = conn.Close()
	return ProbeResult{OK: true, Latency: lat}, nil
}

// ProbeICMP sends a single ping. Requires CAP_NET_RAW; returns
// ErrNoCapability when the raw socket cannot be opened.
func ProbeICMP(ctx context.Context, address string, timeout time.Duration) (ProbeResult, error) {
	host := address
	if h, _, err := net.SplitHostPort(address); err == nil {
		host = h
	}
	p, err := probing.NewPinger(host)
	if err != nil {
		return ProbeResult{}, err
	}
	p.Count = 1
	p.Timeout = timeout
	p.SetPrivileged(true) // raw socket, needs CAP_NET_RAW

	runErr := p.RunWithContext(ctx)
	stats := p.Statistics()
	if stats.PacketsRecv > 0 {
		return ProbeResult{OK: true, Latency: stats.MinRtt}, nil
	}
	if runErr != nil && (strings.Contains(runErr.Error(), "permission") ||
		strings.Contains(runErr.Error(), "socket: operation not permitted")) {
		return ProbeResult{NoCap: true}, ErrNoCapability
	}
	if ctx.Err() != nil {
		return ProbeResult{}, ctx.Err()
	}
	return ProbeResult{}, fmt.Errorf("icmp: no reply from %s", host)
}
