package requests

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr"
	"github.com/Silo-Community/silo-plugins-requests-arr/internal/shelfarr"
)

// bookNote is what is kept of an order at Shelfarr besides its ID.
type bookNote struct {
	// MadeAt is when Shelfarr made the request. One that has its ID and was
	// made at another time is of another server, or of one that was set up anew.
	MadeAt time.Time `json:"made_at,omitzero"`
	// Newest is the highest ID there was before the order was sent. If its
	// answer is lost, the order is among those with a higher one.
	Newest int `json:"newest,omitempty"`
	// Retry: a person wants it tried again, and nothing was sent for that yet.
	Retry bool `json:"retry,omitempty"`
}

// follows reports whether the request is still the one of the note.
func (n bookNote) follows(r shelfarr.Request, workIDs []string, format string) bool {
	if n.MadeAt.IsZero() || r.CreatedAt.IsZero() {
		return r.Is(workIDs, format)
	}
	return r.Book.Type == format && r.CreatedAt.Equal(n.MadeAt)
}

// writeRetry goes on with a request that is stuck. A new order is an
// arr.WriteAdd.
const writeRetry = "retry"

const (
	checkOrder = "An administrator needs to check this request."
	notPlaced  = "This request could not be placed. An administrator needs to check it."
)

// followBook runs after the same library, visibility, approval and in-flight
// checks as video orders. A book always has a single part and a single format.
func (j *job) followBook(ctx context.Context, o *order, p *part) error {
	if !p.OnDiskAt.IsZero() {
		j.awaitBook(p) // Shelfarr is done with it
		return nil
	}
	server := j.settings.books()
	if server == nil {
		j.block([]*part{p}, "This request is waiting on server setup. Ask an administrator for help.", "No Shelfarr server is set up.")
		return nil
	}
	if err := j.isDown(bookServer); err != nil {
		j.awaitBooks(o, p, err)
		return nil
	}
	title := j.record.GetTitle()
	works, format := workIDs(title), title.GetMediaType()
	client := shelfarr.New(server.URL, server.APIKey)

	known, retry := o.Note.EntryID != 0, o.Book.Retry
	var remote shelfarr.Request
	found := false
	if known {
		var err error
		remote, err = client.Get(ctx, o.Note.EntryID)
		if err != nil && shelfarr.StatusCode(err) != http.StatusNotFound {
			return j.unread(ctx, o, p, err)
		}
		found = err == nil && o.Book.follows(remote, works, format)
	}
	newest := 0
	if !found || retry && remote.Dead() {
		// Whoever made it, a request that can still bring the book will do. One
		// that is over counts only as our own order whose answer was lost.
		recent, err := client.List(ctx, shelfarr.MaxList)
		if err != nil {
			return j.unread(ctx, o, p, err)
		}
		lost := o.Note.Sent == arr.WriteAdd && o.Server == server.address()
		i := slices.IndexFunc(recent, func(r shelfarr.Request) bool {
			return r.Is(works, format) && (r.Live() || lost && r.ID > o.Book.Newest)
		})
		if i >= 0 {
			remote, found = recent[i], true
		}
		for _, r := range recent {
			newest = max(newest, r.ID)
		}
	}
	o.Failures = 0

	switch {
	case found:
		retry = retry && remote.Stuck()
		o.Server, o.Note, o.Book = server.address(), arr.OrderNote{EntryID: remote.ID}, bookNote{MadeAt: remote.CreatedAt, Retry: retry}
		if retry {
			return j.retryBook(ctx, o, p, server, remote, newest)
		}
		j.bookStatus(p, remote, "")
		return nil
	case known && !retry:
		detail := "Shelfarr no longer shows it. It was deleted there, or the token is another user's now. Retry orders it again."
		if o.Server != server.address() {
			detail = "The Shelfarr server changed and does not have it. Retry orders it there."
		}
		j.block([]*part{p}, checkOrder, detail)
		return nil
	case !known && o.Note.Sent != "":
		// A miss is no permission to order again: Shelfarr may still be at it.
		j.block([]*part{p}, "The server did not confirm this request.", "Check Shelfarr for an existing request before trying again.")
		return nil
	}
	return j.orderBook(ctx, o, p, server, newest)
}

// bookOrder is what Shelfarr is asked for to get a title.
func bookOrder(title *pluginv1.RequestTitle) shelfarr.Order {
	works := workIDs(title)
	return shelfarr.Order{
		WorkID: works[0], WorkIDs: works, Type: title.GetMediaType(),
		Title: title.GetName(), Author: title.GetCreator(), Year: title.GetYear(),
	}
}

