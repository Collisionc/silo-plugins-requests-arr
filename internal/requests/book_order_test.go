package requests

import (
	"bytes"
	"cmp"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/shelfarr"
	"github.com/Silo-Community/silo-plugins-requests-arr/internal/shelfarr/shelfarrtest"
)

// The account of the token, and somebody else's.
const (
	us    = shelfarrtest.User
	maria = "maria"
)

var everyScope = []string{shelfarr.ScopeSearch, shelfarr.ScopeRead, shelfarr.ScopeWrite, shelfarr.ScopeAdmin}

// duneIn is Dune in Shelfarr's own database, under both of its IDs unless the
// test names others.
func duneIn(format string, ids ...string) shelfarrtest.Book {
	if len(ids) == 0 {
		ids = duneBook.IDs
	}
	return shelfarrtest.Book{Format: format, Title: "Dune", Author: "Frank Herbert", IDs: slices.Clone(ids)}
}

func present() *pluginv1.LibraryTitleFacts { return &pluginv1.LibraryTitleFacts{Present: true} }

// has checks which requests Shelfarr has, the oldest first.
func (w *world) has(want ...string) {
	w.t.Helper()
	var got []string
	for _, r := range w.books.Requests() {
		got = append(got, r.User+" "+r.Status)
	}
	if !slices.Equal(got, want) {
		w.t.Errorf("Shelfarr has the requests %q, want %q", got, want)
	}
}

// toldOnly checks everything people were told.
func (w *world) toldOnly(want ...string) {
	w.t.Helper()
	w.host.mu.Lock()
	defer w.host.mu.Unlock()
	if !slices.Equal(w.host.told, want) {
		w.t.Errorf("people were told %q, want %q", w.host.told, want)
	}
}

// lost makes orders and retries fail before they reach Shelfarr.
func lost(rw http.ResponseWriter, r *http.Request) bool {
	return r.Method == http.MethodPost && down(rw, r)
}

func TestShelfarrOrders(t *testing.T) {
	w := withBooks(t)
	title := bookTitle(audiobook)
	w.host.grants[alice]["request"] = needsAsking
	id := w.request(alice, title, nil)
	w.deliver()
	w.shows(id, waiting, "Waiting for approval")
	w.offers(id, actApprove, actDecline, actCancel)
	w.has() // nothing before approval
	w.do(boss, kindApprove, id)
	w.deliver()
	w.shows(id, working, "Pending")
	w.offers(id, actCancel)
	want := map[string]any{
		"work_id": duneWork, "source_work_ids": []any{duneWork, "hardcover:312460"}, "book_type": audiobook,
		"title": "Dune", "author": "Frank Herbert", "year": 1965., "external_source": "silo",
	}
	if got := w.books.Ordered(); !reflect.DeepEqual(got, want) {
		t.Errorf("ordered %v, want %v", got, want)
	}
	if strings.Contains(string(w.record(id).Data), shelfarrtest.Token) || !slices.Equal(w.parts(id), []string{"Audiobook: Pending"}) {
		t.Fatalf("record: %v", w.record(id))
	}
	if resp := w.act(bob, &pluginv1.RequestActionRequest{Kind: kindCreate, Title: title}); resp.GetRefused().GetCode() != requestsystem.RefusedRequested {
		t.Fatalf("duplicate: %v", resp)
	}
	other := w.request(bob, emmaTitle(), nil)
	w.deliver()
	w.shows(other, working, "Pending")
	w.do(bob, kindCancel, other)
	w.shows(other, ended, "Cancelled")
	w.restart()
	for _, step := range []struct{ status, shows string }{
		{shelfarr.Searching, "Searching"}, {shelfarr.Downloading, "Downloading"}, {shelfarr.Processing, "Finishing download"},
		{"new in a later version", "Waiting for an update"}, {shelfarr.Completed, "Downloaded"},
	} {
		w.books.Set(1, step.status)
		w.pass(time.Minute)
		w.shows(id, working, step.shows)
	}
	w.inLibrary(title, present())
	w.shows(id, done, "Available")
	w.told("requester available: “Dune” (audiobook) is available.")
	if resp := w.act(bob, &pluginv1.RequestActionRequest{Kind: kindCreate, Title: title, Preview: true}); resp.GetRefused().GetCode() != requestsystem.RefusedAvailable {
		t.Fatalf("already present: %v", resp)
	}
	w.inLibrary(title, &pluginv1.LibraryTitleFacts{Settling: true})
	w.shows(id, done, "Available")
	w.inLibrary(title, &pluginv1.LibraryTitleFacts{})
	w.shows(id, removed, "Removed")
	w.has("silo completed", "silo pending")
	if n := w.books.Count(shelfarrtest.Order); n != 2 || w.changes() != 2 {
		t.Fatalf("orders: Shelfarr %d, all services %d", n, w.changes())
	}
}

func TestShelfarrUnconfirmedOrder(t *testing.T) {
	// Shelfarr may accept a request but return no ID. The recent list can
	// also lag. A restart, repeated event or outage must not trigger a POST.
	w := withBooks(t)
	w.books.Intercept(func(rw http.ResponseWriter, r *http.Request) bool {
		return r.Method == http.MethodPost && replies(http.StatusAccepted, `{"queued":true,"requests":[]}`)(rw, r)
	})
	id := w.request(alice, bookTitle(audiobook), nil)
	w.deliver()
	w.shows(id, working, "Confirming request")
	w.restart()
	w.inLibrary(bookTitle(audiobook), &pluginv1.LibraryTitleFacts{})
	w.pass(settleTime)
	w.shows(id, attention, "Needs attention")
	w.told("approvers failed: “Dune” (audiobook) needs attention: Check Shelfarr for an existing request before trying again.")
	w.pass(48 * time.Hour)
	w.books.Put(us, shelfarr.Downloading, duneIn(audiobook))
	w.books.Put(us, shelfarr.Searching, duneIn(ebook))
	w.pass(whileStuck)
	w.shows(id, working, "Downloading")
	w.books.Set(1, shelfarr.Processing)
	w.pass(whileDownloading)
	w.shows(id, working, "Finishing download")
	if n := w.books.Count(shelfarrtest.Order); n != 1 {
		t.Fatalf("%d submissions", n)
	}
}

