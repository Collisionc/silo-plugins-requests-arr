package requests

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/shelfarr"
	"github.com/Silo-Community/silo-plugins-requests-arr/internal/shelfarr/shelfarrtest"
)

// visitor is a person who opens the page, in the headers Silo adds.
type visitor map[string]string

// Silo calls nobody an administrator who is on another than the primary profile.
var (
	admin  = visitor{"X-Silo-User-Id": "1", "X-Silo-User-Role": "admin", "X-Silo-Profile-Id": "p1", "X-Silo-Profile-Primary": "true"}
	parent = visitor{"X-Silo-User-Id": "7", "X-Silo-User-Role": "user", "X-Silo-Profile-Id": "p7", "X-Silo-Profile-Primary": "true"}
	child  = visitor{"X-Silo-User-Id": "7", "X-Silo-User-Role": "user", "X-Silo-Profile-Id": "p8"}
)

const (
	openPage     = "GET /books"
	searchPage   = "GET /books/search?q="
	listPage     = "GET /books/requests"
	orderPage    = "POST /books/requests"
	cancelPage   = "POST /books/cancel"
	notForYou    = "You cannot request audiobooks here. An administrator can change that."
	notForThem   = "This page was opened for another profile. Go back to Silo and open it again."
	outOfDate    = "This search is out of date. Search again."
	notAvailable = "The book server is not available. Try again later."
)

// openTo starts a plugin with a Shelfarr whose page is for these people.
func openTo(t testing.TB, whom string, catalog ...shelfarrtest.Result) *world {
	t.Helper()
	w := withBooks(t, catalog...)
	w.configure(func(s settings) { s[bookServer].BooksPage = whom })
	return w
}

// page makes a call and returns the answer.
func (w *world) page(who visitor, call string, send any) (status int32, body string) {
	w.t.Helper()
	resp := w.serve(w.call(who, call, send))
	return resp.GetStatusCode(), string(resp.GetBody())
}

func (w *world) serve(req *pluginv1.HandleHTTPRequest) *pluginv1.HandleHTTPResponse {
	w.t.Helper()
	resp, err := w.web.Handle(w.t.Context(), req)
	if err != nil {
		w.t.Fatal(err)
	}
	return resp
}

// call is what the page's script asks for, the way Silo passes it on.
func (w *world) call(who visitor, call string, send any) *pluginv1.HandleHTTPRequest {
	method, path, _ := strings.Cut(call, " ")
	path, query, _ := strings.Cut(path, "?q=")
	w.turns++
	req := &pluginv1.HandleHTTPRequest{Method: method, Path: path, Headers: maps.Clone(who), Query: values(
		"q", query, "theme", "dark", "for", who["X-Silo-User-Id"]+"/"+who["X-Silo-Profile-Id"], "turn", strconv.Itoa(w.turns),
	)}
	if send != nil {
		req.Headers["Content-Type"] = "application/json"
		req.Body, _ = json.Marshal(send)
	}
	return req
}

// finds searches on the page.
func (w *world) finds(who visitor, query string) []foundBook {
	w.t.Helper()
	var out struct{ Books []foundBook }
	status, body := w.page(who, searchPage+query, nil)
	if err := json.Unmarshal([]byte(body), &out); err != nil || status != 200 {
		w.t.Fatalf("a search for %q: %d %s", query, status, body)
	}
	return out.Books
}

// lists returns the requests the page shows as the person's own.
func (w *world) lists(who visitor) []madeRequest {
	w.t.Helper()
	var out struct{ Requests []madeRequest }
	status, body := w.page(who, listPage, nil)
	if err := json.Unmarshal([]byte(body), &out); err != nil || status != 200 {
		w.t.Fatalf("the list: %d %s", status, body)
	}
	return out.Requests
}

// orders requests a book that was found and returns what the page says then.
func (w *world) orders(who visitor, format foundFormat) bookState {
	w.t.Helper()
	var out bookState
	status, body := w.page(who, orderPage, map[string]any{"order": format.Order})
	if err := json.Unmarshal([]byte(body), &out); err != nil || status != 200 {
		w.t.Fatalf("an order: %d %s", status, body)
	}
	return out
}

// fails checks that a call is answered with a problem.
func (w *world) fails(who visitor, call string, send any, status int32, text string) {
	w.t.Helper()
	want, _ := json.Marshal(map[string]string{"error": text})
	if got, body := w.page(who, call, send); got != status || body != string(want) {
		w.t.Errorf("%s: %d %s, want %d %s", call, got, body, status, want)
	}
}

