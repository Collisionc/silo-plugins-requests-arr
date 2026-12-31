package requests

import (
	"cmp"
	"context"
	"log/slog"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/shelfarr"
)

var (
	validWorkID = regexp.MustCompile(`^(openlibrary|hardcover|google_books|dnb):[a-zA-Z0-9_.-]{1,128}$`)
	validISBN   = regexp.MustCompile(`^([0-9]{9}[0-9X]|[0-9]{13})$`)
	// noWord is what must not be in a search for a title and its author. Open
	// Library finds "Eats, Shoots & Leaves", but not with "Lynne Truss" after
	// it. "Ocean's" is "Ocean" there, without an "s". The marks inside Persian
	// and Catalan words do matter.
	noWord = regexp.MustCompile(`(?i:['’]s)?(?:[^\p{L}\p{M}\p{N}\p{Cf}·]+|$)`)
)

// catalogs are the names Silo has for the IDs of Shelfarr's catalogs. What
// Silo calls "openlibrary" is an edition, and Shelfarr's ID is of the work.
var catalogs = map[string]string{
	"openlibrary": "openlibrary_work", "hardcover": "hardcover", "google_books": "googlebooks", "dnb": "dnb",
}

// FindTitles handles both a search and Silo's lookup by external IDs before
// creation. Only metadata returned by Shelfarr can become a request title.
func (s *Server) FindTitles(ctx context.Context, req *pluginv1.FindRequestTitlesRequest) (*pluginv1.FindRequestTitlesResponse, error) {
	format := req.GetMediaType()
	if format != audiobook {
		return nil, status.Error(codes.InvalidArgument, "only audiobooks can be searched for")
	}
	found := s.current().books()
	if found == nil {
		return nil, status.Error(codes.FailedPrecondition, "Shelfarr is not configured")
	}
	out := &pluginv1.FindRequestTitlesResponse{}
	if req.GetPageToken() != "" {
		return out, nil // Shelfarr returns one ranked page
	}
	client := shelfarr.New(found.URL, found.APIKey)
	if title := req.GetTitle(); title != nil {
		match, err := findAgain(ctx, client, title, format)
		if err != nil {
			return nil, searchProblem(ctx, err)
		}
		if match != nil {
			out.Titles = append(out.Titles, match)
		}
		return out, nil
	}
	query := strings.TrimSpace(req.GetQuery())
	if query == "" {
		return nil, status.Error(codes.InvalidArgument, "enter a book title, author or ISBN")
	}
	books, err := client.Search(ctx, query)
	if err != nil {
		return nil, searchProblem(ctx, err)
	}
	seen := map[string]bool{}
	for _, book := range books {
		match := bookMatch(book, format, nil)
		if match == nil || seen[book.WorkID] {
			continue
		}
		seen[book.WorkID] = true
		out.Titles = append(out.Titles, match)
		if len(out.Titles) == requestsystem.MaxFoundTitles {
			break
		}
	}
	return out, nil
}

func searchProblem(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return status.FromContextError(ctx.Err()).Err()
	}
	logProblem(ctx, slog.LevelWarn, "a book search failed", "error", err)
	return status.Error(codes.Unavailable, "Shelfarr search is unavailable. Check the connection and search:read scope.")
}

const lookupID = "shelfarr_lookup"

// lookupHint is what findAgain needs of a book besides its work ID. It begins
// with that ID, so books of the same name do not share the hint.
func lookupHint(workID, name, author string) string {
	hint := workID + "|" + name + "|" + author
	if len(hint) > requestsystem.MaxIDBytes {
		hint = strings.ToValidUTF8(hint[:requestsystem.MaxIDBytes], "") // it can end inside a character
		if end := strings.LastIndexByte(hint, ' '); end > 0 {
			hint = hint[:end] // half a word finds nothing
		}
	}
	return strings.TrimSpace(hint)
}