// A request someone made in Shelfarr will do. It is theirs, so it is never
// changed, also when the token could.
func TestShelfarrExistingOrderIsReadOnly(t *testing.T) {
	w := withBooks(t)
	w.books.AsAdmin()
	w.books.Allow(everyScope...)
	w.books.Put(maria, shelfarr.Pending, duneIn(audiobook))
	w.books.Put(maria, shelfarr.Searching, duneIn(ebook))
	id := w.request(alice, bookTitle(audiobook), nil)
	w.deliver()
	w.shows(id, working, "Pending")
	w.books.Set(1, shelfarr.AwaitingPurchase)
	w.pass(time.Minute)
	w.shows(id, attention, "Awaiting purchase")
	w.do(boss, kindRetry, id)
	w.deliver()
	w.shows(id, attention, "Awaiting purchase")
	w.told("approvers failed: “Dune” (audiobook) is only for sale. Shelfarr lists the offers. It was requested there, so Retry cannot change it.")
	w.books.Set(1, shelfarr.Failed)
	w.pass(time.Minute)
	w.shows(id, attention, "Download failed")
	w.has("maria failed", "maria searching")

	// Hers is over, so there can be one of our own.
	w.do(boss, kindRetry, id)
	w.deliver()
	w.shows(id, working, "Pending")
	w.do(alice, kindCancel, id)
	w.shows(id, ended, "Cancelled")
	w.has("maria failed", "maria searching", "silo pending")
	if n := w.books.Count(shelfarrtest.Retry); n != 0 {
		t.Errorf("%d retries of a request that is not ours", n)
	}
}

func TestShelfarrRejectedAndAmbiguousWrites(t *testing.T) {
	// A successful response for the wrong format cannot confirm the order.
	body := fmt.Sprintf(`{"errors":[%q],"requests":[{"id":4,"status":"completed","book":{"work_id":%q,"book_type":"ebook"}}]}`, shelfarrtest.Token, duneWork)
	for code, refused := range map[int]bool{
		http.StatusForbidden: true, http.StatusUnprocessableEntity: true,
		http.StatusInternalServerError: false, http.StatusRequestTimeout: false, http.StatusCreated: false,
	} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			w := withBooks(t)
			w.books.Intercept(func(rw http.ResponseWriter, r *http.Request) bool {
				return r.Method == http.MethodPost && replies(code, body)(rw, r)
			})
			id := w.request(alice, bookTitle(audiobook), nil)
			w.deliver()
			w.restart()
			w.pass(2 * whileStuck)
			w.shows(id, attention, "Needs attention")
			w.offers(id, actRetry, actCancel)
			// Only an order that left nothing behind is sent again.
			want := 1
			if refused {
				want = 2
			}
			if got := w.books.Count(shelfarrtest.Order); got != want {
				t.Errorf("%d submissions, want %d", got, want)
			}
			if strings.Contains(w.record(id).String(), shelfarrtest.Token) || strings.Contains(strings.Join(w.host.told, " "), shelfarrtest.Token) {
				t.Error("exposed the response body")
			}
			w.books.Intercept(nil)
			if !refused {
				w.pass(48 * time.Hour)
				w.has()
				w.do(boss, kindRetry, id)
			}
			w.pass(2 * whileStuck)
			w.shows(id, working, "Pending")
			w.has("silo pending")
		})
	}
}

func TestShelfarrRetryAndServerChange(t *testing.T) {
	w := withBooks(t)
	w.books.Allow(everyScope...)
	id := w.request(alice, bookTitle(audiobook), nil)
	w.deliver()
	w.books.Change(1, func(r *shelfarrtest.Request) { r.Status, r.Attention = shelfarr.NotFound, true })
	w.pass(5 * time.Minute)
	w.shows(id, attention, "No release found")
	if w.books.Count(shelfarrtest.Retry) != 0 {
		t.Error("retried without approval")
	}
	w.do(boss, kindRetry, id)
	w.restart()
	w.deliver()
	w.shows(id, working, "Pending")
	other := shelfarrtest.New(t, w.clock.now, duneBook)
	w.configure(func(s settings) { s[bookServer].URL = other.URL })
	w.pass(48 * time.Hour)
	w.shows(id, attention, "Needs attention")
	w.told("approvers failed: “Dune” (audiobook) needs attention: The Shelfarr server changed and does not have it. Retry orders it there.")
	w.has("silo pending")
	if n := len(other.Requests()); n != 0 {
		t.Fatalf("%d orders at the other server without anyone asking", n)
	}
	w.do(boss, kindRetry, id)
	w.deliver()
	w.shows(id, working, "Pending")
	if a, b, retries := w.books.Count(shelfarrtest.Order), other.Count(shelfarrtest.Order), w.books.Count(shelfarrtest.Retry); a != 1 || b != 1 || retries != 1 {
		t.Fatalf("orders %d and %d, retries %d", a, b, retries)
	}
}

func TestShelfarrHonorsLibraryAndAccess(t *testing.T) {
	w := withBooks(t)
	title := bookTitle(audiobook)
	for _, req := range []*pluginv1.RequestActionRequest{
		{Kind: kindCreate, Title: title, Seasons: []int32{1}},
		{Kind: kindCreate, Title: title, Values: values(fieldVersions, uhd)},
	} {
		if got := w.act(bob, req); got.GetInvalid() == nil {
			t.Fatalf("accepted video options: %v", got)
		}
	}
	id := w.request(alice, title, nil)
	w.host.hidden[alice] = true
	w.inLibrary(title, present())
	w.shows(id, attention, "Needs attention")
	if strings.Contains(w.record(id).GetReason(), "library") {
		t.Error("disclosed hidden library")
	}
	w.host.hidden[alice] = false
	w.inLibrary(title, present())
	w.shows(id, done, "Available")

	id = w.request(bob, emmaTitle(), nil)
	w.host.grants[bob]["request"] = off
	w.deliver()
	w.shows(id, ended, "Stopped")
	w.has() // nothing was ordered without access
}

