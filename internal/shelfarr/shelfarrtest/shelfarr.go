// Package shelfarrtest has a fake Shelfarr for tests. It answers the calls the
// plugin makes the way the real one does, checked against the source of
// Shelfarr 0.1.0 in December 2026, and it fails a test that calls anything
// else.
package shelfarrtest

import (
	"cmp"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"
)

// Token is the API token the server accepts, and User the account it is of.
const (
	Token = "shf_test_token"
	User  = "silo"
)

// prefix is the path the server runs under, as it can behind a proxy.
const prefix = "/books"

// The calls the server knows.
const (
	Search = "GET /search"
	List   = "GET /requests"
	Get    = "GET /requests/:id"
	Order  = "POST /requests"
	Cancel = "DELETE /requests/:id"
	Retry  = "POST /requests/:id/retry"
)

var scopes = map[string]string{
	Search: "search:read", List: "requests:read", Get: "requests:read", Order: "requests:write", Cancel: "requests:write",
	Retry: "requests:admin",
}

// Result is a book the catalogs know, as Shelfarr merges it.
type Result struct {
	IDs           []string // a work ID of each catalog that has it, the main one first
	ISBN          string
	Editions      []string // ISBNs of other editions
	Title, Author string
	Year          int
	Cover         string
	Kind          string // "book" unless set
	Formats       []string
}

// Book is a book in Shelfarr's own database, in one format.
type Book struct {
	Format, Title, Author string
	IDs                   []string // at most one per catalog
	Owned                 bool     // its file is in Shelfarr's library
}

// Request is an order for a book.
type Request struct {
	ID        int
	Book      *Book
	Status    string
	Attention bool
	User      string // the account that made it
	Source    string
	Created   time.Time
}

// Shelfarr is a fake server.
type Shelfarr struct {
	URL string

	t         testing.TB
	now       func() time.Time
	mu        sync.Mutex
	server    *httptest.Server
	catalog   []Result
	books     []*Book
	requests  []*Request
	scopes    []string
	all       bool // the token sees everybody's requests
	nobody    bool // the token is the global one
	calls     []string
	order     map[string]any
	nextID    int
	intercept func(http.ResponseWriter, *http.Request) bool
	applied   func(call string) bool
}

// New starts a Shelfarr whose catalogs know the given books. Its token has the
// scopes a user can give one without being an administrator.
func New(t testing.TB, now func() time.Time, catalog ...Result) *Shelfarr {
	s := &Shelfarr{t: t, now: now, catalog: catalog, nextID: 1, scopes: []string{"search:read", "requests:read", "requests:write"}}
	s.start()
	return s
}

func (s *Shelfarr) start() {
	s.server = httptest.NewServer(http.HandlerFunc(s.serve))
	s.URL = s.server.URL + prefix
	s.t.Cleanup(s.server.Close)
}

// Move changes the server's address, as if it moved to another host.
func (s *Shelfarr) Move() {
	s.server.Close()
	s.start()
}

// Intercept makes f see every request first. f answers one itself by returning
// true. nil ends it.
func (s *Shelfarr) Intercept(f func(http.ResponseWriter, *http.Request) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.intercept = f
}

// Applied makes f hear of each write after it took effect and before it is
// answered. The answer is lost when f returns false. nil ends it.
func (s *Shelfarr) Applied(f func(call string) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.applied = f
}

// Allow sets the scopes of the token.
func (s *Shelfarr) Allow(scopes ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scopes = scopes
}

// AsAdmin makes the token one of an administrator, who sees all requests.
func (s *Shelfarr) AsAdmin() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.all = true
}

// AsNobody makes the token the one of Shelfarr's settings, which has every
// scope and belongs to no user.
func (s *Shelfarr) AsNobody() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.all, s.nobody, s.scopes = true, true, []string{"search:read", "requests:read", "requests:write", "requests:admin"}
}

