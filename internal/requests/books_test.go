package requests

import (
	"cmp"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/config"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/shelfarr"
	"github.com/Silo-Community/silo-plugins-requests-arr/internal/shelfarr/shelfarrtest"
)

// duneWork is the ID Dune is found with. Shelfarr shows the one of Hardcover
// once the book was ordered.
const duneWork = "openlibrary:OL893415W"

var duneBook = shelfarrtest.Result{
	IDs: []string{duneWork, "hardcover:312460"}, ISBN: "9780441172719", Title: "Dune", Author: "Frank Herbert", Year: 1965,
	Cover: "https://example.org/dune.jpg",
}

// bookTitle is duneBook as Silo keeps it.
func bookTitle(format string) *pluginv1.RequestTitle {
	return &pluginv1.RequestTitle{MediaType: format, Name: "Dune", Creator: "Frank Herbert", Year: 1965, ExternalIds: map[string]string{
		"shelfarr": duneWork, "shelfarr_lookup": duneWork + "|Dune|Frank Herbert",
		"openlibrary_work": "OL893415W", "hardcover": "312460", "isbn": "9780441172719",
	}}
}

// emmaBook is another book, and emmaTitle is it as Silo keeps it.
var emmaBook = shelfarrtest.Result{IDs: []string{"hardcover:2"}, Title: "Emma", Author: "Jane Austen", Year: 1815}

func emmaTitle() *pluginv1.RequestTitle {
	return &pluginv1.RequestTitle{MediaType: audiobook, Name: "Emma", Creator: "Jane Austen", Year: 1815, ExternalIds: map[string]string{
		"shelfarr": "hardcover:2", "shelfarr_lookup": "hardcover:2|Emma|Jane Austen", "hardcover": "2",
	}}
}

// withBooks starts a plugin with all services and a Shelfarr, whose catalogs
// know duneBook unless the test names others.
func withBooks(t testing.TB, catalog ...shelfarrtest.Result) *world {
	t.Helper()
	w := newWorld(t)
	w.addBooks(catalog...)
	return w
}

func (w *world) addBooks(catalog ...shelfarrtest.Result) {
	if len(catalog) == 0 {
		catalog = []shelfarrtest.Result{duneBook}
	}
	w.books = shelfarrtest.New(w.t, w.clock.now, catalog...)
	w.configure(func(s settings) { s[bookServer] = &service{URL: w.books.URL, APIKey: shelfarrtest.Token} })
}

func (w *world) find(req *pluginv1.FindRequestTitlesRequest) []*pluginv1.RequestTitleMatch {
	w.t.Helper()
	resp, err := w.plugin.FindTitles(w.t.Context(), req)
	if err != nil {
		w.t.Fatal(err)
	}
	if err := requestsystem.ValidateFoundTitles(req.GetMediaType(), resp); err != nil {
		w.t.Fatal(err)
	}
	return resp.GetTitles()
}

func (w *world) search(format, query string) []*pluginv1.RequestTitleMatch {
	w.t.Helper()
	return w.find(&pluginv1.FindRequestTitlesRequest{MediaType: format, By: &pluginv1.FindRequestTitlesRequest_Query{Query: query}})
}

// lookup finds a title again before it is requested. Silo sends nothing but
// its IDs, and takes no answer that has another ID in the place of one of them.
func (w *world) lookup(format string, ids map[string]string) *pluginv1.RequestTitleMatch {
	w.t.Helper()
	found := w.find(&pluginv1.FindRequestTitlesRequest{MediaType: format, By: &pluginv1.FindRequestTitlesRequest_Title{
		Title: &pluginv1.RequestTitle{MediaType: format, ExternalIds: ids},
	}})
	if len(found) == 0 {
		return nil
	}
	for key, id := range found[0].GetTitle().GetExternalIds() {
		if asked := ids[key]; asked != "" && asked != id {
			w.t.Errorf("Silo refuses the title: its %s is %q instead of %q", key, id, asked)
		}
	}
	return found[0]
}

