package shelfarr

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/shelfarr/shelfarrtest"
)

var hailMary = shelfarrtest.Result{
	IDs: []string{"google_books:bUv1DwAAQBAJ", "openlibrary:OL21745884W"}, ISBN: "0593135202", Editions: []string{"9780593135204"},
	Title: "Project Hail Mary", Author: "Andy Weir", Year: 2021,
}

func order(format string, ids ...string) Order {
	return Order{WorkID: ids[0], WorkIDs: ids, Type: format, Title: "Project Hail Mary", Author: "Andy Weir", Year: 2021}
}

func start(t *testing.T) (*Client, *shelfarrtest.Shelfarr) {
	s := shelfarrtest.New(t, time.Now, hailMary)
	return New(s.URL+"/", shelfarrtest.Token), s
}

func TestSearch(t *testing.T) {
	c, _ := start(t)
	books, err := c.Search(t.Context(), "hail mary & weir")
	if err != nil || len(books) != 0 {
		t.Fatalf("a word no book has: %v %v", books, err)
	}
	books, err = c.Search(t.Context(), "hail mary weir")
	if err != nil || len(books) != 1 || !slices.Equal(books[0].WorkIDs(), hailMary.IDs) || books[0].Year != "2021" || books[0].Editions[0].ISBN13 != "9780593135204" {
		t.Fatalf("books: %+v %v", books, err)
	}
}

func TestCreateAndFollow(t *testing.T) {
	c, s := start(t)
	// Shelfarr knows the book by the ID of another catalog as well, and that is
	// the one it answers with.
	s.Put(shelfarrtest.User, Failed, shelfarrtest.Book{Format: "ebook", Title: "Project Hail Mary", IDs: []string{"google_books:bUv1DwAAQBAJ", "openlibrary:OL21745884W"}})
	made, err := c.Create(t.Context(), order("ebook", "openlibrary:OL21745884W"))
	if err != nil || made.ID != 2 || made.Book.WorkID != "google_books:bUv1DwAAQBAJ" || !made.Ours() || !made.Live() || made.CreatedAt.IsZero() {
		t.Fatalf("made %+v %v", made, err)
	}
	if !made.Is([]string{"openlibrary:OL21745884W", "google_books:bUv1DwAAQBAJ"}, "ebook") || made.Is([]string{"google_books:bUv1DwAAQBAJ"}, "audiobook") || made.Is([]string{"openlibrary:OL21745884W"}, "ebook") {
		t.Errorf("%+v is for the wrong book", made)
	}
	if got, err := c.Get(t.Context(), 2); err != nil || got != made {
		t.Errorf("got %+v %v", got, err)
	}
	if all, err := c.List(t.Context(), MaxList); err != nil || len(all) != 2 || all[0] != made || all[1].Ours() || !all[1].Dead() {
		t.Errorf("listed %+v %v", all, err)
	}
	if _, err := c.Get(t.Context(), 3); StatusCode(err) != http.StatusNotFound {
		t.Errorf("a request that is not there: %v", err)
	}
}

func TestRequestStates(t *testing.T) {
	for _, test := range []struct {
		status    string
		attention bool
		want      string
	}{
		{Pending, false, "live"}, {Searching, false, "live"}, {Downloading, false, "live"}, {Processing, false, "live"},
		{Searching, true, "live stuck"}, {AwaitingPurchase, false, "live stuck"},
		// Shelfarr searches again by itself until it gives up.
		{NotFound, false, "live"}, {NotFound, true, "dead stuck"},
		// It asks for attention when it gave up, and not when a person did.
		{Failed, true, "dead stuck"}, {Failed, false, "cancelled dead stuck"},
		{Completed, false, ""}, {Completed, true, ""}, {"new in a later version", false, ""},
	} {
		r := Request{Status: test.status, Attention: test.attention}
		var got []string
		for name, is := range map[string]bool{"live": r.Live(), "dead": r.Dead(), "stuck": r.Stuck(), "cancelled": r.Cancelled()} {
			if is {
				got = append(got, name)
			}
		}
		slices.Sort(got)
		if strings.Join(got, " ") != test.want {
			t.Errorf("%s, attention %v: %v, want %q", test.status, test.attention, got, test.want)
		}
	}
}