func TestBooksPageIsForWhomAnAdministratorLetsIn(t *testing.T) {
	people := map[string]visitor{
		"admin": admin, "parent": parent, "child": child, "no profile": {"X-Silo-User-Id": "7", "X-Silo-User-Role": "user"},
		"nobody": {}, "nobody in particular": {"X-Silo-User-Id": "0", "X-Silo-User-Role": "admin", "X-Silo-Profile-Primary": "true"},
	}
	for whom, want := range map[string][]string{
		"": {"admin"}, forAdmins: {"admin"}, "new in a later version": {"admin"},
		forPrimary: {"admin", "parent"}, forEveryone: {"admin", "child", "no profile", "parent"},
	} {
		w := openTo(t, whom)
		sealed := w.finds(admin, "dune")[0].Formats[0].Order
		w.books.Intercept(func(_ http.ResponseWriter, r *http.Request) bool {
			w.t.Errorf("%q: somebody else asked Shelfarr for %s", whom, r.URL.Path)
			return false
		})
		var got []string
		for name, who := range people {
			status, body := w.page(who, openPage, nil)
			if status != 200 {
				t.Errorf("the page for %s: %d", name, status)
			}
			if strings.Contains(body, `id="search"`) {
				got = append(got, name)
				continue
			}
			if !strings.Contains(body, notForYou) || strings.Contains(body, "<script") {
				t.Errorf("the page for %s is not closed: %s", name, body)
			}
			// Nor does the page's address help.
			for _, call := range []string{searchPage + "dune", listPage, orderPage, cancelPage, "GET /books/other"} {
				status, body := w.page(who, call, map[string]any{"order": sealed, "id": 1})
				if status != http.StatusForbidden || body != `{"closed":true,"error":"`+notForYou+`"}` {
					t.Errorf("%s for %s: %d %s", call, name, status, body)
				}
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%q lets in %v, want %v", whom, got, want)
		}
	}
}

func TestBooksPageWithoutShelfarr(t *testing.T) {
	const setUp = "Shelfarr is not set up yet. Add its address and API token in the settings of the plugin “Sonarr, Radarr & Shelfarr Requests”."
	w := openTo(t, forEveryone)
	w.configure(func(s settings) { s[bookServer].APIKey = "" })
	for who, want := range map[*visitor]string{&admin: setUp, &parent: notForYou} {
		if status, body := w.page(*who, listPage, nil); status != http.StatusForbidden || !strings.Contains(body, strings.ReplaceAll(want, "&", `\u0026`)) {
			t.Errorf("the list: %d %s, want %q", status, body, want)
		}
		if _, body := w.page(*who, openPage, nil); !strings.Contains(body, strings.ReplaceAll(want, "&", "&amp;")) || strings.Contains(body, "<script") {
			t.Errorf("the page does not say %q: %s", want, body)
		}
	}
}

// The page is a file that asks for two others, and its script knows the page.
func TestBooksPageFiles(t *testing.T) {
	w := withBooks(t)
	files := map[string]string{}
	for path, kind := range map[string]string{"/books": "text/html", "/books/page.css": "text/css", "/books/page.js": "text/javascript"} {
		resp := w.serve(w.call(admin, "GET "+path, nil))
		want := map[string]string{"Content-Type": kind + "; charset=utf-8", "Cache-Control": "no-store"}
		if resp.GetStatusCode() != 200 || !maps.Equal(resp.GetHeaders(), want) || len(resp.GetBody()) == 0 {
			t.Errorf("%s: %d %v", path, resp.GetStatusCode(), resp.GetHeaders())
		}
		files[path] = string(resp.GetBody())
	}
	html, script := files["/books"], files["/books/page.js"]
	if !strings.Contains(html, ` data-person="1/p1"`) {
		t.Error("the page does not know whom it is for")
	}
	for _, path := range regexp.MustCompile(`(?:src|href)="(books/[^"]+)"`).FindAllStringSubmatch(html, -1) {
		if files["/"+path[1]] == "" {
			t.Errorf("the page needs %s, which is not there", path[1])
		}
		delete(files, "/"+path[1])
	}
	if len(files) != 1 {
		t.Errorf("the page does not use all of its files: %v", slices.Collect(maps.Keys(files)))
	}
	for _, id := range regexp.MustCompile(`byId\("([^"]+)"\)`).FindAllStringSubmatch(script, -1) {
		if !strings.Contains(html, ` id="`+id[1]+`"`) {
			t.Errorf("the script needs an element %q", id[1])
		}
	}
	for _, path := range regexp.MustCompile(`call\("([a-z]+)`).FindAllStringSubmatch(script, -1) {
		if status, _ := w.page(admin, "GET /books/"+path[1]+"?q=dune", nil); status == http.StatusNotFound && path[1] != "cancel" {
			t.Errorf("the script calls %s, which is not there", path[1])
		}
	}
	w.fails(admin, "GET /books/other", nil, http.StatusNotFound, "There is nothing here.")
	w.fails(admin, "POST /books", nil, http.StatusNotFound, "There is nothing here.")
}

// The page runs on Silo's own address. A title that is a script must stay a
// title, and nothing but the page's own files may run or be asked.
func TestBooksPageRunsNothingElse(t *testing.T) {
	_, html := withBooks(t).page(admin, openPage, nil)
	policy := regexp.MustCompile(`http-equiv="Content-Security-Policy" content="([^"]+)"`).FindStringSubmatch(html)
	if policy == nil {
		t.Fatal("the page has no policy")
	}
	for _, rule := range []string{
		"default-src 'none'", "script-src 'self'", "connect-src 'self'", "base-uri 'none'", "form-action 'none'",
		"require-trusted-types-for 'script'", "trusted-types 'none'",
	} {
		if !slices.Contains(strings.Split(policy[1], "; "), rule) {
			t.Errorf("the policy %q lacks %q", policy[1], rule)
		}
	}
	if strings.Index(html, "Content-Security-Policy") > strings.Index(html, "<link") {
		t.Error("the policy comes after what it is about")
	}
	if found := regexp.MustCompile(`(?i)<script[^>]*>[^<]|<style|\s(style|on[a-z]+)=`).FindString(html); found != "" {
		t.Errorf("the page has %q in it, which its policy forbids", found)
	}
	if found := regexp.MustCompile(`(?i)innerHTML|outerHTML|insertAdjacent|document\.write|\beval\b|new Function|DOMParser|createContextualFragment|setHTML|srcdoc`).Find(pageJS); found != nil {
		t.Errorf("the script uses %s", found)
	}
}

// What the page's script reads.
func TestBooksPageAnswers(t *testing.T) {
	w := openTo(t, forEveryone)
	w.books.Put(maria, shelfarr.Downloading, duneIn(ebook)) // says nothing about the audiobook
	w.books.AsAdmin()
	sealed := regexp.MustCompile(`"order":"[\w-]{100,}"`)
	status, body := w.page(parent, searchPage+"dune", nil)
	want := `{"books":[{"title":"Dune","author":"Frank Herbert","year":1965,"cover":"https://example.org/dune.jpg","works":["openlibrary:OL893415W","hardcover:312460"],"formats":[` +
		`{"name":"Audiobook","order":"…","state":null}]}]}`
	if got := sealed.ReplaceAllString(body, `"order":"…"`); status != 200 || got != want {
		t.Errorf("search: %d %s, want %s", status, got, want)
	}
	status, body = w.page(parent, orderPage, map[string]any{"order": w.finds(parent, "dune")[0].Formats[0].Order})
	if want := `{"id":2,"label":"Requested","detail":"","tone":""}`; status != 200 || body != want {
		t.Errorf("order: %d %s, want %s", status, body, want)
	}
	_, body = w.page(child, searchPage+"dune", nil)
	if want := `"state":{"id":0,"label":"Requested","detail":"","tone":""}}]}]}`; !strings.HasSuffix(body, want) {
		t.Errorf("what somebody else requested: %s, want …%s", body, want)
	}
	status, body = w.page(parent, listPage, nil)
	want = `{"requests":[{"id":2,"label":"Requested","detail":"","tone":"","title":"Dune","author":"Frank Herbert","work":"hardcover:312460","format":"Audiobook",` +
		`"created":"2027-03-01T12:00:00Z","live":true,"cancel":true,"again":false}]}`
	if status != 200 || body != want {
		t.Errorf("list: %d %s, want %s", status, body, want)
	}
	for _, call := range []string{searchPage + "nothing", listPage} {
		if status, body := w.page(child, call, nil); status != 200 || !strings.HasSuffix(body, "[]}") {
			t.Errorf("%s: %d %s, want an empty list", call, status, body)
		}
	}
}

func TestBooksPageSearch(t *testing.T) {
	w := openTo(t, forEveryone,
		shelfarrtest.Result{IDs: []string{"hardcover:99"}, Title: "Dune", Author: "Brian Herbert", Cover: "http://private/cover", Formats: []string{audiobook}},
		duneBook,
		shelfarrtest.Result{IDs: []string{"hardcover:98"}, Title: "Dune", Author: "Only an ebook", Formats: []string{ebook}},
		shelfarrtest.Result{IDs: []string{duneWork}, Title: "Dune twice", Author: "Frank Herbert"},
		shelfarrtest.Result{IDs: []string{"hardcover:45"}, Title: "Dune", Author: "Frank Herbert", Kind: "comic"},
		shelfarrtest.Result{IDs: []string{"wrong"}, Title: "Dune", Author: "Frank Herbert"},
	)
	// Shelfarr shows a book it knows by the ID of another catalog.
	w.books.Put(us, shelfarr.Completed, duneIn(audiobook))
	w.books.Put(us, shelfarr.Failed, duneIn(ebook))
	found := w.finds(parent, " Dune\tHerbert ")
	if len(found) != 2 || found[0].Author != "Brian Herbert" || found[0].Cover != "" || len(found[0].Formats) != 1 || found[1].Title != "Dune" {
		t.Fatalf("found %+v", found)
	}
	formats := found[1].Formats
	if len(formats) != 1 || !reflect.DeepEqual(formats[0].State, &bookState{Label: "Downloaded", Tone: "good"}) {
		t.Errorf("the formats of Dune are %+v", formats)
	}

	// Who cannot be told about requests can still search.
	w.books.Intercept(func(rw http.ResponseWriter, r *http.Request) bool {
		return strings.HasSuffix(r.URL.Path, "/requests") && replies(500, "")(rw, r)
	})
	if found := w.finds(parent, "dune"); len(found) != 2 || found[1].Formats[0].State != nil {
		t.Errorf("without the requests: %+v", found)
	}
	w.books.Intercept(nil)

	before := w.books.Count(shelfarrtest.Search)
	w.fails(parent, searchPage, nil, http.StatusBadRequest, "Enter a title, an author or an ISBN.")
	w.fails(parent, searchPage+" \n ", nil, http.StatusBadRequest, "Enter a title, an author or an ISBN.")
	if n := w.books.Count(shelfarrtest.Search); n != before {
		t.Error("searched for nothing")
	}
	w.books.Intercept(func(_ http.ResponseWriter, r *http.Request) bool {
		if n := len([]rune(r.URL.Query().Get("q"))); n > maxBookQuery {
			t.Errorf("a search with %d letters", n)
		}
		return false
	})
	w.finds(parent, strings.Repeat("沙丘", 500))
}

func TestBooksPageRequest(t *testing.T) {
	w := openTo(t, forEveryone, duneBook, emmaBook)
	w.books.Own(shelfarrtest.Book{Format: audiobook, Title: "Emma", IDs: emmaBook.IDs})
	formats := w.finds(child, "dune")[0].Formats
	if got, want := w.orders(child, formats[0]), (bookState{ID: 1, Label: "Requested"}); got != want {
		t.Errorf("the page says %+v, want %+v", got, want)
	}
	want := map[string]any{
		"work_id": duneWork, "source_work_ids": []any{duneWork, "hardcover:312460"}, "book_type": audiobook,
		"title": "Dune", "author": "Frank Herbert", "year": 1965., "external_source": "silo:7/p8",
	}
	if got := w.books.Ordered(); !reflect.DeepEqual(got, want) {
		t.Errorf("ordered %v, want %v", got, want)
	}
	// It is there already, or on its way. Neither is a mistake.
	if got, want := w.orders(parent, formats[0]), (bookState{Label: "Already requested"}); got != want {
		t.Errorf("a second request: %+v, want %+v", got, want)
	}
	if got, want := w.orders(parent, w.finds(parent, "emma")[0].Formats[0]), (bookState{Label: "Downloaded", Detail: "The book server already has this book.", Tone: "good"}); got != want {
		t.Errorf("a book that is there: %+v, want %+v", got, want)
	}
	w.has("silo pending")
	if w.host.commits != 0 {
		t.Error("the page wrote a request to Silo")
	}
}

// Whatever a browser sends, only a book that Shelfarr found can be requested.
func TestBooksPageTakesOnlyWhatWasFound(t *testing.T) {
	w := openTo(t, forEveryone)
	sealed := w.finds(parent, "dune")[0].Formats[0].Order
	middle := len(sealed) / 2
	other := "A"
	if sealed[middle] == 'A' {
		other = "B"
	}
	for name, order := range map[string]string{
		"nothing": "", "no order": "?", "too short": "AAAA", "changed": sealed[:middle] + other + sealed[middle+1:], "cut off": sealed[:middle],
		"unsigned": sealed[43:], "signed by another": visit{key: []byte("another")}.seal(shelfarr.Order{WorkID: duneWork, Type: audiobook, Title: "Dune"}),
		"an ebook": visit{key: []byte(shelfarrtest.Token)}.seal(shelfarr.Order{WorkID: duneWork, Type: ebook, Title: "Dune"}),
	} {
		t.Run(name, func(t *testing.T) {
			w.fails(parent, orderPage, map[string]any{"order": order}, http.StatusBadRequest, outOfDate)
		})
	}
	// A form on another website can send a person's browser here, but not as
	// JSON.
	w.books.Put(us, shelfarr.Pending, duneIn(ebook))
	w.books.Change(1, func(r *shelfarrtest.Request) { r.Source = "silo:7/p7" })
	for _, kind := range []string{"", "text/plain", "application/x-www-form-urlencoded", "multipart/form-data; boundary=x", "text/plain; application/json", "application/json;;"} {
		for _, path := range []string{"/books/requests", "/books/cancel"} {
			req := w.call(parent, "POST "+path, map[string]any{"order": sealed, "id": 1})
			req.Headers["Content-Type"] = kind
			if resp := w.serve(req); resp.GetStatusCode() != http.StatusBadRequest {
				t.Errorf("%s of type %q: %v", path, kind, resp)
			}
		}
	}
	w.has("silo pending")
	if n := w.books.Count(shelfarrtest.Order) + w.books.Count(shelfarrtest.Cancel); n != 0 {
		t.Errorf("%d changes were tried", n)
	}

	// Another process of the plugin takes it as well.
	w.restart()
	w.orders(parent, foundFormat{Order: sealed})
	w.has("silo pending", "silo pending")
}

func TestBooksPageStates(t *testing.T) {
	const check = "An administrator needs to check the book request."
	for _, test := range []struct {
		status    string
		attention bool
		want      bookState
		can       string
	}{
		{shelfarr.Pending, false, bookState{Label: "Requested"}, "live cancel"},
		{shelfarr.Pending, true, bookState{Label: "Needs attention", Detail: check, Tone: "bad"}, "live cancel"},
		{shelfarr.Searching, false, bookState{Label: "Searching"}, "live cancel"},
		{shelfarr.Downloading, false, bookState{Label: "Downloading"}, "live cancel"},
		{shelfarr.Processing, false, bookState{Label: "Finishing download"}, "live"},
		{shelfarr.AwaitingPurchase, false, bookState{Label: "Awaiting purchase", Detail: check, Tone: "bad"}, "live cancel"},
		{shelfarr.NotFound, false, bookState{Label: "No release found yet", Detail: "The book server will search again."}, "live cancel"},
		{shelfarr.NotFound, true, bookState{Label: "No release found", Detail: check, Tone: "bad"}, "cancel again"},
		{shelfarr.Failed, true, bookState{Label: "Download failed", Detail: check, Tone: "bad"}, "cancel again"},
		{shelfarr.Failed, false, bookState{Label: "Cancelled"}, "again"},
		{shelfarr.Completed, false, bookState{Label: "Downloaded", Tone: "good"}, ""},
		{shelfarr.Completed, true, bookState{Label: "Downloaded", Tone: "good"}, ""},
		{"new in a later version", false, bookState{Label: "Waiting for an update"}, "cancel"},
	} {
		t.Run(fmt.Sprint(test.status, test.attention), func(t *testing.T) {
			w := openTo(t, forEveryone)
			w.books.Put(us, test.status, duneIn(audiobook))
			w.books.Change(1, func(r *shelfarrtest.Request) { r.Source, r.Attention = "silo:7/p7", test.attention })
			got := w.lists(parent)
			if len(got) != 1 {
				t.Fatalf("the list has %+v", got)
			}
			var can []string
			for _, one := range []struct {
				name string
				is   bool
			}{{"live", got[0].Live}, {"cancel", got[0].Cancel}, {"again", got[0].Again}} {
				if one.is {
					can = append(can, one.name)
				}
			}
			test.want.ID = 1
			if got[0].bookState != test.want || strings.Join(can, " ") != test.can {
				t.Errorf("the list says %+v (%v), want %+v (%s)", got[0].bookState, can, test.want, test.can)
			}
			// The book itself shows the same, or can be requested again.
			state := w.finds(parent, "dune")[0].Formats[0].State
			if (state == nil) != got[0].Again || state != nil && *state != test.want {
				t.Errorf("the book shows %+v", state)
			}
		})
	}
}

func TestBooksPageShowsPeopleTheirOwn(t *testing.T) {
	w := openTo(t, forEveryone)
	w.books.AsAdmin()
	for i, source := range []string{"silo:7/p7", "silo:7/p8", "silo:8/p7", "silo:7/p70", "silo:17/p7", "silo:7/", "silo", "web", "silo:1/p1"} {
		w.books.Put(maria, shelfarr.Failed, duneIn(audiobook))
		w.books.Change(i+1, func(r *shelfarrtest.Request) { r.Source = source })
	}
	for name, test := range map[string]struct {
		who  visitor
		want int
	}{
		"the parent": {parent, 1}, "the child": {child, 2}, "the same profile ID of another account": {visitor{"X-Silo-User-Id": "8", "X-Silo-Profile-Id": "p7"}, 3},
		"no profile": {visitor{"X-Silo-User-Id": "7"}, 6}, "the administrator": {admin, 9},
	} {
		if got := w.lists(test.who); len(got) != 1 || got[0].ID != test.want {
			t.Errorf("%s sees %+v, want only request %d", name, got, test.want)
		}
	}
	// The newest is first.
	w.books.Change(2, func(r *shelfarrtest.Request) { r.Source = "silo:7/p7" })
	if got := w.lists(parent); len(got) != 2 || got[0].ID != 2 || got[1].ID != 1 {
		t.Errorf("the list has %+v", got)
	}
}

func TestBooksPageCancel(t *testing.T) {
	const gone = "This request is no longer there."
	w := openTo(t, forEveryone, duneBook, emmaBook)
	w.books.AsAdmin()
	formats := w.finds(parent, "dune")[0].Formats
	w.orders(parent, formats[0])
	w.orders(child, w.finds(child, "emma")[0].Formats[0])
	w.books.Put(maria, shelfarr.Pending, shelfarrtest.Book{Format: audiobook, Title: "Emma", IDs: []string{"hardcover:1"}})

	// What is somebody else's looks like what does not exist.
	for name, id := range map[string]any{"the child's": 2, "Maria's": 3, "one that is not there": 9} {
		t.Run(name, func(t *testing.T) { w.fails(parent, cancelPage, map[string]any{"id": id}, http.StatusNotFound, gone) })
	}
	for _, id := range []any{nil, 0, -1, "1", 1.5} {
		w.fails(parent, cancelPage, map[string]any{"id": id}, http.StatusBadRequest, gone)
	}
	w.books.Set(1, shelfarr.Processing)
	w.fails(parent, cancelPage, map[string]any{"id": 1}, http.StatusConflict, "This request can no longer be cancelled.")
	w.has("silo processing", "silo pending", "maria pending")

	w.books.Set(1, shelfarr.Downloading)
	if status, body := w.page(parent, cancelPage, map[string]any{"id": 1}); status != 200 || body != `{"id":1,"label":"Cancelled","detail":"","tone":""}` {
		t.Errorf("cancelled: %d %s", status, body)
	}
	w.has("silo failed", "silo pending", "maria pending")
	if got := w.finds(parent, "dune")[0].Formats[0]; got.State != nil {
		t.Errorf("the book cannot be requested again: %+v", got.State)
	}
	w.orders(parent, formats[0])
	w.has("silo failed", "silo pending", "maria pending", "silo pending")
}

// An ebook that was requested when that was possible is still there to follow
// and to cancel.
func TestBooksPageKeepsEarlierEbooks(t *testing.T) {
	w := openTo(t, forEveryone)
	w.books.Put(us, shelfarr.Downloading, duneIn(ebook))
	w.books.Change(1, func(r *shelfarrtest.Request) { r.Source = "silo:7/p7" })
	if got := w.lists(parent); len(got) != 1 || got[0].Format != "Ebook" || got[0].Label != "Downloading" || !got[0].Cancel {
		t.Errorf("the list has %+v", got)
	}
	if status, body := w.page(parent, cancelPage, map[string]any{"id": 1}); status != 200 {
		t.Errorf("cancelled: %d %s", status, body)
	}
	w.has("silo failed")
}

// People are told what they can do something about, and only administrators can
// do something about Shelfarr.
func TestBooksPageWhenShelfarrFails(t *testing.T) {
	const (
		unsure  = "The book server did not confirm the request. It may have been placed: check your requests before you try again."
		denied  = "Shelfarr does not accept the token, or it lacks the %s scope."
		refused = "Shelfarr rejected the request: %s."
	)
	for name, test := range map[string]struct {
		fail                         func(http.ResponseWriter, *http.Request) bool
		search, list, order, removed string // what an administrator reads
		people                       string // what others read about an order
	}{
		"it does not answer": {down, "Shelfarr is not answering.", "Shelfarr is not answering.", unsure, "Shelfarr is not answering.", unsure},
		"it is broken":       {replies(500, "Maria"), "Shelfarr is not answering.", "Shelfarr is not answering.", unsure, "Shelfarr is not answering.", unsure},
		"the token is wrong": {
			replies(401, `{"error":"Maria"}`), fmt.Sprintf(denied, "search:read"), fmt.Sprintf(denied, "requests:read"),
			fmt.Sprintf(refused, "it does not accept the token"), fmt.Sprintf(denied, "requests:write"), notPlaced,
		},
		"the scope is missing": {
			replies(403, `{"errors":["Maria"]}`), fmt.Sprintf(denied, "search:read"), fmt.Sprintf(denied, "requests:read"),
			fmt.Sprintf(refused, "the token lacks the requests:write scope"), fmt.Sprintf(denied, "requests:write"), notPlaced,
		},
		"the token is nobody's": {
			func(rw http.ResponseWriter, r *http.Request) bool {
				return r.Method == http.MethodPost && replies(404, `{"errors":["User not found"]}`)(rw, r)
			},
			"", "", fmt.Sprintf(refused, "the token belongs to no user. Create one under Profile > API tokens"), "", notPlaced,
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := openTo(t, forEveryone)
			order := map[string]any{"order": w.finds(admin, "dune")[0].Formats[0].Order}
			w.books.Intercept(test.fail)
			for _, one := range []struct {
				call          string
				send          any
				admin, people string
			}{
				{searchPage + "dune", nil, test.search, notAvailable}, {listPage, nil, test.list, notAvailable},
				{orderPage, order, test.order, test.people}, {cancelPage, map[string]any{"id": 1}, test.removed, notAvailable},
			} {
				if one.admin == "" {
					continue
				}
				w.fails(admin, one.call, one.send, http.StatusServiceUnavailable, one.admin)
				w.fails(parent, one.call, one.send, http.StatusServiceUnavailable, one.people)
			}
			w.has()
		})
	}
}

