package requests

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr"
	"github.com/Silo-Community/silo-plugins-requests-arr/internal/shelfarr"
)

// Checks tests the settings an administrator edits in Silo, and says what can
// be chosen on the server they name.
type Checks struct {
	pluginv1.UnimplementedConfigurationChecksServer
}

// checkTimeout bounds a connection test. Silo gives up after 20 seconds, and
// could not say why.
const checkTimeout = 15 * time.Second

const pickOne = "Choose one from the list."

// problems say what is wrong with a server's settings, by field.
type problems map[string]string

// TestConfiguration checks one server. Before Silo saves it, everything
// chosen has to fit as well, so a request does not have to find out.
func (c Checks) TestConfiguration(ctx context.Context, req *pluginv1.TestConfigurationRequest) (*pluginv1.TestConfigurationResponse, error) {
	all, edited, err := stagedSettings(req.GetConfig(), req.GetEditedKey())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "the settings could not be read")
	}
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	if req.GetEditedKey() == "" {
		return c.checkAll(ctx, req.GetConfig()), nil
	}
	if req.GetEditedKey() == bookServer {
		return checkShelfarr(ctx, edited, req.GetBeforeSave()), nil
	}
	in, ok := slotOf(req.GetEditedKey(), edited)
	if !ok {
		return nil, status.Error(codes.InvalidArgument, "there is no such server")
	}
	if req.GetBeforeSave() && removes(in, edited, req) {
		return checkRemoval(in, all), nil
	}
	if wrong := edited.checkConnection(); len(wrong) > 0 {
		return failedCheck(wrong, nil), nil
	}
	if req.GetBeforeSave() {
		if wrong := checkOthers(in, edited, all); len(wrong) > 0 {
			return failedCheck(wrong, nil), nil
		}
	}
	found, wrong := load(ctx, in, edited)
	if len(wrong) > 0 {
		return failedCheck(wrong, nil), nil
	}
	options := found.options(in, edited)
	if req.GetBeforeSave() {
		if wrong := edited.checkChoices(in, found); len(wrong) > 0 {
			return failedCheck(wrong, options), nil
		}
	}
	return &pluginv1.TestConfigurationResponse{Ok: true, OptionsByField: options}, nil
}

// checkAll checks every server that has settings, for a Silo that does not say
// which one is edited. Silo 0.24 does not, and shows only the message.
func (c Checks) checkAll(ctx context.Context, entries []*pluginv1.ConfigEntry) *pluginv1.TestConfigurationResponse {
	var group sync.WaitGroup
	checked, wrong := 0, make([]string, len(entries))
	for i, entry := range entries {
		edited, err := decodeService(entry.GetValue().AsMap())
		in, known := slotOf(entry.GetKey(), cmp.Or(edited, &service{}))
		if entry.GetKey() == bookServer {
			in.name, known = "Shelfarr", true
		}
		if !known || err == nil && edited.URL == "" && edited.APIKey == "" {
			continue
		}
		checked++
		group.Go(func() {
			resp, err := c.TestConfiguration(ctx, &pluginv1.TestConfigurationRequest{Config: entries, EditedKey: entry.GetKey()})
			said := slices.Sorted(maps.Values(resp.GetFieldErrors()))
			if err != nil {
				said = []string{"The settings cannot be read."}
			}
			if len(said) > 0 {
				wrong[i] = in.name + ": " + strings.Join(said, " ")
			}
		})
	}
	group.Wait()
	if checked == 0 {
		return &pluginv1.TestConfigurationResponse{Message: "Enter an address and an API key first."}
	}
	message := strings.Join(slices.DeleteFunc(wrong, func(text string) bool { return text == "" }), " ")
	return &pluginv1.TestConfigurationResponse{Ok: message == "", Message: message}
}