func TestRefusals(t *testing.T) {
	c, s := start(t)
	book := shelfarrtest.Book{Format: "ebook", Title: "Project Hail Mary", Author: "Andy Weir", IDs: []string{"openlibrary:OL21745884W"}}
	s.Put("maria", Downloading, book)
	if _, err := c.Create(t.Context(), order("ebook", "openlibrary:OL21745884W")); !errors.Is(err, ErrActive) || StatusCode(err) != 422 {
		t.Errorf("another active request: %v", err)
	}
	book.Format = "audiobook"
	s.Own(book)
	if _, err := c.Create(t.Context(), order("audiobook", "hardcover:427578")); !errors.Is(err, ErrInLibrary) || StatusCode(err) != 422 {
		t.Errorf("a book that is there: %v", err)
	}
	s.Allow(ScopeRead)
	if _, err := c.Create(t.Context(), order("ebook", "hardcover:1")); StatusCode(err) != http.StatusForbidden {
		t.Errorf("no scope: %v", err)
	}
	s.AsNobody()
	if _, err := c.Create(t.Context(), order("ebook", "hardcover:1")); !errors.Is(err, ErrNoUser) || StatusCode(err) != http.StatusNotFound {
		t.Errorf("no user: %v", err)
	}
	if n := len(s.Requests()); n != 1 {
		t.Errorf("%d requests, want only Maria's", n)
	}
}

func TestRetry(t *testing.T) {
	c, s := start(t)
	made, err := c.Create(t.Context(), order("ebook", "openlibrary:OL21745884W"))
	if err != nil {
		t.Fatal(err)
	}
	s.Set(made.ID, Failed)
	if _, err := c.Retry(t.Context(), made.ID); StatusCode(err) != http.StatusForbidden {
		t.Errorf("without its scope: %v", err)
	}
	s.Allow(ScopeAdmin)
	if again, err := c.Retry(t.Context(), made.ID); err != nil || again.ID != made.ID || !again.Live() {
		t.Errorf("retried: %+v %v", again, err)
	}
	s.Set(made.ID, Downloading)
	if _, err := c.Retry(t.Context(), made.ID); StatusCode(err) != http.StatusUnprocessableEntity {
		t.Errorf("nothing to retry: %v", err)
	}
}

func TestCancel(t *testing.T) {
	c, s := start(t)
	made, err := c.Create(t.Context(), order("ebook", "openlibrary:OL21745884W"))
	if err != nil {
		t.Fatal(err)
	}
	s.Set(made.ID, Processing)
	if _, err := c.Cancel(t.Context(), made.ID); StatusCode(err) != http.StatusUnprocessableEntity {
		t.Errorf("too late: %v", err)
	}
	s.Set(made.ID, Downloading)
	if gone, err := c.Cancel(t.Context(), made.ID); err != nil || gone.ID != made.ID || !gone.Cancelled() {
		t.Errorf("cancelled: %+v %v", gone, err)
	}
	hers := s.Put("maria", Pending, shelfarrtest.Book{Format: "audiobook", Title: "Project Hail Mary", IDs: []string{"openlibrary:OL21745884W"}})
	if _, err := c.Cancel(t.Context(), hers); StatusCode(err) != http.StatusNotFound {
		t.Errorf("somebody else's: %v", err)
	}
	s.Allow(ScopeRead)
	if _, err := c.Cancel(t.Context(), made.ID); StatusCode(err) != http.StatusForbidden {
		t.Errorf("without its scope: %v", err)
	}
}

// For Shelfarr, every request is of the user the token is of. The person it is
// for is a part of its source.
func TestRequestForAPerson(t *testing.T) {
	c, s := start(t)
	wanted := order("ebook", "openlibrary:OL21745884W")
	wanted.For = "7/p:1"
	made, err := c.Create(t.Context(), wanted)
	if err != nil || made.For() != "7/p:1" || !made.Ours() {
		t.Errorf("made %+v %v", made, err)
	}
	if sent := s.Ordered(); sent["external_source"] != "silo:7/p:1" || len(sent) != 7 {
		t.Errorf("sent %v", sent)
	}
	for source, ours := range map[string]bool{"silo": true, "silo:": false, "silos:7": false, "web": false, "api:silo:7": false, "": false} {
		r := Request{}
		r.Request.Source = source
		if r.For() != "" || r.Ours() != ours {
			t.Errorf("a request from %q is for %q, ours: %v", source, r.For(), r.Ours())
		}
	}
}

