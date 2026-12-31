// Package shelfarr talks to Shelfarr's v1 book request API.
package shelfarr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
)

const (
	// readTimeout bounds one read, so a server that hangs costs little.
	readTimeout = 20 * time.Second
	// searchTimeout bounds a search. Shelfarr answers when all of its catalogs
	// have, and gives each up to half a minute for one question.
	searchTimeout = time.Minute
	// writeTimeout bounds one change. Shelfarr asks its catalogs about a book
	// before it answers an order.
	writeTimeout = time.Minute
)

// The scopes a token can have. Without ScopeAdmin only Retry fails. That one
// counts for nothing unless the token is an administrator's.
const (
	ScopeSearch = "search:read"
	ScopeRead   = "requests:read"
	ScopeWrite  = "requests:write"
	ScopeAdmin  = "requests:admin"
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
		Transport:     bearer(token),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	})}
}

func (c *Client) get(ctx context.Context, limit time.Duration, path string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	return clean(c.api.GetJSON(ctx, path, out))
}

func (c *Client) post(ctx context.Context, path string, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	return refusal(c.api.PostJSON(ctx, path, body, out))
}

// Why Shelfarr takes no order for a book.
var (
	ErrInLibrary = errors.New("the book is already in Shelfarr's library")
	ErrActive    = errors.New("the book has another active request in Shelfarr")
	// ErrNoUser: the token is the one of Shelfarr's settings, which can read
	// everything and belongs to nobody who could order.
	ErrNoUser = errors.New("the token belongs to no Shelfarr user")
)

// ErrUnexpected is an answer that is not one of this API.
var ErrUnexpected = errors.New("unexpected Shelfarr response")

// refusal finds out why Shelfarr turned a change down. The first two messages
// come after the book's title and format.
func refusal(err error) error {
	status, ok := errors.AsType[*httpclient.StatusError](err)
	if !ok {
		return clean(err)
	}
	var said struct {
		Errors []string `json:"errors"`
	}
	_ = json.Unmarshal([]byte(status.Body), &said) // a proxy's page says nothing
	for _, text := range said.Errors {
		for end, reason := range map[string]error{
			" is already in your library.":    ErrInLibrary,
			" already has an active request.": ErrActive,
			"User not found":                  ErrNoUser,
		} {
			if strings.HasSuffix(text, end) {
				return fmt.Errorf("%w: %w", reason, clean(err))
			}
		}
	}
	return clean(err)
}

// clean leaves out of an error what may not be shown or logged. An answer can
// name people or repeat the token, and the address of a search has its words.
func clean(err error) error {
	if status, ok := errors.AsType[*httpclient.StatusError](err); ok {
		return &httpclient.StatusError{StatusCode: status.StatusCode}
	}
	if failed, ok := errors.AsType[*url.Error](err); ok {
		return failed.Err
	}
	_, noJSON := errors.AsType[*json.SyntaxError](err)
	if _, other := errors.AsType[*json.UnmarshalTypeError](err); noJSON || other {
		return ErrUnexpected // such as the login page of a proxy
	}
	return err
}

// StatusCode returns the HTTP status Shelfarr refused with, or 0.
func StatusCode(err error) int {
	if status, ok := errors.AsType[*httpclient.StatusError](err); ok {
		return status.StatusCode
	}
	return 0
}

// Book is a search result. Shelfarr merges what its catalogs answer, so a book
// can have an ID and an edition of each.
type Book struct {
	WorkID       string `json:"work_id"`
	CanonicalKey string `json:"canonical_key"` // "isbn:…" or a work ID
	Sources      []struct {
		WorkID string `json:"work_id"`
	} `json:"sources"`
	Editions []struct {
		ISBN10 string `json:"isbn_10"`
		ISBN13 string `json:"isbn_13"`
	} `json:"editions"`
	Title              string      `json:"title"`
	Author             string      `json:"author"`
	Year               json.Number `json:"year"`
	CoverURL           string      `json:"cover_url"`
	ContentKind        string      `json:"content_kind"`
	AvailableBookTypes []string    `json:"available_book_types"`
}

// WorkIDs are the book's IDs in every catalog that has it. The first is the
// one Shelfarr gives it, which can be another when a catalog does not answer.
func (b Book) WorkIDs() []string {
	ids := []string{b.WorkID}
	for _, source := range b.Sources {
		if source.WorkID != "" && !slices.Contains(ids, source.WorkID) {
			ids = append(ids, source.WorkID)
		}
	}
	return ids
}

func (c *Client) Search(ctx context.Context, query string) ([]Book, error) {
	var out struct {
		Results []Book `json:"results"`
	}
	err := c.get(ctx, searchTimeout, "/api/v1/search?content_kind=book&limit=20&q="+url.QueryEscape(query), &out)
	if err == nil && out.Results == nil {
		err = ErrUnexpected
	}
	return out.Results, err
}

// The states of a request.
const (
	Pending          = "pending"
	Searching        = "searching"
	Downloading      = "downloading"
	Processing       = "processing"
	AwaitingPurchase = "awaiting_purchase"
	NotFound         = "not_found"
	Failed           = "failed"
	Completed        = "completed"
)

// source marks the requests this plugin makes. One for a person has a colon and
// Order.For after it: Shelfarr has a field for that, but does not show it.
const source = "silo"

