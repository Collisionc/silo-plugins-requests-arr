package requests

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/config"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/shelfarr"
)

const bookToken = "shf_test_token"
const duneWork = "openlibrary:OL893415W"

func bookTitle(format string) *pluginv1.RequestTitle {
	return bookMatch(shelfarr.Book{WorkID: duneWork, Title: "Dune", Author: "Frank Herbert", Year: "1965"}, format).Title
}

// The application prefix, bearer authentication and JSON envelopes follow
// Shelfarr's API::V1 controllers. Keep the tests independent of real accounts.
func withBooks(t *testing.T, handler http.HandlerFunc) *world {
	t.Helper()
	w := newWorld(t)
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+bookToken || r.Header.Get("X-Api-Key") != "" ||
			!strings.HasPrefix(r.URL.Path, "/books/api/v1/") || strings.Contains(r.RequestURI, bookToken) {
			t.Errorf("unexpected request to %s", r.URL.Path)
			http.Error(rw, "", http.StatusUnauthorized)
			return
		}
		rw.Header().Set("Content-Type", "application/json")
		handler(rw, r)
	}))
	t.Cleanup(server.Close)
	w.configure(func(s settings) { s[bookServer] = &service{URL: server.URL + "/books", APIKey: bookToken} })
	return w
}

func TestShelfarrConfiguration(t *testing.T) {
	w := withBooks(t, func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.RequestURI() != "/books/api/v1/requests?limit=1" {
			t.Errorf("connection check: %s %s", r.Method, r.RequestURI)
		}
		fmt.Fprint(rw, `{"requests":[]}`)
	})
	url := w.config[bookServer].URL + "/"
	entry := map[string]any{"url": url, "api_key": bookToken}
	if err := config.ValidateManifestGlobalValue(declared(t), bookServer, entry); err != nil {
		t.Fatal(err)
	}
	for _, save := range []bool{false, true} {
		if resp := w.check(t, bookServer, entry, save); !resp.GetOk() {
			t.Fatalf("checking Shelfarr: %v", resp)
		}
	}
	if resp := w.check(t, bookServer, nil, true); !resp.GetOk() {
		t.Fatalf("removing Shelfarr: %v", resp)
	}
	if resp := w.check(t, bookServer, map[string]any{"url": url}, true); resp.GetFieldErrors()["api_key"] == "" {
		t.Fatal("accepted missing token")
	}
	mixed, err := w.plugin.Describe(t.Context(), nil)
	if err != nil || !slices.Equal(mixed.GetMediaTypes(), []string{movie, series, ebook, audiobook}) ||
		!slices.Equal(mixed.GetPermissions()[0].GetMediaTypes(), []string{movie, series}) {
		t.Fatalf("mixed services: %v %v", mixed, err)
	}
	if err := w.plugin.Configure(t.Context(), []*pluginv1.ConfigEntry{{Key: bookServer, Value: values("url", url, "api_key", bookToken)}}); err != nil {
		t.Fatal(err)
	}
	got, err := w.plugin.Describe(t.Context(), nil)
	if err != nil || !got.Ready || !slices.Equal(got.MediaTypes, []string{ebook, audiobook}) || len(got.Permissions) != 0 {
		t.Fatalf("books alone: %v %v", got, err)
	}
	if err := requestsystem.ValidateDescription(got); err != nil {
		t.Fatal(err)
	}
	form, err := w.plugin.RuleForm(t.Context(), &pluginv1.RequestRuleFormRequest{MediaType: ebook, BeforeSave: true})
	if err != nil || requestsystem.ValidateRuleForm(form) != nil || len(form.GetFieldErrors()) == 0 {
		t.Fatalf("book rule: %v %v", form, err)
	}
	preview, err := w.plugin.DescribeRules(t.Context(), &pluginv1.DescribeRequestRulesRequest{MediaType: audiobook})
	if err != nil || requestsystem.ValidateRuleDescriptions(0, preview) != nil || preview.Outcomes[0].Detail != "Shelfarr" {
		t.Fatalf("book rule preview: %v %v", preview, err)
	}
	if err := w.plugin.Configure(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := w.plugin.FindTitles(t.Context(), &pluginv1.FindRequestTitlesRequest{MediaType: ebook}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("search without a server: %v", err)
	}
}