func TestCheck(t *testing.T) {
	c, s := start(t)
	if missing, err := c.Check(t.Context()); err != nil || missing != nil {
		t.Errorf("a token that will do: %v %v", missing, err)
	}
	s.Allow(ScopeRead)
	if missing, err := c.Check(t.Context()); err != nil || !slices.Equal(missing, []string{ScopeSearch, ScopeWrite}) {
		t.Errorf("a token that can only read: %v %v", missing, err)
	}
	s.AsNobody()
	if _, err := c.Check(t.Context()); !errors.Is(err, ErrNoUser) {
		t.Errorf("the global token: %v", err)
	}
	if _, err := New(s.URL, "another").Check(t.Context()); StatusCode(err) != http.StatusUnauthorized {
		t.Errorf("a wrong token: %v", err)
	}
	if n := len(s.Requests()); n != 0 {
		t.Errorf("checking made %d requests", n)
	}
}

// An answer that does not fit is none: the caller must not go on with it.
func TestUnexpectedAnswers(t *testing.T) {
	c, s := start(t)
	page := `<html>Sign in</html>`
	one := func(id int, status, format string) string {
		return fmt.Sprintf(`{"id":%d,"status":%q,"book":{"work_id":"hardcover:1","book_type":%q}}`, id, status, format)
	}
	for name, test := range map[string]struct {
		body string
		do   func() error
	}{
		"search, a page":        {page, func() error { _, err := c.Search(t.Context(), "x"); return err }},
		"search, nothing":       {`{}`, func() error { _, err := c.Search(t.Context(), "x"); return err }},
		"list, nothing":         {`{}`, func() error { _, err := c.List(t.Context(), 1); return err }},
		"list, something else":  {`{"requests":"none"}`, func() error { _, err := c.List(t.Context(), 1); return err }},
		"get, another request":  {one(8, Pending, "ebook"), func() error { _, err := c.Get(t.Context(), 7); return err }},
		"get, no status":        {one(7, "", "ebook"), func() error { _, err := c.Get(t.Context(), 7); return err }},
		"order, none":           {`{"queued":true,"requests":[]}`, func() error { _, err := c.Create(t.Context(), order("ebook", "hardcover:1")); return err }},
		"order, another format": {`{"requests":[` + one(7, Pending, "audiobook") + `]}`, func() error { _, err := c.Create(t.Context(), order("ebook", "hardcover:1")); return err }},
		"order, no ID":          {`{"requests":[` + one(0, Pending, "ebook") + `]}`, func() error { _, err := c.Create(t.Context(), order("ebook", "hardcover:1")); return err }},
		"retry, another":        {one(8, Pending, "ebook"), func() error { _, err := c.Retry(t.Context(), 7); return err }},
		"cancel, another":       {one(8, Failed, "ebook"), func() error { _, err := c.Cancel(t.Context(), 7); return err }},
	} {
		s.Intercept(func(w http.ResponseWriter, _ *http.Request) bool { _, _ = w.Write([]byte(test.body)); return true })
		if err := test.do(); !errors.Is(err, ErrUnexpected) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// What Shelfarr says can name people or repeat the token, and the address of a
// search has the words someone typed.
func TestErrorsKeepSecrets(t *testing.T) {
	c, s := start(t)
	secrets := []string{shelfarrtest.Token, "secret-words", "Maria", strings.TrimPrefix(s.URL, "http://")}
	try := func(name string, c *Client) {
		_, search := c.Search(t.Context(), "secret-words")
		_, get := c.Get(t.Context(), 1)
		_, create := c.Create(t.Context(), order("ebook", "hardcover:1"))
		_, cancel := c.Cancel(t.Context(), 1)
		for _, err := range []error{search, get, create, cancel} {
			if err == nil {
				t.Errorf("%s: no error", name)
				continue
			}
			for _, secret := range secrets {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("%s: %q tells %q", name, err, secret)
				}
			}
		}
	}
	for _, code := range []int{302, 401, 403, 404, 422, 500} {
		s.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/elsewhere") {
				t.Error("followed a redirect with the token")
			}
			w.Header().Set("Location", s.URL+"/api/v1/requests/elsewhere")
			w.WriteHeader(code)
			_, _ = fmt.Fprintf(w, `{"message":"%s","errors":["Maria %s"]}`, shelfarrtest.Token, r.URL.Query().Get("q"))
			return true
		})
		try(fmt.Sprint(code), c)
	}
	try("no token", New(s.URL, ""))
	secrets = secrets[:3] // which address refuses the connection is for the caller to redact
	s.Intercept(func(w http.ResponseWriter, _ *http.Request) bool { shelfarrtest.Drop(w); return true })
	try("no answer", c)
}
