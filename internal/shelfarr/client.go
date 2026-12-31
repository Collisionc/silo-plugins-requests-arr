// Package shelfarr talks to Shelfarr's v1 book request API.
package shelfarr

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
)

type Client struct{ api *httpclient.Client }

// Shelfarr authenticates a user with a bearer token. Never follow a redirect
// with that token, even to a different application on the same host.
type bearer string

func (b bearer) RoundTrip(req *http.Request) (*http.Response, error) {
	if b == "" {
		return nil, errors.New("missing Shelfarr API token")
	}
	r := req.Clone(req.Context())
	r.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(r)
}

func New(address, token string) *Client {
	return &Client{api: httpclient.NewJSON(address, &http.Client{
		Transport: bearer(token), Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	})}
}

// StatusCode lets callers report a problem without passing on response bodies,
// which can contain user information or echoed credentials.
func StatusCode(err error) int {
	if status, ok := errors.AsType[*httpclient.StatusError](err); ok {
		return status.StatusCode
	}
	return 0
}

var errInvalid = errors.New("unexpected Shelfarr response")

type Book struct {
	WorkID             string      `json:"work_id"`
	CanonicalKey       string      `json:"canonical_key"`
	Title              string      `json:"title"`
	Author             string      `json:"author"`
	Year               json.Number `json:"year"`
	CoverURL           string      `json:"cover_url"`
	ContentKind        string      `json:"content_kind"`
	AvailableBookTypes []string    `json:"available_book_types"`
}

func (c *Client) Search(ctx context.Context, query string) ([]Book, error) {
	var out struct {
		Results []Book `json:"results"`
	}
	err := c.api.GetJSON(ctx, "/api/v1/search?content_kind=book&limit=20&q="+url.QueryEscape(query), &out)
	if err == nil && out.Results == nil {
		err = errInvalid
	}
	return out.Results, err
}

type Request struct {
	ID        int    `json:"id"`
	Status    string `json:"status"`
	Attention bool   `json:"attention_needed"`
	Book      struct {
		WorkID string `json:"work_id"`
		Type   string `json:"book_type"`
	} `json:"book"`
}

func (r Request) Matches(workID, format string) bool {
	return r.ID > 0 && r.Status != "" && r.Book.WorkID == workID && r.Book.Type == format
}

type requests struct {
	Requests []Request `json:"requests"`
}

func (c *Client) List(ctx context.Context, limit int) ([]Request, error) {
	var out requests
	err := c.api.GetJSON(ctx, "/api/v1/requests?limit="+strconv.Itoa(limit), &out)
	if err == nil && out.Requests == nil {
		err = errInvalid
	}
	return out.Requests, err
}

func (c *Client) Get(ctx context.Context, id int) (Request, error) {
	var out Request
	err := c.api.GetJSON(ctx, "/api/v1/requests/"+strconv.Itoa(id), &out)
	if err == nil && (out.ID != id || out.Status == "") {
		err = errInvalid
	}
	return out, err
}

type Order struct {
	WorkID         string `json:"work_id"`
	Type           string `json:"book_type"`
	Title          string `json:"title"`
	Author         string `json:"author,omitempty"`
	Year           int32  `json:"year,omitempty"`
	ExternalSource string `json:"external_source"`
}

// Create submits exactly one format. If the response doesn't identify the
// order, the caller must reconcile it before considering another submission.
func (c *Client) Create(ctx context.Context, order Order) (Request, error) {
	var out requests
	if err := c.api.PostJSON(ctx, "/api/v1/requests", order, &out); err != nil {
		return Request{}, err
	}
	if len(out.Requests) != 1 || !out.Requests[0].Matches(order.WorkID, order.Type) {
		return Request{}, errInvalid
	}
	return out.Requests[0], nil
}

func (c *Client) Retry(ctx context.Context, id int) (Request, error) {
	var out Request
	err := c.api.PostJSON(ctx, "/api/v1/requests/"+strconv.Itoa(id)+"/retry", struct{}{}, &out)
	if err == nil && (out.ID != id || out.Status == "") {
		err = errInvalid
	}
	return out, err
}