// Shelfarr can take an order, or give one up, whose answer gets lost. The list
// shows what became of it, and asking again does no harm.
func TestBooksPageWhenAnAnswerIsLost(t *testing.T) {
	w := openTo(t, forEveryone)
	format := w.finds(parent, "dune")[0].Formats[0]
	w.books.Applied(func(string) bool { return false })
	if status, _ := w.page(parent, orderPage, map[string]any{"order": format.Order}); status != http.StatusServiceUnavailable {
		t.Errorf("an order without an answer: %d", status)
	}
	if got := w.lists(parent); len(got) != 1 || got[0].Label != "Requested" {
		t.Errorf("the list has %+v", got)
	}
	if got := w.orders(parent, format); got.Label != "Already requested" {
		t.Errorf("ordered again: %+v", got)
	}
	w.has("silo pending")
	if status, _ := w.page(parent, cancelPage, map[string]any{"id": 1}); status != http.StatusServiceUnavailable {
		t.Errorf("cancelled without an answer: %d", status)
	}
	if got := w.lists(parent); len(got) != 1 || got[0].Label != "Cancelled" {
		t.Errorf("the list has %+v", got)
	}
}

// Silo ends a call after ten seconds, and Shelfarr can need longer. The page
// then asks again, and gets the answer without anything being done twice.
func TestBooksPageWhenShelfarrIsSlow(t *testing.T) {
	if pageWait > 9*time.Second {
		t.Errorf("Silo does not wait %v for the page", pageWait)
	}
	w := openTo(t, forEveryone)
	sealed := w.finds(parent, "dune")[0].Formats[0].Order
	for _, step := range []struct {
		call string
		send any
		asks string
		want string
	}{
		{searchPage + "dune", nil, shelfarrtest.Search, `{"books":[{"title":"Dune",`},
		{orderPage, map[string]any{"order": sealed}, shelfarrtest.Order, `{"id":1,"label":"Requested",`},
		{listPage, nil, shelfarrtest.List, `{"requests":[{"id":1,"label":"Requested",`},
		{cancelPage, map[string]any{"id": 1}, shelfarrtest.Cancel, `{"id":1,"label":"Cancelled",`},
	} {
		t.Run(step.call, func(t *testing.T) {
			before, goOn := w.books.Count(step.asks), make(chan struct{})
			w.books.Intercept(func(http.ResponseWriter, *http.Request) bool { <-goOn; return false })
			req := w.call(parent, step.call, step.send)
			w.web.wait = 10 * time.Millisecond
			for range 3 {
				if resp := w.serve(req); resp.GetStatusCode() != http.StatusAccepted {
					t.Errorf("while Shelfarr is busy: %v", resp)
				}
			}
			close(goOn)
			w.web.wait = 10 * time.Second
			for range 2 { // the first answer can get lost
				if resp := w.serve(req); resp.GetStatusCode() != 200 || !strings.HasPrefix(string(resp.GetBody()), step.want) {
					t.Errorf("then: %v, want %s…", resp, step.want)
				}
			}
			if n := w.books.Count(step.asks) - before; n != 1 {
				t.Errorf("Shelfarr was asked %d times", n)
			}
		})
	}
}