func checkShelfarr(ctx context.Context, edited *service, saving bool) *pluginv1.TestConfigurationResponse {
	if saving && edited.URL == "" && edited.APIKey == "" {
		return &pluginv1.TestConfigurationResponse{Ok: true}
	}
	wrong := edited.checkConnection()
	if saving && !slices.Contains([]string{"", forAdmins, forPrimary, forEveryone}, edited.BooksPage) {
		wrong["books_page"] = pickOne
	}
	if len(wrong) > 0 {
		return failedCheck(wrong, nil)
	}
	missing, err := shelfarr.New(edited.URL, edited.APIKey).Check(ctx)
	if err != nil {
		logProblem(ctx, slog.LevelWarn, "a connection test failed", "server", bookServer, "error", err)
	}
	switch code := shelfarr.StatusCode(err); {
	case errors.Is(err, shelfarr.ErrNoUser):
		return failedCheck(problems{"api_key": "This token belongs to no user and cannot order. Create one in Shelfarr under Profile > API tokens."}, nil)
	case code == http.StatusUnauthorized:
		return failedCheck(problems{"api_key": "Shelfarr does not accept this token."}, nil)
	case errors.Is(err, shelfarr.ErrUnexpected), code == http.StatusNotFound:
		return failedCheck(problems{"url": "Shelfarr does not answer here. Check the address and application prefix."}, nil)
	case err != nil:
		return failedCheck(problems{"url": arr.UnavailableReason("Shelfarr", err)}, nil)
	case len(missing) > 0:
		return failedCheck(problems{"api_key": "The token lacks " + joinWords(missing) + "."}, nil)
	}
	return &pluginv1.TestConfigurationResponse{Ok: true}
}

func failedCheck(wrong problems, options map[string]*pluginv1.ConfigOptionList) *pluginv1.TestConfigurationResponse {
	return &pluginv1.TestConfigurationResponse{Message: "Check the marked settings.", FieldErrors: wrong, OptionsByField: options}
}

// stagedSettings reads the settings as they would be.
func stagedSettings(entries []*pluginv1.ConfigEntry, key string) (all settings, edited *service, err error) {
	// Another server's unreadable entry is not this one's problem.
	all, _ = readSettings(entries)
	edited = &service{}
	for _, entry := range entries {
		if entry.GetKey() == key {
			edited, err = decodeService(entry.GetValue().AsMap())
		}
	}
	return all, edited, err
}

// removes reports whether an administrator is removing the server. A main one
// is emptied for that; one in a list is deleted, and arrives without any field.
func removes(in slot, edited *service, req *pluginv1.TestConfigurationRequest) bool {
	if in.isMain() {
		return edited.URL == "" && edited.APIKey == ""
	}
	return !slices.ContainsFunc(req.GetConfig(), func(entry *pluginv1.ConfigEntry) bool {
		return entry.GetKey() == in.key && len(entry.GetValue().GetFields()) > 0
	})
}

// checkRemoval keeps the main 4K server from being left on its own.
func checkRemoval(in slot, all settings) *pluginv1.TestConfigurationResponse {
	if !in.isMain() {
		return &pluginv1.TestConfigurationResponse{Ok: true}
	}
	if other := slotFor(in.mediaType, uhd); in.version == standard && all[other.key] != nil {
		return &pluginv1.TestConfigurationResponse{Message: "Remove " + other.name + " first."}
	}
	return &pluginv1.TestConfigurationResponse{Ok: true}
}

func (s *service) checkConnection() problems {
	wrong := problems{}
	if message := checkAddress(s.URL); message != "" {
		wrong["url"] = message
	}
	if s.APIKey == "" {
		wrong["api_key"] = "Enter the API key. A new address needs it again."
	}
	return wrong
}