func TestShelfarrSearchAndLookup(t *testing.T) {
	const query = "Dune & Herbert + 1965"
	w := withBooks(t, func(rw http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method != "GET" || r.URL.Path != "/books/api/v1/search" || q.Get("limit") != "20" || q.Get("content_kind") != "book" ||
			(q.Get("q") != query && q.Get("q") != "Dune") {
			t.Errorf("unexpected search: %s %s", r.Method, r.RequestURI)
		}
		fmt.Fprint(rw, `{"results":[
			{"work_id":"hardcover:99","title":"Dune","author":"Someone else","cover_url":"http://private/cover","available_book_types":["ebook"]},
			{"work_id":"openlibrary:OL893415W","canonical_key":"isbn:978-0-441-17271-9","title":"Dune","author":"Frank Herbert","year":1965,"cover_url":"https://example.org/dune.jpg","available_book_types":["ebook","audiobook"]},
			{"work_id":"openlibrary:OL893415W","title":"Duplicate"},
			{"work_id":"hardcover:45","content_kind":"comic","title":"Comic"},
			{"work_id":"wrong","title":"Unusable"}
		]}`)
	})
	find := func(req *pluginv1.FindRequestTitlesRequest) []*pluginv1.RequestTitleMatch {
		t.Helper()
		resp, err := w.plugin.FindTitles(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		if err := requestsystem.ValidateFoundTitles(req.MediaType, resp); err != nil {
			t.Fatal(err)
		}
		return resp.Titles
	}
	search := &pluginv1.FindRequestTitlesRequest{MediaType: ebook, By: &pluginv1.FindRequestTitlesRequest_Query{Query: query}}
	matches := find(search)
	if len(matches) != 2 || matches[0].ImageUrl != "" || matches[1].ImageUrl != "https://example.org/dune.jpg" {
		t.Fatalf("matches: %v", matches)
	}
	selected := matches[1].Title
	if selected.Name != "Dune" || selected.Creator != "Frank Herbert" || selected.Year != 1965 ||
		selected.ExternalIds["openlibrary"] != "OL893415W" || selected.ExternalIds["isbn"] != "9780441172719" || strings.Contains(selected.String(), query) {
		t.Fatalf("book metadata: %v", selected)
	}
	// Silo sends only the external IDs. A different process must be able
	// to re-find the same work, even with an earlier hit of the same name.
	w.restart()
	asked := &pluginv1.RequestTitle{MediaType: ebook, ExternalIds: selected.ExternalIds}
	lookup := &pluginv1.FindRequestTitlesRequest{MediaType: ebook, By: &pluginv1.FindRequestTitlesRequest_Title{Title: asked}}
	if got := find(lookup); len(got) != 1 || !proto.Equal(got[0].Title, selected) {
		t.Fatalf("lookup: %v", got)
	}
	asked.ExternalIds["isbn"] = "9999999999999"
	if got := find(lookup); len(got) != 0 {
		t.Fatalf("conflicting IDs: %v", got)
	}
	search.MediaType = audiobook
	if got := find(search); len(got) != 1 || got[0].Title.ExternalIds[bookServer] != duneWork {
		t.Fatalf("audiobooks: %v", got)
	}
	if w.host.commits != 0 {
		t.Fatal("search wrote a request")
	}
}

func TestShelfarrCheckAndSearchErrors(t *testing.T) {
	for _, code := range []int{200, 302, 401, 403, 500} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			w := withBooks(t, func(rw http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/redirected") {
					t.Error("followed a redirect with the token")
				}
				rw.Header().Set("Location", "/books/api/v1/redirected")
				rw.WriteHeader(code)
				fmt.Fprintf(rw, `{"message":"%s"}`, bookToken)
			})
			resp := w.check(t, bookServer, map[string]any{"url": w.config[bookServer].URL, "api_key": bookToken}, true)
			if resp.GetOk() || strings.Contains(resp.String(), bookToken) {
				t.Fatalf("bad connection check: %v", resp)
			}
			_, err := w.plugin.FindTitles(t.Context(), &pluginv1.FindRequestTitlesRequest{MediaType: ebook, By: &pluginv1.FindRequestTitlesRequest_Query{Query: "Dune"}})
			if status.Code(err) != codes.Unavailable || strings.Contains(err.Error(), bookToken) {
				t.Fatalf("bad search error: %v", err)
			}
		})
	}
}