// Silo knows a book by a few IDs, and a file can have those of another
// edition. Then nothing says that it is there, and it is over all the same.
func TestBookSiloDoesNotRecognize(t *testing.T) {
	w := withBooks(t)
	id := w.request(alice, bookTitle(audiobook), nil)
	w.deliver()
	w.books.Set(1, shelfarr.Completed)
	w.pass(time.Minute)
	w.shows(id, working, "Downloaded")
	asked := w.books.Count(shelfarrtest.Get)
	w.inLibrary(&pluginv1.RequestTitle{MediaType: audiobook, ExternalIds: map[string]string{"openlibrary": "OL7353617M"}}, present())
	w.pass(scanPatience)
	w.shows(id, done, "Downloaded")
	if got := w.record(id); got.Detail != "Silo did not recognize it in the library. It may be there as another edition." || got.DueAt != nil {
		t.Errorf("detail %q, due %v", got.Detail, got.DueAt)
	}
	w.offers(id)
	w.toldOnly("requester other: “Dune” (audiobook) was downloaded. Silo did not recognize it in the library. It may be there as another edition.")
	if got := w.books.Count(shelfarrtest.Get); got != asked {
		t.Errorf("Shelfarr was asked %d more times about a book it is done with", got-asked)
	}

	// Asked for again, it is not downloaded again.
	again := w.request(bob, bookTitle(audiobook), nil)
	w.deliver()
	w.shows(again, working, "Downloaded")
	w.has("silo completed")

	// Silo can still find it, once somebody corrects its IDs. That says nothing
	// to someone who cannot open the library.
	w.host.hidden[alice] = true
	shown := w.parts(id)
	w.inLibrary(bookTitle(audiobook), present())
	w.shows(id, done, "Downloaded")
	if got := w.parts(id); !slices.Equal(got, shown) || len(w.host.told) != 2 {
		t.Errorf("it shows %q instead of %q, and people were told %q", got, shown, w.host.told)
	}
	w.shows(again, done, "Available")
	w.host.hidden[alice] = false
	w.inLibrary(bookTitle(audiobook), present())
	w.shows(id, done, "Available")
	w.told("requester available: “Dune” (audiobook) is available.")
	w.inLibrary(bookTitle(audiobook), &pluginv1.LibraryTitleFacts{})
	w.shows(id, removed, "Removed")
}

// Some servers do not look for books in their libraries at all.
func TestBookInALibrarySiloDoesNotSearch(t *testing.T) {
	w := withBooks(t)
	w.inLibrary(bookTitle(audiobook), &pluginv1.LibraryTitleFacts{Untracked: true})
	id := w.request(alice, bookTitle(audiobook), nil)
	w.deliver()
	w.shows(id, working, "Pending")
	w.books.Set(1, shelfarr.Completed)
	w.pass(time.Minute)
	w.shows(id, done, "Available")
	w.toldOnly("requester available: “Dune” (audiobook) is available.")
}

func TestBookShelfarrHasAlready(t *testing.T) {
	w := withBooks(t)
	w.books.Own(duneIn(audiobook, "hardcover:312460"))
	id := w.request(alice, bookTitle(audiobook), nil)
	w.deliver()
	w.shows(id, working, "Downloaded")
	w.has()
	w.inLibrary(bookTitle(audiobook), present())
	w.shows(id, done, "Available")
	w.toldOnly("requester available: “Dune” (audiobook) is available.")
}

// The token of a user does not see what others requested. Shelfarr takes no
// second order then, and nothing is wrong.
func TestBookSomebodyElseOrdered(t *testing.T) {
	for name, test := range map[string]struct {
		status string // how the other request ends
		shows  string
		want   []string
	}{
		"and gets":         {shelfarr.Completed, "Downloaded", []string{"maria completed"}},
		"and does not get": {shelfarr.Failed, "Pending", []string{"maria failed", "silo pending"}},
	} {
		t.Run(name, func(t *testing.T) {
			w := withBooks(t)
			w.books.Put(maria, shelfarr.Downloading, duneIn(audiobook))
			id := w.request(alice, bookTitle(audiobook), nil)
			w.deliver()
			w.shows(id, working, "Already requested")
			if got := w.record(id).Detail; got != "The book server is working on another request for this book." {
				t.Errorf("detail = %q", got)
			}
			w.offers(id, actCancel)
			for range 10 {
				w.inLibrary(bookTitle(audiobook), &pluginv1.LibraryTitleFacts{}) // news that change nothing
			}
			w.pass(24 * time.Hour)
			w.shows(id, working, "Already requested")
			if got := w.books.Count(shelfarrtest.Order); got > 6 {
				t.Errorf("tried to order it %d times in a day", got)
			}
			w.books.Set(1, test.status)
			w.pass(longestRefusal)
			w.shows(id, working, test.shows)
			w.has(test.want...)
			w.toldOnly()
		})
	}
}

