package requests

import (
	"context"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/shelfarr"
)

var (
	validWorkID = regexp.MustCompile(`^(openlibrary|hardcover|google_books|dnb):[a-zA-Z0-9_.-]{1,128}$`)
	validISBN   = regexp.MustCompile(`^([0-9]{9}[0-9X]|[0-9]{13})$`)
)

// FindTitles handles both a search and Silo's lookup by external IDs before
// creation. Only metadata returned by Shelfarr can become a request title.
func (s *Server) FindTitles(ctx context.Context, req *pluginv1.FindRequestTitlesRequest) (*pluginv1.FindRequestTitlesResponse, error) {
	format := req.GetMediaType()
	if !isBook(format) {
		return nil, status.Error(codes.InvalidArgument, "Shelfarr searches ebooks and audiobooks")
	}
	found := s.current().books()
	if found == nil {
		return nil, status.Error(codes.FailedPrecondition, "Shelfarr is not configured")
	}
	out := &pluginv1.FindRequestTitlesResponse{}
	if req.GetPageToken() != "" {
		return out, nil // Shelfarr returns one ranked page
	}
	query := strings.TrimSpace(req.GetQuery())
	var wanted string
	if title := req.GetTitle(); title != nil {
		ids := title.GetExternalIds()
		wanted = ids[bookServer]
		if title.GetMediaType() != format || !validWorkID.MatchString(wanted) {
			return out, nil
		}
		// The v1 search endpoint has no GET by work ID. Repeat the title
		// search using a public lookup hint, then require the exact work.
		// Never use a client's title, creator or year as metadata.
		if hint := ids[lookupID]; hint != "" {
			var ok bool
			query, ok = strings.CutPrefix(hint, wanted+"|")
			if !ok || len(hint) > requestsystem.MaxIDBytes {
				return out, nil
			}
		}
		if query == "" {
			query = ids["isbn"]
		}
		if query == "" {
			query = wanted
		}
	}
	if query == "" {
		return nil, status.Error(codes.InvalidArgument, "enter a book title, author or ISBN")
	}
	client := shelfarr.New(found.URL, found.APIKey)
	books, err := client.Search(ctx, query)
	// A common title may fall outside Shelfarr's first 20 results. An ISBN
	// can narrow that search, but never replaces the work ID check below.
	if isbn := req.GetTitle().GetExternalIds()["isbn"]; err == nil && wanted != "" && isbn != query && validISBN.MatchString(isbn) &&
		!slices.ContainsFunc(books, func(b shelfarr.Book) bool { return b.WorkID == wanted }) {
		books, err = client.Search(ctx, isbn)
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		return nil, status.Error(codes.Unavailable, "Shelfarr search is unavailable. Check the connection and search:read scope.")
	}
	seen := map[string]bool{}
	for _, book := range books {
		if seen[book.WorkID] || wanted != "" && wanted != book.WorkID {
			continue
		}
		match := bookMatch(book, format)
		if match == nil {
			continue
		}
		if wanted != "" {
			for key, id := range req.GetTitle().GetExternalIds() {
				if match.Title.ExternalIds[key] != id {
					return out, nil
				}
			}
		}
		seen[book.WorkID] = true
		out.Titles = append(out.Titles, match)
		if wanted != "" || len(out.Titles) == requestsystem.MaxFoundTitles {
			break
		}
	}
	return out, nil
}

const lookupID = "shelfarr_lookup"

func bookMatch(book shelfarr.Book, format string) *pluginv1.RequestTitleMatch {
	name := clipText(book.Title)
	if name == "" || !validWorkID.MatchString(book.WorkID) ||
		book.ContentKind != "" && book.ContentKind != "book" ||
		book.AvailableBookTypes != nil && !slices.Contains(book.AvailableBookTypes, format) {
		return nil
	}

	// Silo sends back only external IDs, potentially to a different process.
	// Use the catalog title, never the user's search terms. Bind the hint to
	// its work so unrelated titles with the same name share no lookup ID.
	hint := book.WorkID + "|" + name
	if len(hint) > requestsystem.MaxIDBytes {
		hint = hint[:requestsystem.MaxIDBytes]
		for !utf8.ValidString(hint) {
			hint = hint[:len(hint)-1]
		}
	}
	provider, id, _ := strings.Cut(book.WorkID, ":")
	ids := map[string]string{bookServer: book.WorkID, provider: id, lookupID: strings.TrimSpace(hint)}
	if isbn, ok := strings.CutPrefix(book.CanonicalKey, "isbn:"); ok {
		isbn = strings.NewReplacer("-", "", " ", "").Replace(strings.ToUpper(isbn))
		if validISBN.MatchString(isbn) {
			ids["isbn"] = isbn
		}
	}
	title := &pluginv1.RequestTitle{MediaType: format, ExternalIds: ids, Name: name, Creator: clipText(book.Author)}
	if year, err := strconv.ParseInt(book.Year.String(), 10, 32); err == nil && year > 0 {
		title.Year = int32(year)
	}
	match := &pluginv1.RequestTitleMatch{Title: title}
	if u, err := url.Parse(book.CoverURL); err == nil && u.Scheme == "https" && u.Hostname() != "" &&
		u.User == nil && len(book.CoverURL) <= requestsystem.MaxURLBytes {
		match.ImageUrl = book.CoverURL
	}
	return match
}