// orderBook sends a new order. newest is the highest request ID before it.
func (j *job) orderBook(ctx context.Context, o *order, p *part, server *service, newest int) error {
	o.Note, o.Book = arr.OrderNote{}, bookNote{Newest: newest}
	// The host checks access and saves our intent before the API call.
	if err := j.clear(ctx, o, &arr.Write{Name: arr.WriteAdd}, server.address()); err != nil {
		return err
	}
	made, err := shelfarr.New(server.URL, server.APIKey).Create(ctx, bookOrder(j.record.GetTitle()))
	if err == nil {
		o.Note, o.Book = arr.OrderNote{EntryID: made.ID}, bookNote{MadeAt: made.CreatedAt}
		o.Refused, o.Refusals = time.Time{}, 0
		j.bookStatus(p, made, "")
		return nil
	}
	if _, _, refused := arr.Refused(err); !refused {
		j.unsure(ctx, o, p, err)
		return nil
	}

	o.Server, o.Note, o.Book = "", arr.OrderNote{}, bookNote{} // nothing of it is there
	if errors.Is(err, shelfarr.ErrInLibrary) {
		o.Refused, o.Refusals = time.Time{}, 0
		j.bookArrived(p)
		return nil
	}
	// Asked again later, Shelfarr takes the order if the cause is gone. It never
	// takes two for one book.
	o.Refused, o.Refusals = j.now(), o.Refusals+1
	j.at(o.Refused.Add(refusalPause(o.Refusals)))
	if errors.Is(err, shelfarr.ErrActive) {
		p.View = view{Phase: working, Label: "Already requested", Detail: "The book server is working on another request for this book."}
		return nil
	}
	logProblem(ctx, slog.LevelWarn, "Shelfarr refused an order", "request", j.record.GetId(), "error", err)
	p.View = view{Phase: attention, Reason: notPlaced}
	j.trouble = append(j.trouble, "was rejected by Shelfarr: "+whyRefused(err))
	return nil
}

// whyRefused says what an administrator can do about an order that was refused.
func whyRefused(err error) string {
	switch code := shelfarr.StatusCode(err); {
	case errors.Is(err, shelfarr.ErrNoUser):
		return "the token belongs to no user. Create one under Profile > API tokens"
	case code == http.StatusUnauthorized:
		return "it does not accept the token"
	case code == http.StatusForbidden:
		return "the token lacks the " + shelfarr.ScopeWrite + " scope"
	default:
		return fmt.Sprintf("it answered with HTTP %d", code)
	}
}

// retryBook tries a stuck request again, as a person asked. One that was made
// in Shelfarr itself is not ours to change. When it is over, the book is
// ordered anew, and so is a book whose own request cannot be retried.
func (j *job) retryBook(ctx context.Context, o *order, p *part, server *service, remote shelfarr.Request, newest int) error {
	if !remote.Ours() {
		if remote.Dead() {
			return j.orderBook(ctx, o, p, server, newest)
		}
		o.Book.Retry = false
		j.bookStatus(p, remote, "It was requested there, so Retry cannot change it.")
		return nil
	}
	if err := j.clear(ctx, o, &arr.Write{Name: writeRetry}, server.address()); err != nil {
		return err
	}
	again, err := shelfarr.New(server.URL, server.APIKey).Retry(ctx, remote.ID)
	if _, _, refused := arr.Refused(err); err != nil && !refused {
		j.unsure(ctx, o, p, err)
		return nil
	}
	o.Note.Abort()
	switch {
	case err == nil:
		j.bookStatus(p, again, "")
	case shelfarr.StatusCode(err) != http.StatusForbidden:
		p.View = view{Phase: working, Label: "Waiting for an update"} // it has changed by now
		j.later(soon)
	case remote.Dead():
		return j.orderBook(ctx, o, p, server, newest)
	default:
		j.bookStatus(p, remote, "For Retry, it takes an administrator's token with the "+shelfarr.ScopeAdmin+" scope.")
	}
	return nil
}