// Shelfarr shows one ID of a book. That need not be the one it was ordered
// with, and it changes when Shelfarr learns another.
func TestBookGoesByAnotherID(t *testing.T) {
	t.Run("in the answer to the order", func(t *testing.T) {
		w := withBooks(t)
		id := w.request(alice, bookTitle(audiobook), nil)
		w.deliver()
		w.shows(id, working, "Pending")
		w.books.Set(1, shelfarr.Downloading)
		w.pass(time.Minute)
		w.shows(id, working, "Downloading")
	})
	t.Run("that Silo never heard of", func(t *testing.T) {
		w := withBooks(t)
		w.books.Put(us, shelfarr.Failed, duneIn(audiobook, duneWork, "google_books:B1hSG45JCX4C"))
		title := bookTitle(audiobook)
		delete(title.ExternalIds, "hardcover")
		id := w.request(alice, title, nil)
		w.deliver()
		w.shows(id, working, "Pending")
		w.books.Set(2, shelfarr.Downloading)
		w.pass(time.Minute)
		w.shows(id, working, "Downloading")
		w.has("silo failed", "silo downloading")
		w.books.Allow(everyScope...)
		w.books.Set(2, shelfarr.Failed)
		w.pass(time.Minute)
		w.do(boss, kindRetry, id)
		w.deliver()
		w.shows(id, working, "Pending")
		w.has("silo failed", "silo pending")
	})
	t.Run("after a while", func(t *testing.T) {
		w := withBooks(t)
		title := bookTitle(audiobook)
		delete(title.ExternalIds, "hardcover")
		id := w.request(alice, title, nil)
		w.deliver()
		w.books.Change(1, func(r *shelfarrtest.Request) {
			r.Status, r.Book.IDs = shelfarr.Downloading, append(r.Book.IDs, "hardcover:312460")
		})
		w.pass(time.Minute)
		w.shows(id, working, "Downloading")
	})
	t.Run("in a request that is there", func(t *testing.T) {
		w := withBooks(t)
		w.books.Put(us, shelfarr.Downloading, duneIn(audiobook, "hardcover:312460"))
		id := w.request(alice, bookTitle(audiobook), nil)
		w.deliver()
		w.shows(id, working, "Downloading")
		if n := w.books.Count(shelfarrtest.Order); n != 0 {
			t.Errorf("ordered it %d times although it is on its way", n)
		}
	})
	t.Run("in a request nobody can tell is for it", func(t *testing.T) {
		w := withBooks(t)
		w.books.Put(us, shelfarr.Downloading, duneIn(audiobook, duneWork, "google_books:B1hSG45JCX4C"))
		title := bookTitle(audiobook)
		delete(title.ExternalIds, "hardcover")
		id := w.request(alice, title, nil)
		w.deliver()
		w.shows(id, working, "Already requested")
		w.books.Set(1, shelfarr.Completed)
		w.pass(whileStuck)
		w.shows(id, working, "Downloaded")
		w.has("silo completed")
	})
	t.Run("in the order whose answer was lost", func(t *testing.T) {
		w := withBooks(t)
		w.books.Applied(func(string) bool { return false })
		id := w.request(alice, bookTitle(audiobook), nil)
		w.pass(settleTime)
		w.shows(id, working, "Pending")
		w.has("silo pending")
	})
}

// An order Shelfarr turned down goes on by itself once the cause is gone, and
// the words say what the cause is.
func TestRefusedBookOrder(t *testing.T) {
	const reads = "needs attention: Shelfarr does not accept the token, or it lacks the requests:read scope."
	repair := func(w *world) {
		w.books.Intercept(nil)
		w.books.Allow(shelfarr.ScopeRead, shelfarr.ScopeWrite)
	}
	for name, test := range map[string]struct {
		prepare, repair func(w *world)
		reason, trouble string
	}{
		"no scope to order": {
			func(w *world) { w.books.Allow(shelfarr.ScopeSearch, shelfarr.ScopeRead) }, repair,
			notPlaced, "was rejected by Shelfarr: the token lacks the requests:write scope.",
		},
		"no scope to read": {func(w *world) { w.books.Allow(shelfarr.ScopeWrite) }, repair, checkOrder, reads},
		"a wrong token": {
			func(w *world) { w.configure(func(s settings) { s[bookServer].APIKey = "another" }) },
			func(w *world) { w.configure(func(s settings) { s[bookServer].APIKey = shelfarrtest.Token }) },
			checkOrder, reads,
		},
		"a token that was revoked just now": {
			func(w *world) {
				w.books.Intercept(func(rw http.ResponseWriter, r *http.Request) bool {
					return r.Method == http.MethodPost && replies(401, "")(rw, r)
				})
			}, repair, notPlaced, "was rejected by Shelfarr: it does not accept the token.",
		},
		"another reason": {
			func(w *world) {
				w.books.Intercept(func(rw http.ResponseWriter, r *http.Request) bool {
					return r.Method == http.MethodPost && replies(422, `{"errors":["Dune Audiobook: No."]}`)(rw, r)
				})
			}, repair, notPlaced, "was rejected by Shelfarr: it answered with HTTP 422.",
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := withBooks(t)
			test.prepare(w)
			id := w.request(alice, bookTitle(audiobook), nil)
			w.deliver()
			w.shows(id, attention, "Needs attention")
			if got := w.record(id).Reason; got != test.reason {
				t.Errorf("reason = %q, want %q", got, test.reason)
			}
			w.offers(id, actRetry, actCancel)
			w.pass(3 * whileStuck)
			w.toldOnly("approvers failed: “Dune” (audiobook) " + test.trouble)
			w.has()
			test.repair(w)
			w.pass(4 * whileStuck)
			w.shows(id, working, "Pending")
			w.has("silo pending")
		})
	}
	t.Run("the token of nobody", func(t *testing.T) {
		w := withBooks(t)
		w.books.AsNobody()
		id := w.request(alice, bookTitle(audiobook), nil)
		w.deliver()
		w.shows(id, attention, "Needs attention")
		w.toldOnly("approvers failed: “Dune” (audiobook) was rejected by Shelfarr: the token belongs to no user. Create one under Profile > API tokens.")
	})
}

// The connection broke while an order was sent. Only Shelfarr can say whether
// it arrived, and an older request for the book is not the answer.
func TestLostBookOrder(t *testing.T) {
	for name, test := range map[string]struct {
		older   string // how an earlier request for the book ended
		arrives bool
		then    string // what became of the order by the time Shelfarr is asked
		phase   pluginv1.RequestPhase
		label   string
	}{
		"it never arrived":                             {"", false, "", attention, "Needs attention"},
		"it never arrived, and an older one failed":    {shelfarr.Failed, false, "", attention, "Needs attention"},
		"it never arrived, and an older one was there": {shelfarr.Completed, false, "", attention, "Needs attention"},
		"it arrived":                         {"", true, "", working, "Pending"},
		"it arrived after one that failed":   {shelfarr.Failed, true, "", working, "Pending"},
		"it arrived and failed":              {"", true, shelfarr.Failed, attention, "Download failed"},
		"it arrived and found the book":      {shelfarr.Completed, true, shelfarr.Completed, working, "Downloaded"},
		"it arrived and is not found so far": {"", true, shelfarr.NotFound, working, "No release found yet"},
	} {
		t.Run(name, func(t *testing.T) {
			w := withBooks(t)
			var had []string
			if test.older != "" {
				w.books.Put(us, test.older, duneIn(audiobook))
				had = append(had, us+" "+test.older)
			}
			if test.arrives {
				w.books.Applied(func(string) bool { return false })
			} else {
				w.books.Intercept(lost)
			}
			id := w.request(alice, bookTitle(audiobook), nil)
			w.deliver()
			w.shows(id, working, "Confirming request")
			w.books.Applied(nil)
			w.books.Intercept(nil)
			if test.then != "" {
				w.books.Set(len(had)+1, test.then)
			}
			w.pass(settleTime - time.Second)
			w.shows(id, working, "Confirming request")
			w.pass(time.Second)
			w.shows(id, test.phase, test.label)
			if test.phase != attention {
				w.has(append(had, us+" "+cmp.Or(test.then, shelfarr.Pending))...)
				return
			}

			// A person can always go on from there.
			w.pass(48 * time.Hour)
			w.shows(id, test.phase, test.label)
			w.do(boss, kindRetry, id)
			w.deliver()
			w.shows(id, working, "Pending")
			if test.then != "" {
				had = append(had, us+" "+test.then)
			}
			w.has(append(had, "silo pending")...)
		})
	}
}

