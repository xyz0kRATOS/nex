package uptime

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

	"github.com/xyz0kRATOS/nex/internal/version"
)

// maxBody bounds how much of a response is read for body_contains.
const maxBody = 1 << 20

// prober runs probes. The transport opens a fresh connection each time so
// latency includes connecting (and TLS), as a user would see it, and so the
// certificate is always the one currently served.
type prober struct {
	transport *http.Transport
	dialer    net.Dialer
}

func newProber() *prober {
	return &prober{transport: &http.Transport{
		Proxy:                  http.ProxyFromEnvironment,
		DisableKeepAlives:      true,
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:    10 * time.Second,
		MaxResponseHeaderBytes: 64 << 10,
	}}
}

func (p *prober) probe(ctx context.Context, c *CheckSpec, now time.Time) Result {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Std())
	defer cancel()
	r := Result{Time: now}
	start := time.Now()
	var err error
	if c.Type == TypeTCP {
		err = p.tcp(ctx, c)
	} else {
		err = p.http(ctx, c, &r)
	}
	r.LatencyMs = float64(time.Since(start).Microseconds()) / 1000
	if err != nil {
		r.Error = truncate(err.Error(), 300)
	} else {
		r.OK = true
	}
	return r
}

func (p *prober) tcp(ctx context.Context, c *CheckSpec) error {
	conn, err := p.dialer.DialContext(ctx, "tcp", c.Target)
	if err != nil {
		return cleanErr(err)
	}
	return conn.Close()
}

func (p *prober) http(ctx context.Context, c *CheckSpec, r *Result) error {
	req, err := http.NewRequestWithContext(ctx, c.Method, c.Target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "nex-uptime/"+version.Get().Version)
	client := &http.Client{Transport: p.transport, CheckRedirect: func(_ *http.Request, via []*http.Request) error {
		if !c.FollowRedirects {
			return http.ErrUseLastResponse
		}
		if len(via) >= 5 {
			return errors.New("stopped after 5 redirects")
		}
		return nil
	}}
	resp, err := client.Do(req)
	if err != nil {
		return cleanErr(err)
	}
	defer resp.Body.Close()
	r.Status = resp.StatusCode
	if resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
		r.CertExpiry = resp.TLS.PeerCertificates[0].NotAfter
	}
	if c.ExpectStatus != 0 && resp.StatusCode != c.ExpectStatus {
		return fmt.Errorf("HTTP %d, expected %d", resp.StatusCode, c.ExpectStatus)
	}
	if c.ExpectStatus == 0 && (resp.StatusCode < 200 || resp.StatusCode > 399) {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if c.BodyContains != "" {
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
		if err != nil {
			return fmt.Errorf("read body: %w", cleanErr(err))
		}
		if !strings.Contains(string(body), c.BodyContains) {
			return errors.New("response body does not contain the expected text")
		}
	}
	return nil
}

// cleanErr drops the URL that *url.Error repeats (it is already shown with
// the check) and names timeouts plainly.
func cleanErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.New("timed out")
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return errors.New("timed out")
	}
	return err
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