// unsure waits until a change can no longer be on its way. The next look finds
// out what became of it.
func (j *job) unsure(ctx context.Context, o *order, p *part, err error) {
	logProblem(ctx, slog.LevelWarn, "the outcome of a change is unknown", "request", j.record.GetId(), "service", "Shelfarr", "change", o.Note.Sent, "error", err)
	j.markDown(bookServer, err)
	p.View = view{Phase: working, Label: "Confirming request"}
	j.at(o.Note.SentAt.Add(settleTime))
}

// unread notes that Shelfarr did not say how an order is.
func (j *job) unread(ctx context.Context, o *order, p *part, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	logProblem(ctx, slog.LevelWarn, "reading from Shelfarr failed", "request", j.record.GetId(), "error", err)
	j.markDown(bookServer, err)
	j.awaitBooks(o, p, err)
	return nil
}

// awaitBooks waits for a Shelfarr that cannot be asked. A token does not get
// better by itself.
func (j *job) awaitBooks(o *order, p *part, err error) {
	switch shelfarr.StatusCode(err) {
	case http.StatusUnauthorized, http.StatusForbidden:
		j.block([]*part{p}, checkOrder, "Shelfarr does not accept the token, or it lacks the "+shelfarr.ScopeRead+" scope.")
	default:
		j.outage(o, []*part{p}, &arr.UnavailableError{Reason: arr.UnavailableReason("Shelfarr", err), Err: err})
	}
}

// stuckBooks are the words for a request that needs a person.
var stuckBooks = map[string]struct{ label, trouble string }{
	shelfarr.Failed:           {"Download failed", "could not be downloaded by Shelfarr"},
	shelfarr.NotFound:         {"No release found", "was not found, and Shelfarr has stopped searching"},
	shelfarr.AwaitingPurchase: {"Awaiting purchase", "is only for sale. Shelfarr lists the offers"},
}

// bookView is how far Shelfarr is with a request that is not completed.
func bookView(r shelfarr.Request) view {
	switch {
	case r.Stuck():
		return view{Phase: attention, Label: stuckBooks[r.Status].label, Reason: "An administrator needs to check the book request."}
	case r.Status == shelfarr.NotFound:
		return view{Phase: working, Label: "No release found yet", Detail: "The book server will search again."}
	case r.Status == shelfarr.Pending:
		return view{Phase: working, Label: "Pending"}
	case r.Status == shelfarr.Searching:
		return view{Phase: working, Label: "Searching"}
	case r.Status == shelfarr.Downloading:
		return view{Phase: working, Label: "Downloading"}
	case r.Status == shelfarr.Processing:
		return view{Phase: working, Label: "Finishing download"}
	}
	return view{Phase: working, Label: "Waiting for an update"}
}

// bookStatus shows how far Shelfarr is with a request. advice is added to what
// those who approve are told of a stuck one.
func (j *job) bookStatus(p *part, r shelfarr.Request, advice string) {
	if r.Status == shelfarr.Completed {
		j.bookArrived(p)
		return
	}
	p.View = bookView(r)
	switch {
	case r.Stuck():
		if advice != "" {
			advice = ". " + advice
		}
		j.trouble = append(j.trouble, cmp.Or(stuckBooks[r.Status].trouble, "needs attention in Shelfarr")+advice)
	case r.Status == shelfarr.Downloading:
		j.pace(p, arr.Unit{State: arr.Downloading})
		return
	case r.Status == shelfarr.Processing:
		p.WantedAt = time.Time{}
		j.later(time.Minute)
		return
	}
	j.pace(p, arr.Unit{State: arr.Wanted})
}

// bookArrived notes that Shelfarr has the book. From now on it is up to Silo.
func (j *job) bookArrived(p *part) {
	if j.library.facts.GetUntracked() {
		p.State, p.View = partDone, availableView
		return
	}
	p.OnDiskAt = j.now()
	j.awaitBook(p)
}

// unseenView is a book that was downloaded and that Silo does not know. Its
// files can have the IDs of another edition, so nobody can tell whether it is
// in the library.
var unseenView = view{Phase: done, Label: "Downloaded", Detail: "Silo did not recognize it in the library. It may be there as another edition."}

// awaitBook waits for a downloaded book to appear in the library, for as long
// as that can take. Then the order is over: there is nothing left to do for it.
func (j *job) awaitBook(p *part) {
	if j.now().Sub(p.OnDiskAt) >= scanPatience {
		p.State, p.Unseen, p.View = partDone, true, unseenView
		return
	}
	p.View = describe(arr.Unit{State: arr.OnDisk}, false, false)
	j.awaitScan(p, "Shelfarr")
}