// checkOthers compares a server with the others of its kind.
func checkOthers(in slot, edited *service, all settings) problems {
	wrong := problems{}
	if main := slotFor(in.mediaType, standard); in.isMain() && in.version == uhd && !all[main.key].complete() {
		return problems{"url": "Set up " + main.name + " first."}
	}
	if !in.isMain() {
		if edited.Name == "" {
			wrong["name"] = "Enter a name."
		}
		if edited.Version != standard && edited.Version != uhd {
			wrong["version"] = pickOne
		}
	}
	for _, key := range slices.Sorted(maps.Keys(all)) {
		other, ok := slotOf(key, all[key])
		if !ok || other.kind != in.kind || other.key == in.key {
			continue
		}
		if !in.isMain() && strings.EqualFold(other.name, edited.Name) {
			wrong["name"] = "Another server has this name."
		}
		if all[key].address() != edited.address() {
			continue
		}
		wrong["url"] = "Already used for " + other.quoted() + "."
		if other.version != in.version {
			// One server holds a title once, so it cannot have it in two versions.
			wrong["url"] += " Standard and 4K need separate servers."
		} else {
			wrong["url"] += " A rule can choose another folder or quality profile on it."
		}
	}
	return wrong
}

// pick is a selectable value. problem says why it does not suit.
type pick struct {
	value, label, problem string
}

// choices are what a server offers.
type choices struct {
	folders, profiles, tags, languages []pick
}

// load asks the server what it is and what can be chosen on it.
func load(ctx context.Context, in slot, given *service) (*choices, problems) {
	client := arr.NewServiceClient(given.URL, given.APIKey)
	name := arr.KindLabel(in.kind)
	failed := func(err error) problems {
		if status.Code(err) == codes.InvalidArgument { // another application, by name
			return problems{"url": status.Convert(err).Message()}
		}
		logProblem(ctx, slog.LevelWarn, "a connection test failed", "server", in.key, "error", err)
		return problems{"url": arr.UnavailableReason(name, err)}
	}
	kind, _, err := arr.DetectService(ctx, client)
	if err != nil {
		return nil, failed(err)
	}
	if kind != in.kind {
		return nil, problems{"url": "This is " + arr.KindLabel(kind) + ", not " + name + "."}
	}
	out := &choices{}
	folders, err := arr.ListRootFolders(ctx, client)
	if err != nil {
		return nil, failed(err)
	}
	for _, folder := range folders {
		one := pick{value: folder.Path, label: folder.Path}
		if !folder.Accessible {
			one.label += " (" + name + " cannot access it)"
		}
		out.folders = append(out.folders, one)
	}
	var profiles []arr.QualityProfileResource
	if err := client.GetJSON(ctx, "/api/v3/qualityprofile", &profiles); err != nil {
		return nil, failed(err)
	}
	for _, profile := range profiles {
		one := pick{value: strconv.Itoa(profile.ID), label: profile.Name, problem: profile.Misfit(in.version == uhd)}
		if one.problem != "" {
			one.label += " (" + one.problem + ")"
		}
		out.profiles = append(out.profiles, one)
	}
	tags, err := arr.ListTags(ctx, client)
	if err != nil {
		return nil, failed(err)
	}
	for _, tag := range tags {
		out.tags = append(out.tags, pick{value: strconv.Itoa(tag.ID), label: tag.Label})
	}
	if in.kind == "sonarr" {
		languages, err := arr.ListMetadataLanguages(ctx, client)
		if err != nil {
			return nil, failed(err)
		}
		for _, language := range languages {
			out.languages = append(out.languages, pick{value: strconv.Itoa(language.ID), label: language.Name})
		}
	}
	return out, nil
}