// Shelfarr looks for a book again and again by itself until it is found, or
// until it gives up and asks for attention.
func TestBookIsNotFoundYet(t *testing.T) {
	w := withBooks(t)
	id := w.request(alice, bookTitle(audiobook), nil)
	w.deliver()
	w.books.Set(1, shelfarr.NotFound)
	w.pass(time.Minute)
	w.shows(id, working, "No release found yet")
	if got := w.record(id).Detail; got != "The book server will search again." {
		t.Errorf("detail = %q", got)
	}
	w.offers(id, actCancel)

	// That takes days, and there is as little to see as for a movie.
	w.pass(24 * time.Hour)
	asked, saved := w.books.Count(shelfarrtest.Get), w.host.commits
	w.pass(24 * time.Hour)
	if asked, saved = w.books.Count(shelfarrtest.Get)-asked, w.host.commits-saved; asked > 25 || saved > 25 {
		t.Errorf("asked %d times and saved %d times in a day", asked, saved)
	}

	// Whoever asks for it next gets the same request.
	w.do(alice, kindCancel, id)
	again := w.request(bob, bookTitle(audiobook), nil)
	w.deliver()
	w.shows(again, working, "No release found yet")
	w.toldOnly()
	w.has("silo not_found")

	w.books.Change(1, func(r *shelfarrtest.Request) { r.Attention = true })
	w.pass(time.Hour)
	w.shows(again, attention, "No release found")
	w.toldOnly("approvers failed: “Dune” (audiobook) was not found, and Shelfarr has stopped searching.")
	w.offers(again, actRetry, actCancel)
}

func TestShelfarrIsDown(t *testing.T) {
	for name, intercept := range map[string]func(http.ResponseWriter, *http.Request) bool{
		"no connection": down, "gateway error": replies(502, "bad gateway"), "login page": replies(200, "<html>sign in</html>"), "null": replies(200, "null"),
	} {
		t.Run(name, func(t *testing.T) {
			w := withBooks(t)
			w.books.Intercept(intercept)
			id := w.request(alice, bookTitle(audiobook), nil)
			w.pass(5 * time.Minute)
			w.shows(id, waiting, "Waiting for server")
			w.toldOnly()
			w.pass(3 * time.Hour)
			if len(w.host.told) != 1 || !strings.HasPrefix(w.host.told[0], "approvers failed: “Dune” (audiobook) is still waiting to be sent: Shelfarr ") {
				t.Errorf("told %q, want one message about the outage", w.host.told)
			}
			w.books.Intercept(nil)
			w.pass(time.Hour)
			w.shows(id, working, "Pending")

			// It says nothing about a book that was ordered, and the wait
			// between the looks starts over.
			w.books.Intercept(intercept)
			w.pass(11 * time.Minute)
			if wait := w.record(id).DueAt.AsTime().Sub(w.clock.now()); wait > 10*time.Minute {
				t.Errorf("looks again in %s after a few minutes of an outage", wait)
			}
			w.pass(72 * time.Hour)
			w.shows(id, working, "Pending")
			if len(w.host.told) != 1 {
				t.Errorf("told %q about a book that was ordered", w.host.told)
			}
			w.books.Intercept(nil)
			w.books.Set(1, shelfarr.Completed)
			w.pass(time.Hour)
			w.shows(id, working, "Downloaded")
			w.has("silo completed")
		})
	}
}

// Every book that is due would wait for the same timeout. And if the server
// goes down over an order, the others must not end up as unclear as that one.
func TestShelfarrThatIsDownIsAskedOnce(t *testing.T) {
	for call, intercept := range map[string]func(http.ResponseWriter, *http.Request) bool{shelfarrtest.List: down, shelfarrtest.Order: lost} {
		t.Run(call, func(t *testing.T) {
			w := withBooks(t)
			const books = 5 * parallel
			for i := range books {
				title := bookTitle(audiobook)
				title.ExternalIds = map[string]string{bookServer: fmt.Sprintf("openlibrary:OL%dW", i+1)}
				w.request(alice, title, nil)
			}
			w.books.Intercept(intercept)
			if n := w.deliver(); n != books {
				t.Fatalf("%d of %d requests were due at once", n, books)
			}
			// Those that are looked at together cannot know of each other.
			asked := w.books.Count(call)
			if asked > parallel {
				t.Errorf("asked %d times for %d books", asked, books)
			}
			w.books.Intercept(nil)
			w.pass(settleTime + time.Hour)
			if n := len(w.books.Requests()); call == shelfarrtest.List && n != books || call == shelfarrtest.Order && n != books-asked {
				t.Errorf("%d books were ordered in the end, and %d orders were lost", n, asked)
			}
		})
	}
}

