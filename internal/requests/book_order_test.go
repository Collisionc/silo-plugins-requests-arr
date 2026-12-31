package requests

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

func TestShelfarrUnconfirmedOrder(t *testing.T) {
	// Shelfarr may accept a request but return no ID. The recent list can
	// also lag. A restart, repeated event or outage must not trigger a POST.
	var posts atomic.Int32
	var visible atomic.Bool
	w := withBooks(t, func(rw http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET " + bookRequests:
			if visible.Load() {
				fmt.Fprintf(rw, `{"requests":[%s,%s]}`, remoteBook(9, ebook, "searching"), remoteBook(6, audiobook, "downloading"))
			} else {
				fmt.Fprint(rw, `{"requests":[]}`)
			}
		case "POST " + bookRequests:
			posts.Add(1)
			rw.WriteHeader(http.StatusAccepted)
			fmt.Fprint(rw, `{"queued":true,"requests":[]}`)
		case "GET " + bookRequests + "/6":
			fmt.Fprint(rw, remoteBook(6, audiobook, "processing"))
		default:
			t.Errorf("unexpected call: %s %s", r.Method, r.URL.Path)
		}
	})
	id := w.request(alice, bookTitle(audiobook), nil)
	w.deliver()
	w.shows(id, working, "Confirming request")
	w.restart()
	w.pass(settleTime)
	w.shows(id, attention, "Needs attention")
	visible.Store(true)
	w.pass(whileStuck)
	w.shows(id, working, "Downloading")
	w.pass(whileDownloading)
	w.shows(id, working, "Finishing download")
	if posts.Load() != 1 {
		t.Fatalf("%d submissions", posts.Load())
	}
}

func TestShelfarrExistingOrderIsReadOnly(t *testing.T) {
	w := withBooks(t, func(rw http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET " + bookRequests:
			fmt.Fprintf(rw, `{"requests":[%s,%s]}`, remoteBook(3, audiobook, "searching"), remoteBook(2, ebook, "pending"))
		case "GET " + bookRequests + "/2":
			fmt.Fprint(rw, remoteBook(2, ebook, "failed"))
		default:
			t.Errorf("unexpected call: %s %s", r.Method, r.URL.Path)
		}
	})
	id := w.request(alice, bookTitle(ebook), nil)
	w.deliver()
	w.shows(id, working, "Pending")
	w.pass(time.Minute)
	w.shows(id, attention, "Download failed")
	w.do(boss, kindRetry, id)
	w.deliver()
	w.shows(id, attention, "Download failed")
	w.do(alice, kindCancel, id)
	w.shows(id, ended, "Cancelled")
}

func TestShelfarrRejectedAndAmbiguousWrites(t *testing.T) {
	for _, code := range []int{http.StatusForbidden, http.StatusUnprocessableEntity, http.StatusInternalServerError, http.StatusCreated} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			var posts atomic.Int32
			w := withBooks(t, func(rw http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					fmt.Fprint(rw, `{"requests":[]}`)
					return
				}
				posts.Add(1)
				rw.WriteHeader(code)
				// A successful response for the wrong format cannot confirm this order.
				fmt.Fprintf(rw, `{"errors":[%q],"requests":[%s]}`, bookToken, remoteBook(4, audiobook, "completed"))
			})
			id := w.request(alice, bookTitle(ebook), nil)
			w.deliver()
			w.restart()
			w.pass(2 * whileStuck)
			w.shows(id, attention, "Needs attention")
			if posts.Load() != 1 || strings.Contains(w.record(id).String(), bookToken) || strings.Contains(strings.Join(w.host.told, " "), bookToken) {
				t.Fatal("repeated a submission or exposed the response body")
			}
		})
	}
}

func TestShelfarrRetryAndServerChange(t *testing.T) {
	var posts, retries atomic.Int32
	w := withBooks(t, func(rw http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET " + bookRequests:
			fmt.Fprint(rw, `{"requests":[]}`)
		case "POST " + bookRequests:
			posts.Add(1)
			fmt.Fprintf(rw, `{"requests":[%s]}`, remoteBook(7, ebook, "not_found"))
		case "GET " + bookRequests + "/7":
			fmt.Fprint(rw, remoteBook(7, ebook, "not_found"))
		case "POST " + bookRequests + "/7/retry":
			retries.Add(1)
			fmt.Fprint(rw, remoteBook(7, ebook, "searching"))
		default:
			t.Errorf("unexpected call: %s %s", r.Method, r.URL.Path)
		}
	})
	id := w.request(alice, bookTitle(ebook), nil)
	w.deliver()
	w.pass(5 * time.Minute)
	w.shows(id, attention, "No release found")
	if retries.Load() != 0 {
		t.Error("retried without approval")
	}
	w.do(boss, kindRetry, id)
	w.restart()
	w.deliver()
	w.shows(id, working, "Searching")
	w.configure(func(s settings) { s[bookServer].URL += "/new-server" })
	w.pass(time.Minute)
	w.shows(id, attention, "Needs attention")
	w.do(boss, kindRetry, id)
	w.deliver()
	w.shows(id, attention, "Needs attention")
	if posts.Load() != 1 || retries.Load() != 1 {
		t.Fatalf("posts %d, retries %d", posts.Load(), retries.Load())
	}
}

func TestShelfarrHonorsLibraryAndAccess(t *testing.T) {
	w := withBooks(t, func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Errorf("ordered without access: %s", r.Method)
		}
		fmt.Fprint(rw, `{"requests":[]}`)
	})
	title := bookTitle(ebook)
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
	w.inLibrary(title, &pluginv1.LibraryTitleFacts{Present: true})
	w.shows(id, attention, "Needs attention")
	if strings.Contains(w.record(id).GetReason(), "library") {
		t.Error("disclosed hidden library")
	}
	w.host.hidden[alice] = false
	w.inLibrary(title, &pluginv1.LibraryTitleFacts{Present: true})
	w.shows(id, done, "Available")

	id = w.request(bob, bookTitle(audiobook), nil)
	w.host.grants[bob]["request"] = off
	w.deliver()
	w.shows(id, ended, "Stopped")
}