// options are the menus of the form. A saved choice the server no longer has
// stays listed, so an administrator can see it and take it back.
func (c *choices) options(in slot, s *service) map[string]*pluginv1.ConfigOptionList {
	menu := func(first []pick, offered []pick, saved ...string) *pluginv1.ConfigOptionList {
		all := slices.Concat(first, offered)
		for _, value := range saved {
			if value != "" && value != "0" && !has(all, value) {
				all = append(all, pick{value: value, label: value + " (no longer in " + arr.KindLabel(in.kind) + ")"})
			}
		}
		out := &pluginv1.ConfigOptionList{}
		for _, one := range all {
			out.Options = append(out.Options, &pluginv1.ConfigOption{Value: one.value, Label: one.label})
		}
		return out
	}
	out := map[string]*pluginv1.ConfigOptionList{
		"quality_profile_id":       menu(nil, c.profiles, strconv.Itoa(s.QualityProfileID)),
		"root_folder":              menu(nil, c.folders, s.RootFolder),
		"tags":                     menu(nil, c.tags, texts(s.Tags)...),
		"anime_quality_profile_id": menu([]pick{{value: "0", label: "Same as above"}}, c.profiles, strconv.Itoa(s.AnimeQualityProfileID)),
		"anime_root_folder":        menu([]pick{{value: "", label: "Same as above"}}, c.folders, s.AnimeRootFolder),
		"anime_tags":               menu(nil, c.tags, texts(s.AnimeTags)...),
	}
	if in.kind == "sonarr" {
		out["metadata_language"] = menu([]pick{{value: "0", label: "Sonarr default"}}, c.languages, strconv.Itoa(s.MetadataLanguage))
	}
	return out
}

func has(from []pick, value string) bool {
	return slices.ContainsFunc(from, func(p pick) bool { return p.value == value })
}

func texts(ids []int) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = strconv.Itoa(id)
	}
	return out
}

const lostTags = "Clear the tags that no longer exist."

// unsuitable says why a value cannot be chosen, or returns "".
func unsuitable(version, value string, from []pick, missing string) string {
	i := slices.IndexFunc(from, func(p pick) bool { return p.value == value })
	switch {
	case i < 0:
		return missing
	case from[i].problem != "" && version == uhd:
		return "This profile " + from[i].problem + ". Choose one that allows 2160p."
	case from[i].problem != "":
		return "This profile " + from[i].problem + ". Choose one without 2160p, or people without 4K access could get 4K."
	}
	return ""
}

// checkChoices compares the settings with what the server offers.
func (s *service) checkChoices(in slot, found *choices) problems {
	wrong := problems{}
	require := func(field, value string, from []pick, missing string) {
		if problem := unsuitable(in.version, value, from, missing); problem != "" {
			wrong[field] = problem
		}
	}
	known := func(field string, ids []int) {
		if slices.ContainsFunc(texts(ids), func(id string) bool { return !has(found.tags, id) }) {
			wrong[field] = lostTags
		}
	}
	require("root_folder", s.RootFolder, found.folders, "Choose a root folder.")
	require("quality_profile_id", strconv.Itoa(s.QualityProfileID), found.profiles, "Choose a quality profile.")
	known("tags", s.Tags)
	if s.AnimeEnabled {
		if s.AnimeRootFolder != "" {
			require("anime_root_folder", s.AnimeRootFolder, found.folders, "Choose a folder from the list.")
		}
		if s.AnimeQualityProfileID != 0 {
			require("anime_quality_profile_id", strconv.Itoa(s.AnimeQualityProfileID), found.profiles, "Choose a profile from the list.")
		}
		known("anime_tags", s.AnimeTags)
	}
	if in.kind == "radarr" {
		if !slices.Contains(minimumAvailabilities, s.MinimumAvailability) {
			wrong["minimum_availability"] = pickOne
		}
		return wrong
	}
	if !arr.IsSeriesMonitorPolicy(s.Monitor) {
		wrong["monitor"] = pickOne
	}
	if !slices.Contains(seriesTypes, s.SeriesType) {
		wrong["series_type"] = pickOne
	}
	if s.MetadataLanguage != 0 && !has(found.languages, strconv.Itoa(s.MetadataLanguage)) {
		wrong["metadata_language"] = pickOne
	}
	return wrong
}
