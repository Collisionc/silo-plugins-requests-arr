package requests

import (
	"context"
	"net/http"
	"time"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr"
	"github.com/Silo-Community/silo-plugins-requests-arr/internal/shelfarr"
)

// followBook runs after the same library, visibility, approval and in-flight
// checks as video orders. A book always has a single part and a single format.
func (j *job) followBook(ctx context.Context, o *order, wanted []*part) error {
	server := j.settings.books()
	if server == nil || o.Server != "" && server.address() != o.Server {
		j.block(wanted, "The book server needs to be checked.", "Restore the original Shelfarr connection for this request.")
		return nil
	}
	title := j.record.GetTitle()
	workID, format := title.GetExternalIds()[bookServer], title.GetMediaType()
	client := shelfarr.New(server.URL, server.APIKey)
	var remote shelfarr.Request
	var err error
	if o.Note.EntryID != 0 {
		remote, err = client.Get(ctx, o.Note.EntryID)
	} else {
		// Shelfarr lists the newest 100 requests at most. A miss after a
		// crash or a lost response is never permission to repeat a POST.
		var recent []shelfarr.Request
		recent, err = client.List(ctx, 100)
		for _, r := range recent {
			if !r.Matches(workID, format) {
				continue
			}
			if o.Note.Sent == "" && (r.Status == "failed" || r.Status == "not_found" || r.Status == "completed") {
				continue // an old attempt is not an active order
			}
			remote = r
			break
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch shelfarr.StatusCode(err) {
		case http.StatusForbidden, http.StatusUnauthorized, http.StatusNotFound:
			j.block(wanted, "The book request needs to be checked.", "Check the original Shelfarr request and the token's requests:read scope.")
		default:
			j.outage(o, wanted, err)
		}
		return nil
	}
	o.Failures = 0
	if remote.ID != 0 && !remote.Matches(workID, format) {
		j.block(wanted, "The book request needs to be checked.", "The Shelfarr request ID belongs to a different book or format.")
		return nil
	}
	if remote.ID == 0 && o.Note.Sent != "" {
		j.block(wanted, "The server did not confirm this request.", "Check Shelfarr for an existing request before trying again.")
		return nil
	}

	// A retry is a separate, explicit action. Never retry someone else's
	// request or create a new one in place of a known failed request.
	retry := o.RetryBook && o.BookCreated && (remote.Status == "failed" || remote.Status == "not_found")
	o.RetryBook = false
	if remote.ID == 0 || retry {
		action := arr.WriteAdd
		if retry {
			action = "retry"
		}
		// The host checks access and saves our intent before the API call.
		if err := j.clear(ctx, o, &arr.Write{Name: action}, server.address()); err != nil {
			return err
		}
		if retry {
			remote, err = client.Retry(ctx, remote.ID)
		} else {
			remote, err = client.Create(ctx, shelfarr.Order{
				WorkID: workID, Type: format, Title: title.GetName(), Author: title.GetCreator(),
				Year: title.GetYear(), ExternalSource: "silo",
			})
		}
		if err != nil || !remote.Matches(workID, format) {
			switch shelfarr.StatusCode(err) {
			case http.StatusUnauthorized, http.StatusForbidden, http.StatusUnprocessableEntity, http.StatusBadRequest:
				detail := "Check for an existing request and the Shelfarr token's requests:write scope."
				if retry {
					o.Note.Abort()
					detail = "Retry the failed request in Shelfarr or check the token's requests:admin scope."
				}
				j.block(wanted, "The book server refused this request.", detail)
			default:
				// A queued response without an ID also needs reconciliation.
				wanted[0].View = view{Phase: working, Label: "Confirming request"}
				j.at(o.Note.SentAt.Add(settleTime))
			}
			return nil
		}
		o.BookCreated = true
	}
	o.Server = server.address()
	o.Note = arr.OrderNote{EntryID: remote.ID}
	j.bookStatus(wanted[0], remote)
	return nil
}

func (j *job) bookStatus(p *part, r shelfarr.Request) {
	switch {
	case r.Status == "completed":
		if j.library.facts.GetUntracked() {
			p.State, p.View = partDone, availableView
			return
		}
		if p.OnDiskAt.IsZero() {
			p.OnDiskAt = j.now()
		}
		p.View = describe(arr.Unit{State: arr.OnDisk}, false, false)
		j.awaitScan(p, "Shelfarr")
		return
	case r.Status == "not_found" || r.Status == "failed" || r.Status == "awaiting_purchase" || r.Attention:
		label := map[string]string{"not_found": "No release found", "failed": "Download failed", "awaiting_purchase": "Awaiting purchase"}[r.Status]
		p.View = view{Phase: attention, Label: label, Reason: "An administrator needs to check the book request."}
		j.trouble = append(j.trouble, "needs attention in Shelfarr")
		j.later(5 * time.Minute)
		return
	case r.Status == "pending":
		p.View = view{Phase: working, Label: "Pending"}
	case r.Status == "searching":
		p.View = view{Phase: working, Label: "Searching"}
	case r.Status == "downloading":
		p.View = view{Phase: working, Label: "Downloading"}
		j.later(whileDownloading)
		return
	case r.Status == "processing":
		p.View = view{Phase: working, Label: "Finishing download"}
	default:
		p.View = view{Phase: working, Label: "Waiting for an update"}
	}
	j.later(time.Minute)
}