// Know replaces the books the catalogs know.
func (s *Shelfarr) Know(catalog ...Result) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.catalog = catalog
}

// Own puts a book into Shelfarr's library.
func (s *Shelfarr) Own(book Book) {
	s.mu.Lock()
	defer s.mu.Unlock()
	book.Owned = true
	s.books = append(s.books, &book)
}

// Put makes a request in Shelfarr itself and returns its ID.
func (s *Shelfarr) Put(user, status string, book Book) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	known := s.find(book.Format, book.IDs)
	if known == nil {
		known = &book
		s.books = append(s.books, known)
	}
	return s.add(&Request{Book: known, Status: status, User: user, Source: "web"}).ID
}

// find returns the book that has one of the IDs.
func (s *Shelfarr) find(format string, ids []string) *Book {
	for _, id := range ids {
		if i := slices.IndexFunc(s.books, func(b *Book) bool { return b.Format == format && slices.Contains(b.IDs, id) }); i >= 0 {
			return s.books[i]
		}
	}
	return nil
}

func (s *Shelfarr) add(r *Request) *Request {
	r.ID, r.Created = s.nextID, s.now().UTC().Truncate(time.Second)
	s.nextID++
	s.requests = append(s.requests, r)
	return r
}

// Change alters a request. One that is completed has brought its book.
func (s *Shelfarr) Change(id int, change func(*Request)) {
	s.t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.requests {
		if r.ID == id {
			change(r)
			r.Book.Owned = r.Book.Owned || r.Status == "completed"
			return
		}
	}
	s.t.Errorf("Shelfarr has no request %d", id)
}

// Set changes how far a request is.
func (s *Shelfarr) Set(id int, status string) {
	s.t.Helper()
	s.Change(id, func(r *Request) { r.Status, r.Attention = status, false })
}

// Delete removes a request and leaves its book.
func (s *Shelfarr) Delete(id int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = slices.DeleteFunc(s.requests, func(r *Request) bool { return r.ID == id })
}

// Requests returns all requests, the oldest first.
func (s *Shelfarr) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Request
	for _, r := range s.requests {
		out = append(out, *r)
	}
	return out
}

// Ordered returns what the last order asked for.
func (s *Shelfarr) Ordered() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.order
}

// Count returns how often a call was made. Refused ones and those answered by
// Intercept count.
func (s *Shelfarr) Count(call string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.calls {
		if c == call {
			n++
		}
	}
	return n
}

var requestID = regexp.MustCompile(`/([0-9]+)(/|$)`)

func (s *Shelfarr) serve(w http.ResponseWriter, r *http.Request) {
	path, inside := strings.CutPrefix(r.URL.Path, prefix+"/api/v1")
	call := r.Method + " " + requestID.ReplaceAllString(path, "/:id$2")
	if !inside || scopes[call] == "" {
		s.t.Errorf("Shelfarr has no %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
		return
	}
	s.mu.Lock()
	s.calls = append(s.calls, call)
	intercept := s.intercept
	s.mu.Unlock()
	if intercept != nil && intercept(w, r) {
		return
	}
	if r.Header.Get("X-Api-Key") != "" || strings.Contains(r.RequestURI, Token) {
		s.t.Errorf("the token of %s is not where it belongs", call)
	}
	if r.Header.Get("Authorization") != "Bearer "+Token {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var body map[string]any
	if r.Method == http.MethodPost {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			s.t.Errorf("%s: %v", call, err)
		}
	}
	s.mu.Lock()
	status, answer := s.answer(call, r, body)
	applied := s.applied
	s.mu.Unlock()
	if r.Method != http.MethodGet && status < 300 && applied != nil && !applied(call) {
		Drop(w)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(answer)
}

// Drop closes the connection without an answer.
func Drop(w http.ResponseWriter) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		_ = conn.Close()
	}
}

func refuse(status int, message string) (int, any) {
	return status, map[string]any{"errors": []string{message}}
}

