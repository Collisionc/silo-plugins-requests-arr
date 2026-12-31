package requests

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"log/slog"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httproute"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr"
	"github.com/Silo-Community/silo-plugins-requests-arr/internal/shelfarr"
)

const (
	// maxBookQuery bounds a search on the page. The page's field does as well.
	maxBookQuery = 200
	// pageWait is how long a call waits for Shelfarr. Silo ends it after ten
	// seconds.
	pageWait = 8 * time.Second
	// pageWork bounds what a call began. The page's script waits a bit longer.
	pageWork = 80 * time.Second
	// pageKeep is how long an answer can be asked for again.
	pageKeep = time.Minute
)

var (
	//go:embed page/page.html
	pageHTML string
	//go:embed page/page.css
	pageCSS []byte
	//go:embed page/page.js
	pageJS []byte

	pageTemplate = template.Must(template.New("page").Parse(pageHTML))
)

// BooksPage is a page in Silo's menu to search Shelfarr and to request books
// from it (http_routes.v1). It does not need a Silo that runs requests with a
// plugin. That is also why Silo's approvals, limits and ratings do not apply
// here: the settings say who can use it.
type BooksPage struct {
	pluginv1.UnimplementedHttpRoutesServer
	server     *Server
	wait, keep time.Duration

	mu   sync.Mutex
	runs map[pageCall]*pageRun
}

// pageCall is what the page's script asks for. turn tells it from others like
// it: the script makes the same call again until it is answered.
type pageCall struct{ person, call, query, turn, body string }

// pageRun is the work for a call. Its answer is there when it is done.
type pageRun struct {
	done   chan struct{}
	answer *pluginv1.HandleHTTPResponse
}

// NewBooksPage returns the page. It uses the settings of server.
func NewBooksPage(server *Server) *BooksPage {
	return &BooksPage{server: server, wait: pageWait, keep: pageKeep, runs: map[pageCall]*pageRun{}}
}

// Handle answers with the page, one of its files, or what its script asks for.
// Silo lets only people through who are signed in, and says who they are.
func (b *BooksPage) Handle(ctx context.Context, req *pluginv1.HandleHTTPRequest) (*pluginv1.HandleHTTPResponse, error) {
	server := b.server.current().books()
	viewer, known := httproute.ViewerOf(req)
	person := strconv.Itoa(viewer.UserID) + "/" + viewer.ProfileID
	sent := func(name string) string { return req.GetQuery().GetFields()[name].GetStringValue() }
	closed := ""
	switch {
	case server == nil && viewer.Admin:
		closed = "Shelfarr is not set up yet. Add its address and API token in the settings of the plugin “Sonarr, Radarr & Shelfarr Requests”."
	case server == nil || !known || !server.admits(viewer):
		closed = "You cannot request books here. An administrator can change that."
	}

	call := req.GetMethod() + " " + req.GetPath()
	switch call {
	case "GET /books":
		var page bytes.Buffer
		if err := pageTemplate.Execute(&page, map[string]string{"Closed": closed, "Person": person}); err != nil {
			return nil, err
		}
		return pageFile("text/html", page.Bytes()), nil
	case "GET /books/page.css":
		return pageFile("text/css", pageCSS), nil
	case "GET /books/page.js":
		return pageFile("text/javascript", pageJS), nil
	}
	if closed == "" && sent("for") != person {
		// A browser is signed in to the page for one profile at a time.
		closed = "This page was opened for another profile. Go back to Silo and open it again."
	}
	if closed != "" {
		return pageAnswer(http.StatusForbidden, map[string]any{"error": closed, "closed": true}), nil
	}
	v := visit{client: shelfarr.New(server.URL, server.APIKey), key: []byte(server.APIKey), admin: viewer.Admin, person: person}
	var work func(context.Context) *pluginv1.HandleHTTPResponse
	switch call {
	case "GET /books/search":
		work = func(ctx context.Context) *pluginv1.HandleHTTPResponse { return v.search(ctx, sent("q")) }
	case "GET /books/requests":
		work = v.list
	case "POST /books/requests":
		work = func(ctx context.Context) *pluginv1.HandleHTTPResponse { return v.order(ctx, req) }
	case "POST /books/cancel":
		work = func(ctx context.Context) *pluginv1.HandleHTTPResponse { return v.cancel(ctx, req) }
	default:
		return pageProblem(http.StatusNotFound, "There is nothing here."), nil
	}
	return b.answer(ctx, pageCall{person, call, sent("q"), sent("turn"), string(req.GetBody())}, work)
}

