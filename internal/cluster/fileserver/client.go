package fileserver

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/pfisterer/cloud-self-service-golib/httpx"
)

// Client is llm-management-api's side of the agent's API: HTTPS to the agent, which presents the VM's own certificate (pinned as the only CA), with the bearer token.
type Client struct {
	base  string // https://10.200.2.179:8443
	token string
	http  *http.Client
}

// NewClient trusts exactly caPEM (the agent's self-signed certificate).
func NewClient(base, token, caPEM string, timeout time.Duration) (*Client, error) {
	if base == "" || token == "" {
		return nil, errors.New("fileserver: URL and token required")
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(caPEM)) {
		return nil, errors.New("fileserver: the CA contains no certificate")
	}
	return &Client{base: base, token: token, http: &http.Client{Timeout: timeout, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS13}}}}, nil
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	_, err := httpx.Do(ctx, c.http, httpx.Request{Method: method, URL: c.base + path, Header: http.Header{"Authorization": {"Bearer " + c.token}}, Body: body}, out)
	if err != nil {
		return fmt.Errorf("fileserver %s %s: %w", method, path, err)
	}
	return nil
}

// ApplyState pushes the whole state; the reply has the used space of every directory and the steps that failed.
func (c *Client) ApplyState(ctx context.Context, s State) (StateReply, error) {
	var r StateReply
	err := c.do(ctx, http.MethodPut, "/v1/state", s, &r)
	return r, err
}

// AddSession lets a session in at once.
func (c *Client) AddSession(ctx context.Context, s Session) error {
	return c.do(ctx, http.MethodPost, "/v1/sessions", s, nil)
}

// DeleteSession removes a session and closes its connections; an unknown one is no error.
func (c *Client) DeleteSession(ctx context.Context, user string) error {
	return c.do(ctx, http.MethodDelete, "/v1/sessions/"+url.PathEscape(user), nil, nil)
}

// Remove deletes a project's directory or one of its directories with everything in it.
func (c *Client) Remove(ctx context.Context, path string) error {
	return c.do(ctx, http.MethodPost, "/v1/remove", RemoveRequest{Path: path}, nil)
}