func TestRetryBook(t *testing.T) {
	set := func(status string, attention bool) func(w *world) {
		return func(w *world) {
			w.books.Change(1, func(r *shelfarrtest.Request) { r.Status, r.Attention = status, attention })
		}
	}
	for name, test := range map[string]struct {
		admin       bool // the token has the scope for it
		happens     func(w *world)
		shows, told string
		after       string // Retry
		want        []string
	}{
		"it failed":                    {false, set(shelfarr.Failed, true), "Download failed", "could not be downloaded by Shelfarr.", "Pending", []string{"silo failed", "silo pending"}},
		"it failed, admin":             {true, set(shelfarr.Failed, true), "Download failed", "could not be downloaded by Shelfarr.", "Pending", []string{"silo pending"}},
		"Shelfarr gave up":             {false, set(shelfarr.NotFound, true), "No release found", "was not found, and Shelfarr has stopped searching.", "Pending", []string{"silo not_found", "silo pending"}},
		"Shelfarr gave up, admin":      {true, set(shelfarr.NotFound, true), "No release found", "was not found, and Shelfarr has stopped searching.", "Pending", []string{"silo pending"}},
		"it is for sale, admin":        {true, set(shelfarr.AwaitingPurchase, false), "Awaiting purchase", "is only for sale. Shelfarr lists the offers.", "Pending", []string{"silo pending"}},
		"someone has to choose, admin": {true, set(shelfarr.Searching, true), "Needs attention", "needs attention in Shelfarr.", "Pending", []string{"silo pending"}},
		"it was deleted": {
			false, func(w *world) { w.books.Delete(1) }, "Needs attention",
			"needs attention: Shelfarr no longer shows it. It was deleted there, or the token is another user's now. Retry orders it again.", "Pending", []string{"silo pending"},
		},
		"it was ordered anew in Shelfarr": {
			false, func(w *world) {
				w.books.Set(1, shelfarr.Failed)
				w.books.Put(us, shelfarr.Searching, duneIn(audiobook))
			}, "Download failed", "could not be downloaded by Shelfarr.", "Searching", []string{"silo failed", "silo searching"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := withBooks(t)
			if test.admin {
				w.books.Allow(everyScope...)
			}
			id := w.request(alice, bookTitle(audiobook), nil)
			w.deliver()
			test.happens(w)
			w.pass(time.Minute)
			w.shows(id, attention, test.shows)
			w.offers(id, actRetry, actCancel)
			w.pass(24 * time.Hour)
			w.toldOnly("approvers failed: “Dune” (audiobook) " + test.told)
			writes := w.changes()
			w.do(boss, kindRetry, id)
			w.restart()
			w.deliver()
			w.shows(id, working, test.after)
			w.has(test.want...)
			if again := len(test.want) == 2 && test.after == "Searching"; again && w.changes() != writes {
				t.Error("changed something although the book is on its way")
			}

			// It is followed from there, and Retry works as often as needed.
			w.books.Set(w.books.Requests()[len(test.want)-1].ID, shelfarr.Failed)
			w.pass(time.Minute)
			w.shows(id, attention, "Download failed")
			w.do(boss, kindRetry, id)
			w.deliver()
			w.shows(id, working, "Pending")
		})
	}

	// Without its scope, Retry cannot change a request that is still open.
	for name, state := range map[string]func(w *world){"is for sale": set(shelfarr.AwaitingPurchase, false), "needs a choice": set(shelfarr.Searching, true)} {
		t.Run("one that "+name, func(t *testing.T) {
			w := withBooks(t)
			id := w.request(alice, bookTitle(audiobook), nil)
			w.deliver()
			state(w)
			w.pass(time.Minute)
			before := w.record(id).Label
			w.do(boss, kindRetry, id)
			w.deliver()
			w.shows(id, attention, cmp.Or(before, "Needs attention"))
			if last := w.host.told[len(w.host.told)-1]; !strings.HasSuffix(last, ". For Retry, it takes an administrator's token with the requests:admin scope.") {
				t.Errorf("told %q, which does not say what is missing", last)
			}
			if n := len(w.books.Requests()); n != 1 {
				t.Errorf("%d requests", n)
			}
			w.books.Set(1, shelfarr.Downloading) // someone saw to it in Shelfarr
			w.pass(time.Minute)
			w.shows(id, working, "Downloading")
		})
	}

	t.Run("it goes on by itself in the meantime", func(t *testing.T) {
		w := withBooks(t)
		w.books.Allow(everyScope...)
		id := w.request(alice, bookTitle(audiobook), nil)
		w.deliver()
		w.books.Set(1, shelfarr.Failed)
		w.pass(time.Minute)
		w.do(boss, kindRetry, id)
		w.books.Set(1, shelfarr.Downloading)
		w.deliver()
		w.shows(id, working, "Downloading")
		if n := w.books.Count(shelfarrtest.Retry); n != 0 {
			t.Errorf("%d retries of a book that is downloading", n)
		}
	})
	t.Run("it changes just before", func(t *testing.T) {
		w := withBooks(t)
		w.books.Allow(everyScope...)
		id := w.request(alice, bookTitle(audiobook), nil)
		w.deliver()
		w.books.Set(1, shelfarr.Failed)
		w.pass(time.Minute)
		w.do(boss, kindRetry, id)
		w.books.Intercept(func(_ http.ResponseWriter, r *http.Request) bool {
			if r.Method == http.MethodPost {
				w.books.Set(1, shelfarr.Downloading)
			}
			return false
		})
		w.deliver()
		w.shows(id, working, "Waiting for an update")
		w.pass(soon)
		w.shows(id, working, "Downloading")
		w.has("silo downloading")
	})
	t.Run("the answer to it is lost", func(t *testing.T) {
		w := withBooks(t)
		w.books.Allow(everyScope...)
		id := w.request(alice, bookTitle(audiobook), nil)
		w.deliver()
		w.books.Set(1, shelfarr.Failed)
		w.pass(time.Minute)
		w.do(boss, kindRetry, id)
		w.books.Applied(func(string) bool { return false })
		w.deliver()
		w.shows(id, working, "Confirming request")
		w.pass(settleTime)
		w.shows(id, working, "Pending")
		if n := w.books.Count(shelfarrtest.Retry); n != 1 {
			t.Errorf("%d retries, want 1", n)
		}
	})
	t.Run("a request that was cancelled and made again", func(t *testing.T) {
		w := withBooks(t)
		w.do(alice, kindCancel, w.request(alice, bookTitle(audiobook), nil))
		first := w.request(alice, bookTitle(audiobook), nil)
		w.deliver()
		w.do(alice, kindCancel, first)
		id := w.request(bob, bookTitle(audiobook), nil)
		w.deliver()
		w.shows(id, working, "Pending")
		w.has("silo pending")
		w.books.Set(1, shelfarr.Failed)
		w.pass(time.Minute)
		w.shows(id, attention, "Download failed")
		w.do(boss, kindRetry, id)
		w.deliver()
		w.shows(id, working, "Pending")
		w.has("silo failed", "silo pending")
	})
	t.Run("one refused before the address was corrected", func(t *testing.T) {
		w := withBooks(t)
		wrong := shelfarrtest.New(t, w.clock.now)
		wrong.Allow(shelfarr.ScopeRead)
		w.configure(func(s settings) { s[bookServer].URL = wrong.URL })
		id := w.request(alice, bookTitle(audiobook), nil)
		w.deliver()
		w.shows(id, attention, "Needs attention")
		w.configure(func(s settings) { s[bookServer].URL = w.books.URL })
		w.do(boss, kindRetry, id)
		w.deliver()
		w.shows(id, working, "Pending")
		w.has("silo pending")
	})
}

