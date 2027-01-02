package redfish

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"
)

type Client struct {
	ctx        context.Context
	baseURL    string
	username   string
	password   string
	httpClient *http.Client
}

// Redfish uses per-request Basic authentication. Keep its credentials on the
// handle while the HTTP clients reuse connections per endpoint and TLS policy.
var (
	verifiedHTTPClient   = newHTTPClient(true)
	unverifiedHTTPClient = newHTTPClient(false)
)

func newHTTPClient(tlsVerify bool) *http.Client {
	transport := &http.Transport{
		TLSClientConfig:       &tls.Config{InsecureSkipVerify: !tlsVerify}, //nolint:gosec
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	}
	return &http.Client{Transport: transport, Timeout: 30 * time.Second}
}

func NewClient(hostname string, port int, username, password string, tlsVerify bool) *Client {
	httpClient := unverifiedHTTPClient
	if tlsVerify {
		httpClient = verifiedHTTPClient
	}
	return &Client{
		ctx:        context.Background(),
		baseURL:    "https://" + net.JoinHostPort(hostname, strconv.Itoa(port)) + "/redfish/v1",
		username:   username,
		password:   password,
		httpClient: httpClient,
	}
}

// WithContext binds requests made by the returned handle to ctx without
// changing another caller's context or connection pool.
func (c *Client) WithContext(ctx context.Context) *Client {
	copy := *c
	copy.ctx = ctx
	return &copy
}

type statusError struct {
	code int
	path string
	body string
}

func (e *statusError) Error() string {
	return fmt.Sprintf("redfish %s returned %d: %s", e.path, e.code, e.body)
}

func (c *Client) requestContext() context.Context {
	if c.ctx == nil {
		return context.Background()
	}
	return c.ctx
}

func (c *Client) get(path string, out interface{}) error {
	req, err := http.NewRequestWithContext(c.requestContext(), http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return err
	}
	req.SetBasicAuth(c.username, c.password)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("unauthorized: invalid credentials")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return &statusError{code: resp.StatusCode, path: path, body: string(body)}
	}

	return json.NewDecoder(resp.Body).Decode(out)
}

func (c *Client) post(path string, body io.Reader, contentType string) (*http.Response, error) {
	return c.postWithLength(path, body, contentType, -1)
}

func (c *Client) postWithLength(path string, body io.Reader, contentType string, contentLength int64) (*http.Response, error) {
	return c.postWithLengthAndTimeout(path, body, contentType, contentLength, c.httpClient.Timeout)
}

func (c *Client) postWithLengthAndTimeout(path string, body io.Reader, contentType string, contentLength int64, timeout time.Duration) (*http.Response, error) {
	req, err := http.NewRequestWithContext(c.requestContext(), http.MethodPost, c.baseURL+path, body)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(c.username, c.password)
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if contentLength >= 0 {
		req.ContentLength = contentLength
	}
	client := *c.httpClient
	client.Timeout = timeout
	return client.Do(req)
}

func (c *Client) patch(path string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(c.requestContext(), http.MethodPatch, c.baseURL+path, body)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(c.username, c.password)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	return c.httpClient.Do(req)
}

func (c *Client) delete(path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(c.requestContext(), http.MethodDelete, c.baseURL+path, nil)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(c.username, c.password)
	req.Header.Set("Accept", "application/json")
	return c.httpClient.Do(req)
}

// Ping checks if iDRAC is reachable and credentials are valid.
func (c *Client) Ping() error {
	var result map[string]interface{}
	return c.get("/Systems/System.Embedded.1", &result)
}