// answer does the work for a call. Shelfarr waits for the slowest of its
// catalogs, which can take longer than Silo waits for the page. Then the script
// is told to make the same call again, which gets the answer of this one. What
// was begun is done to its end, also when the person leaves the page.
func (b *BooksPage) answer(ctx context.Context, call pageCall, work func(context.Context) *pluginv1.HandleHTTPResponse) (*pluginv1.HandleHTTPResponse, error) {
	b.mu.Lock()
	run := b.runs[call]
	if run == nil {
		run = &pageRun{done: make(chan struct{})}
		b.runs[call] = run
		go func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pageWork)
			defer cancel()
			run.answer = work(ctx)
			close(run.done)
			time.AfterFunc(b.keep, func() {
				b.mu.Lock()
				defer b.mu.Unlock()
				delete(b.runs, call)
			})
		}()
	}
	b.mu.Unlock()
	select {
	case <-run.done:
		return run.answer, nil
	case <-time.After(b.wait):
		return pageAnswer(http.StatusAccepted, map[string]any{}), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func pageFile(kind string, body []byte) *pluginv1.HandleHTTPResponse {
	return &pluginv1.HandleHTTPResponse{StatusCode: http.StatusOK, Body: body, Headers: map[string]string{
		"Content-Type": kind + "; charset=utf-8", "Cache-Control": "no-store",
	}}
}

func pageAnswer(status int32, body any) *pluginv1.HandleHTTPResponse {
	raw, _ := json.Marshal(body) // there is nothing in it that could not be
	out := pageFile("application/json", raw)
	out.StatusCode = status
	return out
}

// pageProblem answers with what went wrong, in words for people. The status is
// never 502 or 504: some proxies put a page of their own in the place of those.
func pageProblem(status int32, text string) *pluginv1.HandleHTTPResponse {
	return pageAnswer(status, map[string]any{"error": text})
}

// readSent reads what the page's script sent. Another website can make a browser
// send a form to Silo, but not JSON.
func readSent(req *pluginv1.HandleHTTPRequest, into any) bool {
	kind, _, err := mime.ParseMediaType(httproute.Header(req, "Content-Type"))
	return err == nil && kind == "application/json" && json.Unmarshal(req.GetBody(), into) == nil
}

// visit is one call from a person who can use the page.
type visit struct {
	client *shelfarr.Client
	key    []byte
	admin  bool
	person string // see shelfarr.Order.For
}

// foundBook is a search result on the page.
type foundBook struct {
	Title   string        `json:"title"`
	Author  string        `json:"author"`
	Year    int32         `json:"year"`
	Cover   string        `json:"cover"`
	Works   []string      `json:"works"` // its IDs, see madeRequest
	Formats []foundFormat `json:"formats"`
}

// foundFormat is a format of a book. It can be requested unless it has a state:
// then it was, and Shelfarr has not given up.
type foundFormat struct {
	Name  string     `json:"name"`
	Order string     `json:"order"` // to send back for a request
	State *bookState `json:"state"`
}

// bookState is a request in the words of the page.
type bookState struct {
	ID     int    `json:"id"` // 0 when it is somebody else's
	Label  string `json:"label"`
	Detail string `json:"detail"`
	Tone   string `json:"tone"` // "good", "bad" or neither
}

// madeRequest is one in the list of a person's own.
type madeRequest struct {
	bookState
	Title   string    `json:"title"`
	Author  string    `json:"author"`
	Work    string    `json:"work"` // one of the book's IDs
	Format  string    `json:"format"`
	Created time.Time `json:"created"`
	Live    bool      `json:"live"`   // more is to come
	Cancel  bool      `json:"cancel"` // it can be cancelled
	Again   bool      `json:"again"`  // the book can be requested again
}

// search finds books, and says which of them are requested or there already.
func (v visit) search(ctx context.Context, query string) *pluginv1.HandleHTTPResponse {
	query = clip(query, maxBookQuery)
	if query == "" {
		return pageProblem(http.StatusBadRequest, "Enter a title, an author or an ISBN.")
	}
	var (
		group    sync.WaitGroup
		requests []shelfarr.Request
	)
	group.Go(func() {
		var err error
		if requests, err = v.client.List(ctx, shelfarr.MaxList); err != nil {
			// Shelfarr takes no second request for a book, so this does no harm.
			logProblem(ctx, slog.LevelWarn, "reading the book requests for a search failed", "error", err)
		}
	})
	books, err := v.client.Search(ctx, query)
	group.Wait()
	if err != nil {
		return v.unavailable(ctx, shelfarr.ScopeSearch, err)
	}
	out := []foundBook{}
	for _, book := range books {
		if slices.ContainsFunc(out, func(b foundBook) bool { return b.Works[0] == book.WorkID }) {
			continue
		}
		found := foundBook{Works: book.WorkIDs()}
		for _, format := range []string{ebook, audiobook} {
			match := bookMatch(book, format, nil)
			if match == nil {
				continue
			}
			title := match.GetTitle()
			found.Title, found.Author, found.Year, found.Cover = title.GetName(), title.GetCreator(), title.GetYear(), match.GetImageUrl()
			one := foundFormat{Name: versionName(format), Order: v.seal(bookOrder(title))}
			if i := slices.IndexFunc(requests, func(r shelfarr.Request) bool { return r.Is(found.Works, format) && !r.Dead() }); i >= 0 {
				state := v.state(requests[i])
				one.State = &state
			}
			found.Formats = append(found.Formats, one)
		}
		if len(found.Formats) > 0 {
			out = append(out, found)
		}
	}
	return pageAnswer(http.StatusOK, map[string]any{"books": out})
}

// list returns what this person requested on the page, the newest first.
func (v visit) list(ctx context.Context) *pluginv1.HandleHTTPResponse {
	all, err := v.client.List(ctx, shelfarr.MaxList)
	if err != nil {
		return v.unavailable(ctx, shelfarr.ScopeRead, err)
	}
	out := []madeRequest{}
	for _, r := range all {
		if r.For() != v.person {
			continue
		}
		out = append(out, madeRequest{
			bookState: v.state(r), Title: clipText(r.Book.Title), Author: clipText(r.Book.Author), Work: r.Book.WorkID, Format: versionName(r.Book.Type),
			Created: r.CreatedAt, Live: r.Live(), Again: r.Dead(),
			Cancel: r.Status != shelfarr.Completed && r.Status != shelfarr.Processing && !r.Cancelled(),
		})
	}
	return pageAnswer(http.StatusOK, map[string]any{"requests": out})
}

func (v visit) state(r shelfarr.Request) bookState {
	out := bookState{}
	if r.For() == v.person {
		out.ID = r.ID
	}
	switch shown := bookView(r); {
	case r.Status == shelfarr.Completed:
		out.Label, out.Tone = "Downloaded", "good"
	case r.Cancelled():
		out.Label = "Cancelled"
	case shown.Phase == attention:
		out.Label, out.Detail, out.Tone = cmp.Or(shown.Label, "Needs attention"), shown.Reason, "bad"
	case r.Status == shelfarr.Pending:
		out.Label = "Requested"
	default:
		out.Label, out.Detail = shown.Label, shown.Detail
	}
	return out
}

// order requests a format of a book that was found.
func (v visit) order(ctx context.Context, req *pluginv1.HandleHTTPRequest) *pluginv1.HandleHTTPResponse {
	var sent struct {
		Order string `json:"order"`
	}
	order, ok := shelfarr.Order{}, readSent(req, &sent)
	if ok {
		order, ok = v.unseal(sent.Order)
	}
	if !ok {
		return pageProblem(http.StatusBadRequest, "This search is out of date. Search again.")
	}
	order.For = v.person
	made, err := v.client.Create(ctx, order)
	switch _, _, refused := arr.Refused(err); {
	case err == nil:
		return pageAnswer(http.StatusOK, v.state(made))
	case errors.Is(err, shelfarr.ErrInLibrary):
		return pageAnswer(http.StatusOK, bookState{Label: "Downloaded", Detail: "The book server already has this book.", Tone: "good"})
	case errors.Is(err, shelfarr.ErrActive):
		return pageAnswer(http.StatusOK, bookState{Label: "Already requested"})
	case refused:
		logProblem(ctx, slog.LevelWarn, "Shelfarr refused a request from the books page", "error", err)
		if v.admin {
			return pageProblem(http.StatusServiceUnavailable, "Shelfarr rejected the request: "+whyRefused(err)+".")
		}
		return pageProblem(http.StatusServiceUnavailable, notPlaced)
	}
	logProblem(ctx, slog.LevelWarn, "the outcome of a request from the books page is unknown", "error", err)
	return pageProblem(http.StatusServiceUnavailable, "The book server did not confirm the request. It may have been placed: check your requests before you try again.")
}

// cancel ends one of the person's own requests.
func (v visit) cancel(ctx context.Context, req *pluginv1.HandleHTTPRequest) *pluginv1.HandleHTTPResponse {
	var sent struct {
		ID int `json:"id"`
	}
	const gone = "This request is no longer there."
	if !readSent(req, &sent) || sent.ID <= 0 {
		return pageProblem(http.StatusBadRequest, gone)
	}
	r, err := v.client.Get(ctx, sent.ID)
	if err == nil && r.For() != v.person {
		return pageProblem(http.StatusNotFound, gone)
	}
	if err == nil {
		r, err = v.client.Cancel(ctx, sent.ID)
	}
	switch shelfarr.StatusCode(err) {
	case http.StatusNotFound:
		return pageProblem(http.StatusNotFound, gone)
	case http.StatusUnprocessableEntity:
		return pageProblem(http.StatusConflict, "This request can no longer be cancelled.")
	}
	if err != nil {
		return v.unavailable(ctx, shelfarr.ScopeWrite, err)
	}
	return pageAnswer(http.StatusOK, v.state(r))
}

// unavailable answers when Shelfarr cannot be used. Only administrators are
// told why, because only they can change it.
func (v visit) unavailable(ctx context.Context, scope string, err error) *pluginv1.HandleHTTPResponse {
	logProblem(ctx, slog.LevelWarn, "Shelfarr did not answer the books page", "needs", scope, "error", err)
	code := shelfarr.StatusCode(err)
	switch {
	case !v.admin:
		return pageProblem(http.StatusServiceUnavailable, "The book server is not available. Try again later.")
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return pageProblem(http.StatusServiceUnavailable, "Shelfarr does not accept the token, or it lacks the "+scope+" scope.")
	}
	return pageProblem(http.StatusServiceUnavailable, arr.UnavailableReason("Shelfarr", err))
}

// seal packs an order for the page, and unseal takes it back. It is signed, so
// only what Shelfarr found can be requested. The key is known to every process
// of the plugin, because the next call can be answered by another one.
func (v visit) seal(order shelfarr.Order) string {
	raw, _ := json.Marshal(order)
	return base64.RawURLEncoding.EncodeToString(append(v.sign(raw), raw...))
}

func (v visit) unseal(sealed string) (order shelfarr.Order, ok bool) {
	raw, err := base64.RawURLEncoding.DecodeString(sealed)
	if err != nil || len(raw) < sha256.Size || !hmac.Equal(raw[:sha256.Size], v.sign(raw[sha256.Size:])) {
		return order, false
	}
	err = json.Unmarshal(raw[sha256.Size:], &order)
	return order, err == nil
}

func (v visit) sign(raw []byte) []byte {
	mac := hmac.New(sha256.New, v.key)
	mac.Write(raw)
	return mac.Sum(nil)
}