// The answer to a call is for nobody and nothing else, and is not kept.
func TestBooksPageAnswersEachCall(t *testing.T) {
	w := openTo(t, forEveryone)
	w.books.AsAdmin()
	w.orders(parent, w.finds(parent, "dune")[0].Formats[0])
	of, theirs := w.call(parent, listPage, nil), w.call(child, listPage, nil)
	theirs.Query.Fields["turn"] = of.Query.Fields["turn"]
	first := string(w.serve(of).GetBody())
	if other := string(w.serve(theirs).GetBody()); other != `{"requests":[]}` {
		t.Errorf("the child sees %s", other)
	}
	w.books.Set(1, shelfarr.Downloading)
	if again := string(w.serve(of).GetBody()); again != first {
		t.Errorf("the same call is answered with %s, before with %s", again, first)
	}
	if got := w.lists(parent); got[0].Label != "Downloading" {
		t.Errorf("a new call is answered with %+v", got)
	}

	for name, two := range map[string][2]*pluginv1.HandleHTTPRequest{
		"call":  {w.call(parent, listPage, nil), w.call(parent, searchPage, nil)},
		"query": {w.call(parent, searchPage+"dune", nil), w.call(parent, searchPage+"emma", nil)},
		"body":  {w.call(parent, cancelPage, map[string]any{"id": 1}), w.call(parent, cancelPage, map[string]any{"id": 2})},
	} {
		two[1].Query.Fields["turn"] = two[0].Query.Fields["turn"]
		if string(w.serve(two[0]).GetBody()) == string(w.serve(two[1]).GetBody()) {
			t.Errorf("another %s gets the same answer", name)
		}
	}

	w.web = NewBooksPage(w.plugin)
	w.web.keep = 0
	w.lists(parent)
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		w.web.mu.Lock()
		left := len(w.web.runs)
		w.web.mu.Unlock()
		if left == 0 {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("%d answers are kept", left)
		}
	}
}

