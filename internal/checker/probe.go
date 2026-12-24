// Package checker implements the monitoring scheduler and probes.
package checker

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	probing "github.com/prometheus-community/pro-bing"
)

// certWarn is how close a TLS certificate expiry gets us to "degraded".
const certWarn = 14 * 24 * time.Hour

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

	var certExpiry time.Time
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			d := net.Dialer{Timeout: timeout}
			if !https {
				return d.DialContext(ctx, network, addr)
			}
			host := u.Hostname()
			conn, err := d.DialContext(ctx, "tcp", addr)
			if err != nil {
				return nil, err
			}
			tc := tls.Client(conn, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})
			if err := tc.HandshakeContext(ctx); err != nil {
				_ = conn.Close()
				return nil, err
			}
			if certs := tc.ConnectionState().PeerCertificates; len(certs) > 0 {
				certExpiry = certs[0].NotAfter
			}
			return tc, nil
		},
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