func TestShelfarrConfiguration(t *testing.T) {
	w := withBooks(t)
	url := w.books.URL + "/"
	entry := map[string]any{"url": url, "api_key": shelfarrtest.Token}
	if err := config.ValidateManifestGlobalValue(declared(t), bookServer, entry); err != nil {
		t.Fatal(err)
	}
	for _, save := range []bool{false, true} {
		if resp := w.check(t, bookServer, entry, save); !resp.GetOk() {
			t.Fatalf("checking Shelfarr: %v", resp)
		}
	}
	if made := w.books.Requests(); len(made) != 0 {
		t.Fatalf("checking Shelfarr ordered %v", made)
	}
	if resp := w.check(t, bookServer, nil, true); !resp.GetOk() {
		t.Fatalf("removing Shelfarr: %v", resp)
	}
	if resp := w.check(t, bookServer, map[string]any{"url": url}, true); resp.GetFieldErrors()["api_key"] == "" {
		t.Fatal("accepted missing token")
	}
	mixed, err := w.plugin.Describe(t.Context(), nil)
	if err != nil || !slices.Equal(mixed.GetMediaTypes(), []string{movie, series, audiobook}) ||
		!slices.Equal(mixed.GetPermissions()[0].GetMediaTypes(), []string{movie, series}) {
		t.Fatalf("mixed services: %v %v", mixed, err)
	}
	if err := w.plugin.Configure(t.Context(), []*pluginv1.ConfigEntry{{Key: bookServer, Value: values("url", url, "api_key", shelfarrtest.Token)}}); err != nil {
		t.Fatal(err)
	}
	got, err := w.plugin.Describe(t.Context(), nil)
	if err != nil || !got.Ready || !slices.Equal(got.MediaTypes, []string{audiobook}) || len(got.Permissions) != 0 {
		t.Fatalf("books alone: %v %v", got, err)
	}
	if err := requestsystem.ValidateDescription(got); err != nil {
		t.Fatal(err)
	}
	form, err := w.plugin.RuleForm(t.Context(), &pluginv1.RequestRuleFormRequest{MediaType: audiobook, BeforeSave: true})
	if err != nil || requestsystem.ValidateRuleForm(form) != nil || len(form.GetFieldErrors()) == 0 {
		t.Fatalf("book rule: %v %v", form, err)
	}
	preview, err := w.plugin.DescribeRules(t.Context(), &pluginv1.DescribeRequestRulesRequest{MediaType: ebook})
	if err != nil || requestsystem.ValidateRuleDescriptions(0, preview) != nil || preview.Outcomes[0].Detail != "Shelfarr" {
		t.Fatalf("book rule preview: %v %v", preview, err)
	}
	if err := w.plugin.Configure(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := w.plugin.FindTitles(t.Context(), &pluginv1.FindRequestTitlesRequest{MediaType: audiobook}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("search without a server: %v", err)
	}
}

// A token that passes the check can do everything an order needs.
func TestShelfarrCheckSaysWhatIsWrong(t *testing.T) {
	const wrongPlace = "Shelfarr does not answer here. Check the address and application prefix."
	for name, test := range map[string]struct {
		prepare     func(s *shelfarrtest.Shelfarr)
		field, want string
	}{
		"cannot search":     {func(s *shelfarrtest.Shelfarr) { s.Allow(shelfarr.ScopeRead, shelfarr.ScopeWrite) }, "api_key", "The token lacks search:read."},
		"cannot order":      {func(s *shelfarrtest.Shelfarr) { s.Allow(shelfarr.ScopeRead, shelfarr.ScopeSearch) }, "api_key", "The token lacks requests:write."},
		"can do nothing":    {func(s *shelfarrtest.Shelfarr) { s.Allow() }, "api_key", "The token lacks requests:read, search:read and requests:write."},
		"token of nobody":   {(*shelfarrtest.Shelfarr).AsNobody, "api_key", "This token belongs to no user and cannot order. Create one in Shelfarr under Profile > API tokens."},
		"token is unknown":  {func(s *shelfarrtest.Shelfarr) { s.Intercept(replies(401, "")) }, "api_key", "Shelfarr does not accept this token."},
		"something else":    {func(s *shelfarrtest.Shelfarr) { s.Intercept(replies(200, "<html>Sign in</html>")) }, "url", wrongPlace},
		"another prefix":    {func(s *shelfarrtest.Shelfarr) { s.Intercept(replies(404, "")) }, "url", wrongPlace},
		"nothing is there":  {func(s *shelfarrtest.Shelfarr) { s.Intercept(down) }, "url", "Shelfarr is not answering."},
		"it does not start": {func(s *shelfarrtest.Shelfarr) { s.Intercept(replies(502, "")) }, "url", "Shelfarr is not answering."},
	} {
		t.Run(name, func(t *testing.T) {
			w := withBooks(t)
			test.prepare(w.books)
			resp := w.check(t, bookServer, map[string]any{"url": w.books.URL, "api_key": shelfarrtest.Token}, true)
			if got := resp.GetFieldErrors()[test.field]; got != test.want {
				t.Errorf("the check says %v, want %q", resp, test.want)
			}
			if made := w.books.Requests(); len(made) != 0 {
				t.Errorf("it ordered %v", made)
			}
		})
	}
}

// Only audiobooks can be found and requested.
func TestNoEbooks(t *testing.T) {
	w := withBooks(t)
	for name, req := range map[string]*pluginv1.FindRequestTitlesRequest{
		"search": {MediaType: ebook, By: &pluginv1.FindRequestTitlesRequest_Query{Query: "dune"}},
		"lookup": {MediaType: ebook, By: &pluginv1.FindRequestTitlesRequest_Title{Title: bookTitle(ebook)}},
	} {
		if got, err := w.plugin.FindTitles(t.Context(), req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: %v %v", name, got, err)
		}
	}
	for _, preview := range []bool{true, false} {
		if got := w.act(alice, &pluginv1.RequestActionRequest{Kind: kindCreate, Title: bookTitle(ebook), Preview: preview}); got.GetRefused().GetCode() != "unsupported" {
			t.Errorf("preview %v: %v", preview, got)
		}
	}
	w.deliver()
	w.has()
}

func TestShelfarrSearchAndLookup(t *testing.T) {
	w := withBooks(t,
		shelfarrtest.Result{IDs: []string{"hardcover:99"}, Title: "Dune", Author: "Brian Herbert", Cover: "http://private/cover", Formats: []string{audiobook}},
		duneBook,
		shelfarrtest.Result{IDs: []string{"hardcover:98"}, Title: "Dune", Author: "Only an ebook", Formats: []string{ebook}},
		shelfarrtest.Result{IDs: []string{duneWork}, Title: "Dune twice", Author: "Frank Herbert"},
		shelfarrtest.Result{IDs: []string{"hardcover:45"}, Title: "Dune", Author: "Frank Herbert", Kind: "comic"},
		shelfarrtest.Result{IDs: []string{"wrong"}, Title: "Dune", Author: "Frank Herbert"},
	)
	matches := w.search(audiobook, " dune Herbert ")
	if len(matches) != 2 || matches[0].ImageUrl != "" || matches[1].ImageUrl != "https://example.org/dune.jpg" {
		t.Fatalf("matches: %v", matches)
	}
	selected := matches[1].Title
	if !proto.Equal(selected, bookTitle(audiobook)) {
		t.Fatalf("book metadata: %v", selected)
	}
	// Silo sends only the external IDs. A different process must be able
	// to re-find the same work, even with an earlier hit of the same name.
	w.restart()
	if got := w.lookup(audiobook, selected.ExternalIds); !proto.Equal(got.GetTitle(), selected) {
		t.Fatalf("lookup: %v", got)
	}
	if w.host.commits != 0 {
		t.Fatal("search wrote a request")
	}
}

// Silo knows a book by the IDs its own catalogs use, and by other names than
// Shelfarr.
func TestShelfarrIDsForTheLibrary(t *testing.T) {
	for name, test := range map[string]struct {
		book shelfarrtest.Result
		want map[string]string
	}{
		"every catalog": {
			shelfarrtest.Result{IDs: []string{"google_books:B1hSG45JCX4C", "openlibrary:OL893415W", "hardcover:312460", "dnb:107544"}, ISBN: "0441172717"},
			map[string]string{"googlebooks": "B1hSG45JCX4C", "openlibrary_work": "OL893415W", "hardcover": "312460", "dnb": "107544", "isbn": "0441172717"},
		},
		"the ISBN of an edition":   {shelfarrtest.Result{IDs: []string{duneWork}, Editions: []string{"9780441172719"}}, map[string]string{"openlibrary_work": "OL893415W", "isbn": "9780441172719"}},
		"an ISBN with dashes":      {shelfarrtest.Result{IDs: []string{duneWork}, ISBN: "978-0-441-17271-9"}, map[string]string{"openlibrary_work": "OL893415W", "isbn": "9780441172719"}},
		"an ISBN that is none":     {shelfarrtest.Result{IDs: []string{duneWork}, ISBN: "unknown"}, map[string]string{"openlibrary_work": "OL893415W"}},
		"a catalog nobody can use": {shelfarrtest.Result{IDs: []string{duneWork, "comic_vine:4050"}}, map[string]string{"openlibrary_work": "OL893415W"}},
	} {
		t.Run(name, func(t *testing.T) {
			test.book.Title = "Dune"
			found := withBooks(t, test.book).search(audiobook, "dune")
			if len(found) != 1 {
				t.Fatalf("found %v", found)
			}
			got := maps.Clone(found[0].Title.ExternalIds)
			if got[bookServer] != test.book.IDs[0] {
				t.Errorf("Shelfarr's ID is %q", got[bookServer])
			}
			delete(got, bookServer)
			delete(got, lookupID)
			if !maps.Equal(got, test.want) {
				t.Errorf("IDs %v, want %v", got, test.want)
			}
		})
	}
}

// The catalogs need not answer a lookup as they did the search before it. A
// book that was found can still be requested.
func TestShelfarrLookupOfTheSameBook(t *testing.T) {
	// More than one answer holds, and all of them before the book.
	var common []shelfarrtest.Result
	for i := range 25 {
		common = append(common, shelfarrtest.Result{IDs: []string{fmt.Sprintf("hardcover:%d", i+1)}, Title: "Dune", Author: fmt.Sprintf("Author %d", i+1)})
	}
	now := func(change func(book *shelfarrtest.Result)) []shelfarrtest.Result {
		book := duneBook
		change(&book)
		return []shelfarrtest.Result{book}
	}
	const google = "B1hSG45JCX4C"
	for name, test := range map[string]struct {
		catalog  []shelfarrtest.Result
		found    bool
		without  []string // the IDs that are not confirmed
		searches int
	}{
		"a catalog that was silent leads":  {now(func(b *shelfarrtest.Result) { b.IDs = []string{"google_books:" + google, duneWork} }), true, []string{"hardcover"}, 1},
		"its title is common":              {append(common, duneBook), true, nil, 1},
		"it has no ISBN":                   {now(func(b *shelfarrtest.Result) { b.ISBN = "" }), true, []string{"isbn"}, 1},
		"it has another ISBN":              {now(func(b *shelfarrtest.Result) { b.ISBN = "9780593099322" }), true, []string{"isbn"}, 1},
		"its ISBN is that of an edition":   {now(func(b *shelfarrtest.Result) { b.ISBN, b.Editions = "9780593099322", []string{"9780441172719"} }), true, nil, 1},
		"it goes by another ID":            {now(func(b *shelfarrtest.Result) { b.IDs = []string{"hardcover:312460", duneWork} }), true, nil, 1},
		"another catalog does not answer":  {now(func(b *shelfarrtest.Result) { b.IDs = []string{duneWork} }), true, []string{"hardcover"}, 1},
		"another catalog has another ID":   {now(func(b *shelfarrtest.Result) { b.IDs = []string{duneWork, "hardcover:7"} }), true, []string{"hardcover"}, 1},
		"its author is missing":            {now(func(b *shelfarrtest.Result) { b.Author = "" }), true, nil, 2},
		"its title is of another language": {now(func(b *shelfarrtest.Result) { b.Title = "Der Wüstenplanet" }), true, nil, 2},
		"its own catalog does not answer":  {now(func(b *shelfarrtest.Result) { b.IDs = []string{"hardcover:312460"} }), true, []string{"openlibrary_work"}, 1},
		"it is another book":               {now(func(b *shelfarrtest.Result) { b.IDs = []string{"hardcover:7"} }), false, nil, 2},
		"it is only an ebook":              {now(func(b *shelfarrtest.Result) { b.Formats = []string{ebook} }), false, nil, 2},
	} {
		t.Run(name, func(t *testing.T) {
			w := withBooks(t, test.catalog...)
			asked := bookTitle(audiobook).ExternalIds
			match := w.lookup(audiobook, asked)
			if (match != nil) != test.found {
				t.Fatalf("found %v", match)
			}
			if got := w.books.Count(shelfarrtest.Search); got != test.searches {
				t.Errorf("%d searches, want %d", got, test.searches)
			}
			if match == nil {
				return
			}
			for _, key := range test.without {
				delete(asked, key)
			}
			if id := match.Title.ExternalIds["googlebooks"]; id == google {
				asked["googlebooks"] = id // another ID to know it by
			}
			if got := match.Title.ExternalIds; !maps.Equal(got, asked) {
				t.Errorf("IDs %v, want %v", got, asked)
			}
		})
	}
}

// Without an ISBN the title alone is the second try.
func TestShelfarrLookupWithoutAnISBN(t *testing.T) {
	book := duneBook
	book.ISBN = ""
	w := withBooks(t, book)
	asked := w.search(audiobook, "dune")[0].Title.ExternalIds
	book.Author = "F. Herbert"
	w.books.Know(book)
	if w.lookup(audiobook, asked) == nil || w.books.Count(shelfarrtest.Search) != 3 {
		t.Errorf("not found again after %d searches", w.books.Count(shelfarrtest.Search))
	}

	// Without an author, that was the first try already.
	book.Author = ""
	w = withBooks(t, book)
	asked = w.search(audiobook, "dune")[0].Title.ExternalIds
	w.books.Know()
	if w.lookup(audiobook, asked) != nil || w.books.Count(shelfarrtest.Search) != 2 {
		t.Errorf("found a book that is gone, or searched %d times", w.books.Count(shelfarrtest.Search))
	}
}

func TestShelfarrLookupUsesISBNWhenTitleMisses(t *testing.T) {
	w := withBooks(t,
		shelfarrtest.Result{IDs: []string{"hardcover:12"}, Title: "Dune", Author: "Frank Herbert"},
		shelfarrtest.Result{IDs: []string{duneWork}, Title: "Der Wüstenplanet", ISBN: "9780441172719"},
	)
	if match := w.lookup(audiobook, bookTitle(audiobook).ExternalIds); match.GetTitle().GetExternalIds()[bookServer] != duneWork {
		t.Fatalf("lookup by ISBN: %v", match)
	}
}

// What a person types finds a book whose title is written in another way.
func TestShelfarrLookupOfATitleWithPunctuation(t *testing.T) {
	for typed, title := range map[string]string{
		"eats shoots leaves": "Eats, Shoots & Leaves", "sapiens homo": "Sapiens/Homo Deus (box set)", "ocean eleven": "OCEAN'S Eleven",
		"places you ll go": "Oh, the Places You'll Go!", "étranger": "L’Étranger", "дюна": "Дюна: Мессия!", "whose book": "Whose book? | James's",
		"دانشمند": "می\u200cخواهم دانشمند شوم", "artificial": "Intel·ligència artificial",
	} {
		// When the author is written anew, the title alone still finds the book.
		for searches, author := range []string{"A. B. O'Sé-Smith", "Smith, A. B."} {
			book := shelfarrtest.Result{IDs: []string{duneWork}, Title: title, Author: "A. B. O'Sé-Smith"}
			w := withBooks(t, book)
			found := w.search(audiobook, typed)
			if len(found) != 1 {
				t.Fatalf("%s: found %v", title, found)
			}
			book.Author = author
			w.books.Know(book)
			if w.lookup(audiobook, found[0].Title.ExternalIds) == nil || w.books.Count(shelfarrtest.Search) != 2+searches {
				t.Errorf("%s of %s: not found again after %d searches", title, author, w.books.Count(shelfarrtest.Search))
			}
		}
	}
}

// IDs the plugin did not make lead nowhere, and Shelfarr is not asked.
func TestShelfarrLookupOfForeignIDs(t *testing.T) {
	w := withBooks(t)
	for name, change := range map[string]func(ids map[string]string){
		"no work":              func(ids map[string]string) { delete(ids, bookServer) },
		"no catalog":           func(ids map[string]string) { ids[bookServer] = "OL893415W" },
		"another catalog":      func(ids map[string]string) { ids[bookServer] = "comic_vine:4050" },
		"words of another":     func(ids map[string]string) { ids[lookupID] = "hardcover:1|Dune|Frank Herbert" },
		"words that are a lot": func(ids map[string]string) { ids[lookupID] += strings.Repeat(" more", 60) },
	} {
		ids := bookTitle(audiobook).ExternalIds
		change(ids)
		if got := w.lookup(audiobook, ids); got != nil {
			t.Errorf("%s: found %v", name, got)
		}
	}
	other := w.find(&pluginv1.FindRequestTitlesRequest{MediaType: audiobook, By: &pluginv1.FindRequestTitlesRequest_Title{Title: bookTitle(ebook)}})
	if len(other) != 0 || w.books.Count(shelfarrtest.Search) != 0 {
		t.Errorf("found %v after %d searches", other, w.books.Count(shelfarrtest.Search))
	}
}

// What a book is found again by has to fit into an ID.
func TestShelfarrLookupOfALongTitle(t *testing.T) {
	for name, book := range map[string]shelfarrtest.Result{
		"words":                    {Title: strings.Repeat("Überwinterung ", 40)},
		"one word":                 {Title: strings.Repeat("沙丘", 60), ISBN: "9780441172719"},
		"no room for the author":   {Title: strings.Repeat("a", 233), Author: "Frank Herbert"},
		"just room for the author": {Title: strings.Repeat("a", 220), Author: "Frank Herbert"},
		"some room for the author": {Title: strings.Repeat("a", 224), Author: "Frank Herbert"},
	} {
		t.Run(name, func(t *testing.T) {
			book.IDs, book.Title = []string{duneWork}, strings.TrimSpace(book.Title)
			w := withBooks(t, book, shelfarrtest.Result{IDs: []string{"hardcover:1"}, Title: "Dune"})
			found := w.search(audiobook, cmp.Or(book.Author, book.ISBN, book.Title))
			if len(found) != 1 {
				t.Fatalf("found %v", found)
			}
			hint := found[0].Title.ExternalIds[lookupID]
			if len(hint) > requestsystem.MaxIDBytes || !utf8.ValidString(hint) {
				t.Errorf("the hint has %d bytes: %q", len(hint), hint)
			}
			if ends, ok := map[string]string{"words": " Überwinterung", "just room for the author": "a|Frank Herbert", "some room for the author": "a|Frank"}[name]; ok && !strings.HasSuffix(hint, ends) {
				t.Errorf("the hint is %q, want it to end with %q", hint, ends)
			}
			if got := w.lookup(audiobook, found[0].Title.ExternalIds); !proto.Equal(got.GetTitle(), found[0].Title) {
				t.Errorf("lookup: %v", got)
			}
		})
	}
}

func TestShelfarrCheckAndSearchErrors(t *testing.T) {
	for _, code := range []int{200, 302, 401, 403, 500} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			w := withBooks(t)
			w.books.Intercept(func(rw http.ResponseWriter, r *http.Request) bool {
				// The server fails the test if somebody goes there.
				rw.Header().Set("Location", w.books.URL+"/api/v1/redirected")
				return replies(code, fmt.Sprintf(`{"message":"%s"}`, shelfarrtest.Token))(rw, r)
			})
			resp := w.check(t, bookServer, map[string]any{"url": w.books.URL, "api_key": shelfarrtest.Token}, true)
			if resp.GetOk() || strings.Contains(resp.String(), shelfarrtest.Token) {
				t.Fatalf("bad connection check: %v", resp)
			}
			for name, req := range map[string]*pluginv1.FindRequestTitlesRequest{
				"search": {MediaType: audiobook, By: &pluginv1.FindRequestTitlesRequest_Query{Query: "Dune"}},
				"lookup": {MediaType: audiobook, By: &pluginv1.FindRequestTitlesRequest_Title{Title: bookTitle(audiobook)}},
			} {
				if _, err := w.plugin.FindTitles(t.Context(), req); status.Code(err) != codes.Unavailable || strings.Contains(err.Error(), shelfarrtest.Token) {
					t.Errorf("bad %s error: %v", name, err)
				}
			}
		})
	}
}