func TestShelfarrAddressChanges(t *testing.T) {
	ordered := func(t *testing.T) (*world, string) {
		w := withBooks(t)
		id := w.request(alice, bookTitle(audiobook), nil)
		w.deliver()
		return w, id
	}
	t.Run("same server moved", func(t *testing.T) {
		w, id := ordered(t)
		w.books.Move()
		w.configure(func(s settings) { s[bookServer].URL = w.books.URL })
		w.books.Set(1, shelfarr.Searching)
		w.pass(time.Hour)
		w.shows(id, working, "Searching")
		w.toldOnly()
		w.has("silo searching")
	})
	t.Run("another server and back", func(t *testing.T) {
		w, id := ordered(t)
		other := shelfarrtest.New(t, w.clock.now, duneBook)
		w.configure(func(s settings) { s[bookServer].URL = other.URL })
		w.pass(48 * time.Hour)
		w.shows(id, attention, "Needs attention")
		w.configure(func(s settings) { s[bookServer].URL = w.books.URL })
		w.pass(whileStuck)
		w.shows(id, working, "Pending")
		if n := len(other.Requests()); n != 0 {
			t.Errorf("%d orders at the other server without anyone asking", n)
		}
	})
	// The numbers of the requests begin at 1 on every server.
	t.Run("another server with a request of that number", func(t *testing.T) {
		w, id := ordered(t)
		w.clock.add(time.Second)
		other := shelfarrtest.New(t, w.clock.now, duneBook)
		other.Put(us, shelfarr.Failed, duneIn(audiobook))
		w.configure(func(s settings) { s[bookServer].URL = other.URL })
		w.pass(time.Hour)
		w.shows(id, attention, "Needs attention")
		w.told("approvers failed: “Dune” (audiobook) needs attention: The Shelfarr server changed and does not have it. Retry orders it there.")
	})
	t.Run("another server that is at it", func(t *testing.T) {
		w, id := ordered(t)
		other := shelfarrtest.New(t, w.clock.now, duneBook)
		other.Put(us, shelfarr.Downloading, duneIn(ebook))
		other.Put(us, shelfarr.Searching, duneIn(audiobook))
		w.configure(func(s settings) { s[bookServer].URL = other.URL })
		w.pass(time.Hour)
		w.shows(id, working, "Searching")
		w.toldOnly()
	})
	t.Run("after an order that nobody confirmed", func(t *testing.T) {
		w := withBooks(t)
		w.books.Intercept(lost)
		id := w.request(alice, bookTitle(audiobook), nil)
		w.deliver()
		other := shelfarrtest.New(t, w.clock.now, duneBook)
		other.Put(us, shelfarr.Failed, duneIn(audiobook)) // it is not that order
		w.configure(func(s settings) { s[bookServer].URL = other.URL })
		w.pass(time.Hour)
		w.shows(id, attention, "Needs attention")
		w.do(boss, kindRetry, id)
		w.deliver()
		w.shows(id, working, "Pending")
		if n := len(other.Requests()); n != 2 {
			t.Errorf("%d requests at the other server, want 2", n)
		}
	})
	t.Run("no server", func(t *testing.T) {
		w, id := ordered(t)
		w.configure(func(s settings) { delete(s, bookServer) })
		w.pass(time.Hour)
		w.shows(id, attention, "Needs attention")
		w.toldOnly("approvers failed: “Dune” (audiobook) needs attention: No Shelfarr server is set up.")
		w.configure(func(s settings) { s[bookServer] = &service{URL: w.books.URL, APIKey: shelfarrtest.Token} })
		w.pass(whileStuck)
		w.shows(id, working, "Pending")
		w.has("silo pending")
	})
}

// Records of the first test version have the ID of the request and not when it
// was made.
func TestBookOrderOfTheFirstVersion(t *testing.T) {
	w := withBooks(t)
	w.books.Put(us, shelfarr.Searching, duneIn(audiobook, duneWork))
	id := w.request(alice, bookTitle(audiobook), nil)
	w.host.mu.Lock()
	w.host.records[id].Data = fmt.Appendf(nil, `{"v":1,"orders":[{"version":"audiobook","server":%q,"note":{"entry":1},"book_created":true,"retry_book":true,
		"parts":[{"season":-1,"view":{"phase":2,"label":"Searching"}}]}]}`, w.books.URL)
	w.host.mu.Unlock()
	w.deliver()
	w.shows(id, working, "Searching")
	w.books.Set(1, shelfarr.Failed)
	w.pass(time.Minute)
	w.do(boss, kindRetry, id)
	w.deliver()
	w.shows(id, working, "Pending")
	w.has("silo failed", "silo pending")
}