// A person can close the page right after a click.
func TestBooksPageGoesOnWithoutThePerson(t *testing.T) {
	w := openTo(t, forEveryone)
	sealed := w.finds(parent, "dune")[0].Formats[0].Order
	for _, step := range []struct {
		call string
		send map[string]any
		then string
	}{{orderPage, map[string]any{"order": sealed}, "silo pending"}, {cancelPage, map[string]any{"id": 1}, "silo failed"}} {
		ctx, leave := context.WithCancel(t.Context())
		left := make(chan struct{})
		w.books.Intercept(func(http.ResponseWriter, *http.Request) bool { leave(); <-left; return false })
		req := w.call(parent, step.call, step.send)
		if resp, err := w.web.Handle(ctx, req); !errors.Is(err, context.Canceled) {
			t.Errorf("%s: %v %v, although nobody waits", step.call, resp, err)
		}
		close(left)
		if resp := w.serve(req); resp.GetStatusCode() != 200 {
			t.Errorf("%s: %v", step.call, resp)
		}
		w.has(step.then)
	}
}

// Silo signs a browser in for one profile. A page that is still open for
// another must not go on for the new one.
func TestBooksPageIsForOneProfile(t *testing.T) {
	w := openTo(t, forEveryone)
	order := map[string]any{"order": w.finds(parent, "dune")[0].Formats[0].Order, "id": 1}
	for _, call := range []string{searchPage + "dune", listPage, orderPage, cancelPage} {
		req := w.call(parent, call, order)
		req.Headers["X-Silo-Profile-Id"] = child["X-Silo-Profile-Id"]
		if resp := w.serve(req); resp.GetStatusCode() != http.StatusForbidden || string(resp.GetBody()) != `{"closed":true,"error":"`+notForThem+`"}` {
			t.Errorf("%s: %v", call, resp)
		}
	}
	w.has()
}