// Request is one format of a book, ordered by one Shelfarr user.
type Request struct {
	ID        int       `json:"id"`
	Status    string    `json:"status"`
	Attention bool      `json:"attention_needed"`
	CreatedAt time.Time `json:"created_at"`
	Request   struct {
		Source string `json:"external_source"`
	} `json:"request"`
	Book struct {
		Title  string `json:"title"`
		Author string `json:"author"`
		// WorkID is one of the book's IDs. It changes when Shelfarr learns
		// another, and need not be the one that was ordered.
		WorkID string `json:"work_id"`
		Type   string `json:"book_type"`
	} `json:"book"`
}

// Is reports whether the request is for this format of a book with these IDs.
func (r Request) Is(workIDs []string, format string) bool {
	return r.Book.Type == format && slices.Contains(workIDs, r.Book.WorkID)
}

// For is the person the request was made for, see Order. It is empty when it
// names none.
func (r Request) For() string {
	if person, ok := strings.CutPrefix(r.Request.Source, source+":"); ok {
		return person
	}
	return ""
}

// Ours reports whether this plugin made the request.
func (r Request) Ours() bool { return r.Request.Source == source || r.For() != "" }

// Live reports a request that can still bring the book. Shelfarr repeats a
// search that found nothing by itself, until it asks for attention.
func (r Request) Live() bool {
	switch r.Status {
	case Pending, Searching, Downloading, Processing, AwaitingPurchase:
		return true
	}
	return r.Status == NotFound && !r.Attention
}

// Dead reports a request Shelfarr has given up. It takes a new one for the
// book then.
func (r Request) Dead() bool { return r.Status == Failed || r.Status == NotFound && r.Attention }

// Cancelled reports a request that a person ended. One that Shelfarr gives up
// itself asks for attention.
func (r Request) Cancelled() bool { return r.Status == Failed && !r.Attention }

// Stuck reports a request that needs a person.
func (r Request) Stuck() bool {
	return r.Status != Completed && (r.Dead() || r.Attention || r.Status == AwaitingPurchase)
}

type requests struct {
	Requests []Request `json:"requests"`
}

// MaxList is how many requests Shelfarr lists at most.
const MaxList = 100

// List returns the newest requests the token's user can see.
func (c *Client) List(ctx context.Context, limit int) ([]Request, error) {
	var out requests
	err := c.get(ctx, readTimeout, "/api/v1/requests?limit="+strconv.Itoa(limit), &out)
	if err == nil && out.Requests == nil {
		err = ErrUnexpected
	}
	return out.Requests, err
}

func (c *Client) Get(ctx context.Context, id int) (Request, error) {
	var out Request
	err := c.get(ctx, readTimeout, "/api/v1/requests/"+strconv.Itoa(id), &out)
	return out, answered(err, out, id)
}

// answered checks that an answer is about the request that was asked for.
func answered(err error, r Request, id int) error {
	if err == nil && (r.ID != id || r.Status == "") {
		return ErrUnexpected
	}
	return err
}

// Order is what Create sends. Shelfarr finds a book it knows by any of the
// IDs, and keeps those it did not have.
type Order struct {
	WorkID  string   `json:"work_id"`
	WorkIDs []string `json:"source_work_ids,omitempty"`
	Type    string   `json:"book_type"`
	Title   string   `json:"title"`
	Author  string   `json:"author,omitempty"`
	Year    int32    `json:"year,omitempty"`
	// For tells apart the people who order with the same token. Request.For
	// returns it.
	For    string `json:"-"`
	Source string `json:"external_source"` // set by Create
}

// Create submits exactly one format. After an error that is no refusal the
// order may have been placed.
func (c *Client) Create(ctx context.Context, order Order) (Request, error) {
	order.Source = source
	if order.For != "" {
		order.Source += ":" + order.For
	}
	var out requests
	if err := c.post(ctx, "/api/v1/requests", order, &out); err != nil {
		return Request{}, err
	}
	// Shelfarr can name the book by another ID than the one that was sent.
	if len(out.Requests) != 1 || out.Requests[0].ID <= 0 || out.Requests[0].Status == "" || out.Requests[0].Book.Type != order.Type {
		return Request{}, ErrUnexpected
	}
	return out.Requests[0], nil
}

// Retry goes on with a request that is stuck. It needs ScopeAdmin.
func (c *Client) Retry(ctx context.Context, id int) (Request, error) {
	var out Request
	err := c.post(ctx, "/api/v1/requests/"+strconv.Itoa(id)+"/retry", struct{}{}, &out)
	return out, answered(err, out, id)
}

// Cancel gives a request up. Shelfarr removes its download as well.
func (c *Client) Cancel(ctx context.Context, id int) (Request, error) {
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	var out Request
	err := refusal(c.api.DoJSON(ctx, http.MethodDelete, "/api/v1/requests/"+strconv.Itoa(id), nil, &out))
	return out, answered(err, out, id)
}

// Check tries out what the plugin needs of a token and returns the scopes that
// are missing. Shelfarr refuses an empty search and an order without a book,
// but not before it has looked at the token. Nothing is searched or ordered.
func (c *Client) Check(ctx context.Context) (missing []string, err error) {
	for _, try := range []struct {
		scope string
		empty bool // it is refused for being empty
		do    func() error
	}{
		{ScopeRead, false, func() error { _, err := c.List(ctx, 1); return err }},
		{ScopeSearch, true, func() error { _, err := c.Search(ctx, ""); return err }},
		{ScopeWrite, true, func() error { _, err := c.Create(ctx, Order{}); return err }},
	} {
		err := try.do()
		switch code := StatusCode(err); {
		case err == nil, try.empty && code == http.StatusUnprocessableEntity:
		case code == http.StatusForbidden:
			missing = append(missing, try.scope)
		default:
			return missing, err
		}
	}
	return missing, nil
}