// An ebook that was ordered when that was possible is followed to its end.
func TestEarlierEbookIsStillFollowed(t *testing.T) {
	w := withBooks(t)
	w.books.Put(us, shelfarr.Downloading, duneIn(ebook, duneWork))
	id := w.request(alice, bookTitle(audiobook), nil)
	w.host.mu.Lock()
	w.host.records[id].Title = bookTitle(ebook)
	w.host.records[id].Data = fmt.Appendf(nil, `{"v":1,"orders":[{"version":"ebook","server":%q,"note":{"entry":1},
		"parts":[{"season":-1,"view":{"phase":2,"label":"Searching"}}]}]}`, w.books.URL)
	w.host.mu.Unlock()
	w.deliver()
	w.shows(id, working, "Downloading")
	w.inLibrary(bookTitle(ebook), present())
	w.shows(id, done, "Available")
	w.has("silo downloading")
}

// The log says what went wrong, and neither where nor what was searched for.
func TestLogsNameNoBookServer(t *testing.T) {
	var out bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	defer slog.SetDefault(before)

	w := withBooks(t)
	address := strings.TrimPrefix(w.books.URL, "http://")
	w.request(alice, bookTitle(audiobook), nil)
	w.books.Intercept(lost)
	w.deliver()
	w.books.Intercept(func(rw http.ResponseWriter, r *http.Request) bool {
		return r.Method == http.MethodPost && replies(422, `{"errors":["Maria: `+shelfarrtest.Token+`"]}`)(rw, r)
	})
	w.request(alice, emmaTitle(), nil)
	w.deliver()
	w.books.Intercept(down)
	w.pass(settleTime)
	w.check(t, bookServer, map[string]any{"url": w.books.URL, "api_key": shelfarrtest.Token}, false)
	_, _ = w.plugin.FindTitles(t.Context(), &pluginv1.FindRequestTitlesRequest{MediaType: audiobook, By: &pluginv1.FindRequestTitlesRequest_Query{Query: "secret words"}})

	for _, line := range []string{"the outcome of a change is unknown", "Shelfarr refused an order", "reading from Shelfarr failed", "a connection test failed", "a book search failed"} {
		if !strings.Contains(out.String(), line) {
			t.Errorf("nothing was logged about %q:\n%s", line, out.String())
		}
	}
	for _, secret := range []string{address, "127.0.0.1", shelfarrtest.Token, "secret", "Maria", "alice"} {
		if strings.Contains(out.String(), secret) {
			t.Errorf("the log names %q:\n%s", secret, out.String())
		}
	}
}

// Whatever a crash leaves behind, there are never two orders for a book, and a
// person can go on from there.
func TestCrashAtEveryPointOfABookOrder(t *testing.T) {
	retried := func(scopes ...string) func(w *world) string {
		return func(w *world) string {
			w.books.Allow(scopes...)
			id := w.request(alice, bookTitle(audiobook), nil)
			w.deliver()
			w.books.Set(1, shelfarr.Failed)
			w.pass(time.Minute)
			w.do(boss, kindRetry, id)
			return id
		}
	}
	for name, test := range map[string]struct {
		prepare func(w *world) string
		want    []string
	}{
		"new":             {func(w *world) string { return w.request(alice, bookTitle(audiobook), nil) }, []string{"silo pending"}},
		"ordered anew":    {retried(shelfarr.ScopeRead, shelfarr.ScopeWrite), []string{"silo failed", "silo pending"}},
		"retried by them": {retried(everyScope...), []string{"silo pending"}},
	} {
		t.Run(name, func(t *testing.T) {
			points := 0
			for crashed := true; crashed; points++ {
				t.Run(fmt.Sprintf("point %d", points), func(t *testing.T) {
					w := withBooks(t)
					id := test.prepare(w)
					f := w.arm(points)
					w.deliver()
					crashed = w.host.dead
					f.left = -1
					f.dead(false)
					w.restart()
					w.pass(time.Hour)
					if w.record(id).Phase == attention {
						if slices.ContainsFunc(w.books.Requests(), func(r shelfarrtest.Request) bool { return r.Status == shelfarr.Pending }) {
							t.Errorf("a person has to step in although Shelfarr has the order: %q", w.host.told)
						}
						w.do(boss, kindRetry, id)
						w.pass(time.Minute)
					}
					w.shows(id, working, "Pending")
					w.has(test.want...)
				})
			}
			if points < 6 {
				t.Errorf("only %d points were tried", points)
			}
		})
	}
}

func TestTwoProcessesOnOneBook(t *testing.T) {
	for range 20 {
		w := withBooks(t)
		id := w.request(alice, bookTitle(audiobook), nil)
		other := New(func() Host { return w.host })
		other.now = w.clock.now
		other.settings.Store(&w.config)
		event := func() *pluginv1.HandleRequestEventsRequest {
			return &pluginv1.HandleRequestEventsRequest{Events: []*pluginv1.RequestEvent{w.event(&pluginv1.RequestRecordRef{Id: id, Revision: 1})}}
		}
		first, second, finished := event(), event(), make(chan struct{})
		go func() {
			defer close(finished)
			_, _ = other.Handle(t.Context(), first)
		}()
		_, _ = w.plugin.Handle(t.Context(), second)
		<-finished
		w.pass(time.Hour)
		w.shows(id, working, "Pending")
		w.has("silo pending")
		if n := w.books.Count(shelfarrtest.Order); n != 1 {
			t.Fatalf("%d orders, want 1", n)
		}
	}
}

// Without its scope a retry becomes a new order. That is another change, and
// the permission can be gone by then.
func TestPermissionChangesBeforeABookIsOrderedAnew(t *testing.T) {
	w := withBooks(t)
	id := w.request(alice, bookTitle(audiobook), nil)
	w.deliver()
	w.books.Set(1, shelfarr.Failed)
	w.pass(time.Minute)
	w.do(boss, kindRetry, id)
	w.books.Intercept(func(_ http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/retry") {
			w.host.mu.Lock()
			defer w.host.mu.Unlock()
			w.host.grants[alice]["request"] = needsAsking
		}
		return false
	})
	w.pass(time.Hour)
	w.shows(id, waiting, "Waiting for approval")
	w.has("silo failed")
	w.do(boss, kindApprove, id)
	w.pass(time.Minute)
	w.shows(id, working, "Pending")
	w.has("silo failed", "silo pending")
}