// The log has neither who asked nor for what, nor where Shelfarr is.
func TestBooksPageLogs(t *testing.T) {
	var out bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	defer slog.SetDefault(before)

	w := openTo(t, forEveryone)
	sealed := w.finds(parent, "dune")[0].Formats[0].Order
	for _, fail := range []func(http.ResponseWriter, *http.Request) bool{down, replies(422, `{"errors":["Maria: `+shelfarrtest.Token+`"]}`)} {
		w.books.Intercept(fail)
		w.page(parent, searchPage+"secret words", nil)
		w.page(parent, listPage, nil)
		w.page(parent, orderPage, map[string]any{"order": sealed})
		w.page(parent, cancelPage, map[string]any{"id": 1})
	}
	for _, line := range []string{"Shelfarr did not answer the books page", "reading the book requests for a search failed", "Shelfarr refused a request from the books page", "the outcome of a request from the books page is unknown"} {
		if !strings.Contains(out.String(), line) {
			t.Errorf("nothing was logged about %q:\n%s", line, out.String())
		}
	}
	for _, secret := range []string{strings.TrimPrefix(w.books.URL, "http://"), "127.0.0.1", shelfarrtest.Token, "secret", "Maria", "Dune", "p7", sealed} {
		if strings.Contains(out.String(), secret) {
			t.Errorf("the log names %q:\n%s", secret, out.String())
		}
	}
}