func TestShelfarrLookupUsesISBNWhenTitleMisses(t *testing.T) {
	w := withBooks(t, func(rw http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("q") {
		case "Dune":
			fmt.Fprint(rw, `{"results":[{"work_id":"hardcover:12","title":"Dune"}]}`)
		case "9780441172719":
			fmt.Fprint(rw, `{"results":[{"work_id":"openlibrary:OL893415W","title":"Dune","canonical_key":"isbn:9780441172719"}]}`)
		default:
			t.Errorf("unexpected query %q", r.URL.RawQuery)
		}
	})
	title := bookTitle(ebook)
	title.ExternalIds["isbn"] = "9780441172719"
	match, err := w.plugin.FindTitles(t.Context(), &pluginv1.FindRequestTitlesRequest{
		MediaType: ebook, By: &pluginv1.FindRequestTitlesRequest_Title{Title: title},
	})
	if err != nil || len(match.GetTitles()) != 1 || match.Titles[0].Title.ExternalIds[bookServer] != duneWork {
		t.Fatalf("lookup by ISBN: %v %v", match, err)
	}
}

const bookRequests = "/books/api/v1/requests"

func remoteBook(id int, format, state string) string {
	return fmt.Sprintf(`{"id":%d,"status":%q,"book":{"work_id":%q,"book_type":%q}}`, id, state, duneWork, format)
}

func TestShelfarrOrders(t *testing.T) {
	var posts, polls atomic.Int32
	w := withBooks(t, func(rw http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET " + bookRequests:
			fmt.Fprint(rw, `{"requests":[]}`)
		case "POST " + bookRequests:
			var order shelfarr.Order
			if err := json.NewDecoder(r.Body).Decode(&order); err != nil || order.Title != "Dune" || order.Author != "Frank Herbert" ||
				order.WorkID != duneWork || order.Year != 1965 || order.ExternalSource != "silo" || r.Header.Get("Content-Type") != "application/json" {
				t.Errorf("order: %+v %v", order, err)
			}
			id := posts.Add(1)
			if id == 1 && order.Type != ebook || id == 2 && order.Type != audiobook {
				t.Errorf("order %d: %s", id, order.Type)
			}
			rw.WriteHeader(http.StatusCreated)
			fmt.Fprintf(rw, `{"requests":[%s],"errors":[]}`, remoteBook(int(id), order.Type, "searching"))
		case "GET " + bookRequests + "/1":
			step := min(polls.Add(1), 3)
			fmt.Fprint(rw, remoteBook(1, ebook, []string{"", "downloading", "processing", "completed"}[step]))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.Error(rw, "", 404)
		}
	})
	title := bookTitle(ebook)
	w.host.grants[alice]["request"] = needsAsking
	id := w.request(alice, title, nil)
	w.deliver()
	w.shows(id, waiting, "Waiting for approval")
	w.offers(id, actApprove, actDecline, actCancel)
	if posts.Load() != 0 {
		t.Fatal("sent before approval")
	}
	w.do(boss, kindApprove, id)
	w.deliver()
	w.shows(id, working, "Searching")
	if strings.Contains(string(w.record(id).Data), bookToken) || !slices.Equal(w.parts(id), []string{"Ebook: Searching"}) {
		t.Fatalf("record: %v", w.record(id))
	}
	if resp := w.act(bob, &pluginv1.RequestActionRequest{Kind: kindCreate, Title: title}); resp.GetRefused().GetCode() != requestsystem.RefusedRequested {
		t.Fatalf("duplicate: %v", resp)
	}
	audio := w.request(bob, bookTitle(audiobook), nil)
	w.deliver()
	w.shows(audio, working, "Searching")
	w.do(bob, kindCancel, audio)
	w.shows(audio, ended, "Cancelled")
	w.restart()
	w.pass(time.Minute)
	w.shows(id, working, "Downloading")
	w.pass(whileDownloading)
	w.shows(id, working, "Finishing download")
	w.pass(time.Minute)
	w.shows(id, working, "Downloaded")
	w.inLibrary(title, &pluginv1.LibraryTitleFacts{Present: true})
	w.shows(id, done, "Available")
	if resp := w.act(bob, &pluginv1.RequestActionRequest{Kind: kindCreate, Title: title, Preview: true}); resp.GetRefused().GetCode() != requestsystem.RefusedAvailable {
		t.Fatalf("already present: %v", resp)
	}
	w.inLibrary(title, &pluginv1.LibraryTitleFacts{Settling: true})
	w.shows(id, done, "Available")
	w.inLibrary(title, &pluginv1.LibraryTitleFacts{})
	w.shows(id, removed, "Removed")
	if posts.Load() != 2 || w.changes() != 0 {
		t.Fatalf("orders: Shelfarr %d, video %d", posts.Load(), w.changes())
	}
}