func (s *Shelfarr) answer(call string, r *http.Request, body map[string]any) (int, any) {
	if scope := scopes[call]; !slices.Contains(s.scopes, scope) {
		return refuse(http.StatusForbidden, "Missing API scope: "+scope)
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	switch call {
	case Search:
		if kind := r.URL.Query().Get("content_kind"); kind != "book" || limit != 20 {
			s.t.Errorf("a search for %d of %q, want the most there can be, of books", limit, kind)
		}
		query := strings.TrimSpace(r.URL.Query().Get("q"))
		if query == "" {
			return refuse(http.StatusUnprocessableEntity, "Query can't be blank")
		}
		return http.StatusOK, map[string]any{"results": s.search(query, min(max(cmp.Or(limit, 10), 1), 20))}
	case List:
		out := []any{}
		for _, request := range slices.Backward(s.requests) {
			if s.sees(request) && len(out) < min(max(cmp.Or(limit, 50), 1), 100) {
				out = append(out, payload(request))
			}
		}
		return http.StatusOK, map[string]any{"requests": out}
	case Order:
		if s.nobody {
			return refuse(http.StatusNotFound, "User not found")
		}
		s.order = body
		return s.create(body)
	}
	id, _ := strconv.Atoi(requestID.FindStringSubmatch(r.URL.Path)[1])
	i := slices.IndexFunc(s.requests, func(request *Request) bool { return request.ID == id && s.sees(request) })
	if i < 0 {
		return http.StatusNotFound, map[string]any{"status": 404, "error": "Not Found"}
	}
	request := s.requests[i]
	switch call {
	case Cancel:
		// Processing stands for an import that has begun.
		if request.Status == "completed" || request.Status == "processing" {
			return refuse(http.StatusUnprocessableEntity, "Cannot cancel request in "+request.Status+" status")
		}
		request.Status, request.Attention = "failed", false
	case Retry:
		switch {
		case request.Status == "completed", !request.Attention && !slices.Contains([]string{"pending", "awaiting_purchase", "not_found", "failed"}, request.Status):
			return refuse(http.StatusUnprocessableEntity, "Request cannot be retried")
		}
		request.Status, request.Attention = "pending", false
	}
	return http.StatusOK, payload(request)
}

func (s *Shelfarr) sees(r *Request) bool { return s.all || r.User == User }

// words splits text as Open Library does: "Ocean's" is "ocean", and "You'll" is
// "you" and "ll".
func words(text string) []string {
	var out []string
	for _, word := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.In(r, unicode.L, unicode.M, unicode.N, unicode.Cf) && r != '\'' && r != '·'
	}) {
		out = append(out, strings.FieldsFunc(strings.TrimSuffix(word, "'s"), func(r rune) bool { return r == '\'' })...)
	}
	return out
}

// has reports whether a query finds the book: it has every word. With an
// ampersand or a slash in the query, Open Library finds a title or an author,
// but not both together.
func (r Result) has(query string) bool {
	about := [][]string{words(r.Title), words(r.Author), append(slices.Clone(r.Editions), r.ISBN)}
	if !strings.ContainsAny(query, "&/") {
		about = [][]string{slices.Concat(about...)}
	}
	return slices.ContainsFunc(about, func(have []string) bool {
		return !slices.ContainsFunc(words(query), func(word string) bool { return !slices.Contains(have, word) })
	})
}

