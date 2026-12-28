package sync

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/lenulus/dits/internal/logging"
)

// Client handles HTTP communication with the sync server.
type Client struct {
	serverURL  string
	token      string
	httpClient *http.Client
}

// A server that does not answer must not hold up a client for ever. Large files
// can take long to send, so the whole exchange gets much more time than each
// step of it at which nothing moves.
const (
	connectTimeout  = 10 * time.Second
	answerTimeout   = time.Minute // from the end of the request
	exchangeTimeout = 10 * time.Minute
)

var transport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = (&net.Dialer{Timeout: connectTimeout, KeepAlive: 30 * time.Second}).DialContext
	t.TLSHandshakeTimeout = connectTimeout
	t.ResponseHeaderTimeout = answerTimeout
	return t
}()

func NewClient(serverURL string) *Client {
	return &Client{
		serverURL:  serverURL,
		httpClient: &http.Client{Transport: transport, Timeout: exchangeTimeout},
	}
}

// WithToken makes the client present an access token. Empty means none.
func (c *Client) WithToken(token string) *Client {
	c.token = token
	return c
}

// Do sends a request to a path on the server. A status other than 200 is an
// error. The caller must close the returned body.
func (c *Client) Do(ctx context.Context, method, path, contentType string, body io.Reader) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.serverURL+path, body)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if id := logging.RequestIDFromContext(ctx); id != "" {
		req.Header.Set("X-Request-Id", id)
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("sending request: %w", err)
	}
	if resp.StatusCode == http.StatusOK {
		return resp.Body, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		if c.token == "" {
			return nil, fmt.Errorf("the server requires an access token; set one with 'dits remote set-token'")
		}
		return nil, fmt.Errorf("the server rejected the access token; replace it with 'dits remote set-token'")
	}
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return nil, &StatusError{resp.StatusCode, strings.TrimSpace(string(msg))}
}

// Sync sends a sync request to the server and returns the response.
func (c *Client) Sync(ctx context.Context, req *SyncRequest) (*SyncResponse, error) {
	data, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshaling request: %w", err)
	}
	body, err := c.Do(ctx, http.MethodPost, "/api/v1/sync", "application/json", bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer body.Close()
	var resp SyncResponse
	if err := json.NewDecoder(body).Decode(&resp); err != nil {
		return nil, fmt.Errorf("decoding response: %w", err)
	}
	return &resp, nil
}
