// Package k8sapi is a deliberately small Kubernetes API client for nex-agent:
// plain net/http with the in-cluster service account, a handful of typed
// objects (only the fields the agent reads), list+watch with bookmarks and
// re-list on 410 Gone, and Lease-based leader election. It exists so the agent
// does not pull in client-go, which alone would blow its memory budget.
package k8sapi

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// Default in-cluster service account paths.
const (
	DefaultTokenFile     = "/var/run/secrets/kubernetes.io/serviceaccount/token" //nolint:gosec // a file path, not a credential
	DefaultCAFile        = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
	DefaultNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"
)

// tokenTTL is how long a read token is trusted before the file is read again.
// Projected service account tokens rotate (kubelet refreshes the file well
// before expiry), so re-reading every minute always picks up a fresh one.
const tokenTTL = time.Minute

// Config describes how to reach the API server.
type Config struct {
	// Server is the API base URL, e.g. https://10.96.0.1:443. Empty: from
	// KUBERNETES_SERVICE_HOST / KUBERNETES_SERVICE_PORT.
	Server             string
	TokenFile          string
	CAFile             string
	InsecureSkipVerify bool
	// MaxResponseBytes bounds one non-streaming response body and one watch
	// event.
	MaxResponseBytes int64
	UserAgent        string
}

// Client talks to the Kubernetes API.
type Client struct {
	base      *url.URL
	http      *http.Client // requests with a deadline (lists, gets, updates)
	stream    *http.Client // watches: no overall timeout
	tokenFile string
	maxBody   int64
	userAgent string

	mu        sync.Mutex
	token     string
	tokenRead time.Time
	now       func() time.Time
}

// InClusterServer returns the API URL from the service environment variables.
func InClusterServer(getenv func(string) string) (string, error) {
	host, port := getenv("KUBERNETES_SERVICE_HOST"), getenv("KUBERNETES_SERVICE_PORT")
	if host == "" {
		return "", errors.New("KUBERNETES_SERVICE_HOST is not set (not running in a pod?)")
	}
	if port == "" {
		port = "443"
	}
	return "https://" + net.JoinHostPort(host, port), nil
}

// New returns a client. The token file is read lazily (and re-read
// periodically), so a missing token surfaces as request errors, not here.
func New(cfg Config) (*Client, error) {
	if cfg.Server == "" {
		s, err := InClusterServer(os.Getenv)
		if err != nil {
			return nil, err
		}
		cfg.Server = s
	}
	u, err := url.Parse(cfg.Server)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("kubernetes api server: want an https:// URL (got %q)", cfg.Server)
	}
	if cfg.MaxResponseBytes <= 0 {
		cfg.MaxResponseBytes = 32 << 20
	}
	tlsCfg, err := TLSConfig(cfg.CAFile, cfg.InsecureSkipVerify)
	if err != nil {
		return nil, err
	}
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		TLSClientConfig:       tlsCfg,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	}
	return &Client{
		base:      u,
		http:      &http.Client{Transport: tr, Timeout: 30 * time.Second},
		stream:    &http.Client{Transport: tr},
		tokenFile: cfg.TokenFile,
		maxBody:   cfg.MaxResponseBytes,
		userAgent: cfg.UserAgent,
		now:       time.Now,
	}, nil
}

// TLSConfig verifies servers against caFile (the system pool when empty).
func TLSConfig(caFile string, insecure bool) (*tls.Config, error) {
	c := &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: insecure} //nolint:gosec // opt-in via config, off by default
	if caFile == "" || insecure {
		return c, nil
	}
	pem, err := os.ReadFile(caFile) //nolint:gosec // operator-configured CA path
	if err != nil {
		return nil, fmt.Errorf("kubernetes ca_file: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("kubernetes ca_file %s: no PEM certificates", caFile)
	}
	c.RootCAs = pool
	return c, nil
}

// Token returns the current bearer token, re-reading the file when it is
// older than tokenTTL or force is set. The token is never logged.
func (c *Client) Token(force bool) string {
	if c.tokenFile == "" {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !force && c.token != "" && c.now().Sub(c.tokenRead) < tokenTTL {
		return c.token
	}
	b, err := os.ReadFile(c.tokenFile)
	if err != nil {
		return c.token // keep the last good token
	}
	c.token, c.tokenRead = strings.TrimSpace(string(b)), c.now()
	return c.token
}

// APIError is a non-2xx answer from the API server.
type APIError struct {
	Code    int
	Reason  string
	Message string
}

func (e *APIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("kubernetes api: %d %s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("kubernetes api: %d %s", e.Code, e.Reason)
}

// IsStatus reports whether err is an APIError with the given HTTP code.
func IsStatus(err error, code int) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Code == code
}

// IsNotFound reports a 404.
func IsNotFound(err error) bool { return IsStatus(err, http.StatusNotFound) }

// IsGone reports a 410 (resourceVersion too old: re-list).
func IsGone(err error) bool { return IsStatus(err, http.StatusGone) }

// IsConflict reports a 409 (optimistic concurrency failure).
func IsConflict(err error) bool { return IsStatus(err, http.StatusConflict) }

// do sends a request with auth, retrying once with a freshly read token on 401
// (the token may have rotated since it was cached).
func (c *Client) do(ctx context.Context, hc *http.Client, method, path string, q url.Values, body []byte) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		u := *c.base
		u.Path = strings.TrimSuffix(u.Path, "/") + path
		u.RawQuery = q.Encode()
		var rd io.Reader
		if body != nil {
			rd = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/json")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if c.userAgent != "" {
			req.Header.Set("User-Agent", c.userAgent)
		}
		if tok := c.Token(attempt > 0); tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := hc.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode/100 == 2 {
			return resp, nil
		}
		apiErr := c.readError(resp)
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			continue
		}
		return nil, apiErr
	}
}

func (c *Client) readError(resp *http.Response) error {
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	e := &APIError{Code: resp.StatusCode, Reason: http.StatusText(resp.StatusCode)}
	var st Status
	if json.Unmarshal(b, &st) == nil && st.Message != "" {
		e.Message = st.Message
		if st.Reason != "" {
			e.Reason = st.Reason
		}
	}
	return e
}

// Get fetches path into out.
func (c *Client) Get(ctx context.Context, path string, q url.Values, out any) error {
	resp, err := c.do(ctx, c.http, http.MethodGet, path, q, nil)
	if err != nil {
		return err
	}
	return c.decode(resp, out)
}

// Send issues a POST or PUT with a JSON body and decodes the reply into out
// (which may be nil).
func (c *Client) Send(ctx context.Context, method, path string, in, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	resp, err := c.do(ctx, c.http, method, path, nil, b)
	if err != nil {
		return err
	}
	return c.decode(resp, out)
}

func (c *Client) decode(resp *http.Response, out any) error {
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, c.maxBody+1))
	if err != nil {
		return err
	}
	if int64(len(b)) > c.maxBody {
		return fmt.Errorf("kubernetes api response larger than %d bytes", c.maxBody)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}

// RawGet fetches an arbitrary URL (e.g. the kubelet) with the service account
// token, bounded to maxBody bytes.
func RawGet(ctx context.Context, hc *http.Client, rawURL, token string, maxBody int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return nil, &APIError{Code: resp.StatusCode, Reason: http.StatusText(resp.StatusCode)}
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > maxBody {
		return nil, fmt.Errorf("response larger than %d bytes", maxBody)
	}
	return b, nil
}