// findAgain finds a book of an earlier search. Silo sends back only its IDs,
// potentially to a different process, and Shelfarr cannot look up a work. So
// the words in the hint are searched for, and only a book with one of the work
// IDs counts: its own catalog may not answer this time. The author is among the
// words because other books of a common title would fill the answer. If that
// finds nothing, the ISBN or the title alone still can.
func findAgain(ctx context.Context, client *shelfarr.Client, title *pluginv1.RequestTitle, format string) (*pluginv1.RequestTitleMatch, error) {
	asked := title.GetExternalIds()
	wanted, hint := asked[bookServer], asked[lookupID]
	words, ok := strings.CutPrefix(hint, wanted+"|")
	if title.GetMediaType() != format || !validWorkID.MatchString(wanted) || hint != "" && !ok || len(hint) > requestsystem.MaxIDBytes {
		return nil, nil
	}
	second, _, _ := strings.Cut(words, "|")
	if validISBN.MatchString(asked["isbn"]) {
		second = asked["isbn"]
	}
	first, works := strings.TrimSpace(noWord.ReplaceAllString(words, " ")), workIDs(title)
	for i, query := range []string{first, second} {
		if query == "" || i > 0 && query == first {
			continue
		}
		books, err := client.Search(ctx, query)
		if err != nil {
			return nil, err
		}
		for _, book := range books {
			same := slices.ContainsFunc(book.WorkIDs(), func(id string) bool { return slices.Contains(works, id) })
			if match := bookMatch(book, format, asked); same && match != nil {
				return match, nil
			}
		}
	}
	return nil, nil
}

// bookMatch is a search result as a title, or nil when it is not one. asked
// are the IDs of a lookup. Its catalogs need not answer as they did the first
// time: the title keeps the IDs they still confirm, and leaves out the others,
// because Silo takes no title that contradicts what it asked for.
func bookMatch(book shelfarr.Book, format string, asked map[string]string) *pluginv1.RequestTitleMatch {
	name, author, workID := clipText(book.Title), clipText(book.Author), cmp.Or(asked[bookServer], book.WorkID)
	if name == "" || !validWorkID.MatchString(workID) ||
		book.ContentKind != "" && book.ContentKind != "book" ||
		book.AvailableBookTypes != nil && !slices.Contains(book.AvailableBookTypes, format) {
		return nil
	}
	ids := map[string]string{bookServer: workID, lookupID: cmp.Or(asked[lookupID], lookupHint(workID, name, author))}
	for key, known := range bookIDs(book) {
		if want := asked[key]; want == "" {
			ids[key] = known[0]
		} else if slices.Contains(known, want) {
			ids[key] = want
		}
	}
	title := &pluginv1.RequestTitle{MediaType: format, ExternalIds: ids, Name: name, Creator: author}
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

// bookIDs are the IDs of a book and its editions, by the names Silo has for
// them. The first of each is the one to show.
func bookIDs(book shelfarr.Book) map[string][]string {
	ids := map[string][]string{}
	for _, workID := range book.WorkIDs() {
		catalog, id, _ := strings.Cut(workID, ":")
		if validWorkID.MatchString(workID) {
			ids[catalogs[catalog]] = append(ids[catalogs[catalog]], id)
		}
	}
	var isbns []string
	if isbn, ok := strings.CutPrefix(book.CanonicalKey, "isbn:"); ok {
		isbns = append(isbns, isbn)
	}
	for _, edition := range book.Editions {
		isbns = append(isbns, edition.ISBN13, edition.ISBN10)
	}
	for _, isbn := range isbns {
		isbn = strings.NewReplacer("-", "", " ", "").Replace(strings.ToUpper(isbn))
		if validISBN.MatchString(isbn) {
			ids["isbn"] = append(ids["isbn"], isbn)
		}
	}
	return ids
}

// workIDs are the IDs Shelfarr can know a requested book by. The first is the
// one it was found with.
func workIDs(title *pluginv1.RequestTitle) []string {
	ids := title.GetExternalIds()
	out := []string{ids[bookServer]}
	for _, catalog := range slices.Sorted(maps.Keys(catalogs)) {
		if id := ids[catalogs[catalog]]; id != "" && catalog+":"+id != out[0] {
			out = append(out, catalog+":"+id)
		}
	}
	return out
}