// search finds the books that have every word of the query. The order is the
// catalog's, so a common title alone can miss the book that is meant.
func (s *Shelfarr) search(query string, limit int) []any {
	out := []any{}
	for _, one := range s.catalog {
		if !one.has(query) || len(out) == limit {
			continue
		}
		key := one.IDs[0]
		if one.ISBN != "" {
			key = "isbn:" + one.ISBN
		}
		sources, editions := []any{}, []any{}
		for _, id := range one.IDs {
			catalog, sourceID, _ := strings.Cut(id, ":")
			sources = append(sources, map[string]any{"source": catalog, "source_id": sourceID, "work_id": id})
		}
		for _, isbn := range one.Editions {
			editions = append(editions, map[string]any{"source": "google_books", "isbn_" + strconv.Itoa(len(isbn)): isbn})
		}
		formats := one.Formats
		if formats == nil {
			formats = []string{"audiobook", "ebook"}
		}
		var year any
		if one.Year > 0 {
			year = one.Year
		}
		out = append(out, map[string]any{
			"work_id": one.IDs[0], "canonical_key": key, "sources": sources, "editions": editions, "title": one.Title, "author": one.Author,
			"year": year, "cover_url": one.Cover, "content_kind": cmp.Or(one.Kind, "book"), "available_book_types": formats,
		})
	}
	return out
}

// workID is the one ID of a book the API shows.
func (b *Book) workID() string {
	for _, catalog := range []string{"hardcover:", "google_books:", "openlibrary:", "dnb:"} {
		if i := slices.IndexFunc(b.IDs, func(id string) bool { return strings.HasPrefix(id, catalog) }); i >= 0 {
			return b.IDs[i]
		}
	}
	return ""
}

func payload(r *Request) map[string]any {
	return map[string]any{
		"id": r.ID, "status": r.Status, "attention_needed": r.Attention, "created_at": r.Created.Format(time.RFC3339),
		"request": map[string]any{"id": r.ID, "status": r.Status, "external_source": r.Source},
		"book":    map[string]any{"title": r.Book.Title, "author": r.Book.Author, "book_type": r.Book.Format, "work_id": r.Book.workID()},
		"user":    map[string]any{"username": r.User},
	}
}

func open(status string) bool {
	return slices.Contains([]string{"pending", "searching", "downloading", "processing", "awaiting_purchase"}, status)
}

func (s *Shelfarr) create(body map[string]any) (int, any) {
	text := func(name string) string { v, _ := body[name].(string); return v }
	format, title, author := text("book_type"), text("title"), text("author")
	if text("work_id") == "" || format != "ebook" && format != "audiobook" {
		return refuse(http.StatusUnprocessableEntity, "Missing required information")
	}
	var ids []string // one per catalog
	given, _ := body["source_work_ids"].([]any)
	for _, one := range append([]any{text("work_id")}, given...) {
		if id, _ := one.(string); !slices.ContainsFunc(ids, func(have string) bool { return sameCatalog(have, id) }) {
			ids = append(ids, id)
		}
	}
	book := s.find(format, ids)
	label := title + " " + strings.ToUpper(format[:1]) + format[1:] + ": This " + format
	if slices.ContainsFunc(s.books, func(b *Book) bool {
		return b.Owned && b.Format == format && (b == book || strings.EqualFold(b.Title, title) && strings.EqualFold(b.Author, author))
	}) {
		return refuse(http.StatusUnprocessableEntity, label+" is already in your library.")
	}
	if slices.ContainsFunc(s.requests, func(r *Request) bool { return r.Book == book && open(r.Status) }) {
		return refuse(http.StatusUnprocessableEntity, label+" already has an active request.")
	}
	if book == nil {
		book = &Book{Format: format, Title: title, Author: author}
		s.books = append(s.books, book)
	}
	for _, id := range ids {
		if !slices.ContainsFunc(book.IDs, func(have string) bool { return sameCatalog(have, id) }) {
			book.IDs = append(book.IDs, id)
		}
	}
	made := s.add(&Request{Book: book, Status: "pending", User: User, Source: cmp.Or(text("external_source"), "api")})
	return http.StatusCreated, map[string]any{"requests": []any{payload(made)}, "queued": false, "warnings": []any{}, "errors": []any{}}
}

func sameCatalog(a, b string) bool {
	a, _, _ = strings.Cut(a, ":")
	b, _, _ = strings.Cut(b, ":")
	return a == b
}
