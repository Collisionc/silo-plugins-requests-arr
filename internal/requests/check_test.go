package requests

import (
	"maps"
	"net/http"
	"os"
	"slices"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/config"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr/arrtest"
	"github.com/Silo-Community/silo-plugins-requests-arr/internal/shelfarr/shelfarrtest"
)

// form is a server as Silo sends what an administrator typed.
func form(url string, changes map[string]any) map[string]any {
	out := map[string]any{
		"url": url, "api_key": arrtest.Key, "root_folder": arrtest.Folder, "quality_profile_id": arrtest.ProfileHD,
		"search_on_add": true, "anime_enabled": false,
	}
	maps.Copy(out, changes)
	return out
}

// check runs a check beside the world's other settings.
func (w *world) check(t *testing.T, slot string, edited map[string]any, beforeSave bool) *pluginv1.TestConfigurationResponse {
	t.Helper()
	req := &pluginv1.TestConfigurationRequest{EditedKey: slot, BeforeSave: beforeSave}
	entries := map[string]map[string]any{}
	for key, s := range w.config {
		entries[key] = map[string]any{"url": s.URL, "api_key": s.APIKey, "root_folder": s.RootFolder, "quality_profile_id": s.QualityProfileID, "name": s.Name, "version": s.Version}
	}
	entries[slot] = edited
	for key, value := range entries {
		encoded, err := structpb.NewStruct(value)
		if err != nil {
			t.Fatal(err)
		}
		req.Config = append(req.Config, &pluginv1.ConfigEntry{Key: key, Value: encoded})
	}
	resp, err := Checks{}.TestConfiguration(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetOk() != (len(resp.GetFieldErrors()) == 0 && resp.GetMessage() == "") {
		t.Errorf("the answer contradicts itself: %v", resp)
	}
	return resp
}

func optionValues(list *pluginv1.ConfigOptionList) []string {
	var out []string
	for _, option := range list.GetOptions() {
		out = append(out, option.GetValue())
	}
	return out
}

// Connecting needs no choices yet; it brings them.
func TestCheckOffersWhatTheServerHas(t *testing.T) {
	w := newWorld(t)
	resp := w.check(t, "sonarr", map[string]any{"url": w.sonarr.URL + "/", "api_key": arrtest.Key}, false)
	if !resp.GetOk() {
		t.Fatalf("a first connection failed: %v", resp)
	}
	options := resp.GetOptionsByField()
	if got := optionValues(options["root_folder"]); !slices.Contains(got, arrtest.Folder) {
		t.Errorf("folders = %v", got)
	}
	if got := optionValues(options["quality_profile_id"]); len(got) < 2 {
		t.Errorf("profiles = %v", got)
	}
	for field, first := range map[string]string{"anime_quality_profile_id": "0", "anime_root_folder": "", "metadata_language": "0"} {
		if got := optionValues(options[field]); len(got) == 0 || got[0] != first {
			t.Errorf("%s = %v, want %q first", field, got, first)
		}
	}
	// Every live menu of the form gets its choices, under its own name.
	for _, schema := range declared(t).GetGlobalConfigSchema() {
		if schema.GetKey() != "sonarr" {
			continue
		}
		for _, field := range schema.GetAdminForm().GetFields() {
			if _, answered := options[field.GetKey()]; answered != field.GetDynamicOptions() {
				t.Errorf("%s: declared live %v, answered %v", field.GetKey(), field.GetDynamicOptions(), answered)
			}
		}
	}

	// A choice the server lost stays visible, so it can be taken back.
	resp = w.check(t, "radarr", form(w.radarr.URL, map[string]any{"tags": []any{99}}), true)
	if resp.GetFieldErrors()["tags"] == "" || !slices.Contains(optionValues(resp.GetOptionsByField()["tags"]), "99") {
		t.Errorf("a tag that is gone: %v", resp)
	}
}

func TestCheckBeforeSaveRefusesWhatWouldNotWork(t *testing.T) {
	w := newWorld(t)
	for name, test := range map[string]struct {
		slot, url string
		changes   map[string]any
		field     string
		want      string
	}{
		"not an address":         {"radarr", "radarr:7878", nil, "url", "Enter an address that starts with http:// or https://."},
		"credentials":            {"radarr", "http://me:pw@radarr", nil, "url", "Remove the username and password from the address."},
		"script":                 {"radarr", "javascript:alert(1)", nil, "url", "Enter an address that starts with http:// or https://."},
		"no key":                 {"radarr", w.radarr.URL, map[string]any{"api_key": ""}, "api_key", "Enter the API key. A new address needs it again."},
		"wrong application":      {"radarr", w.sonarr.URL, nil, "url", "This is Sonarr, not Radarr."},
		"wrong key":              {"radarr", w.radarr.URL, map[string]any{"api_key": "x"}, "url", "Radarr does not accept the API key."},
		"no profile":             {"radarr", w.radarr.URL, map[string]any{"quality_profile_id": 0}, "quality_profile_id", "Choose a quality profile."},
		"no folder":              {"radarr", w.radarr.URL, map[string]any{"root_folder": "/elsewhere"}, "root_folder", "Choose a root folder."},
		"Standard that gets 4K":  {"radarr", w.radarr.URL, map[string]any{"quality_profile_id": arrtest.ProfileAny}, "quality_profile_id", "This profile allows 4K. Choose one without 2160p, or people without 4K access could get 4K."},
		"4K that cannot":         {"radarr_4k", w.radarr4.URL, nil, "quality_profile_id", "This profile does not allow 4K. Choose one that allows 2160p."},
		"anime profile":          {"radarr", w.radarr.URL, map[string]any{"anime_enabled": true, "anime_quality_profile_id": arrtest.ProfileUHD}, "anime_quality_profile_id", "This profile allows 4K. Choose one without 2160p, or people without 4K access could get 4K."},
		"one server for both":    {"radarr_4k", w.radarr.URL, map[string]any{"quality_profile_id": arrtest.ProfileUHD}, "url", "Already used for Radarr. Standard and 4K need separate servers."},
		"unknown monitor choice": {"sonarr", w.sonarr.URL, map[string]any{"monitor": "none"}, "monitor", "Choose one from the list."},
	} {
		if resp := w.check(t, test.slot, form(test.url, test.changes), true); resp.GetFieldErrors()[test.field] != test.want {
			t.Errorf("%s: got %v", name, resp)
		}
	}
	if resp := w.check(t, "radarr", form(w.radarr.URL, map[string]any{"tags": []any{7}}), true); !resp.GetOk() {
		t.Errorf("settings that work were refused: %v", resp)
	}
	w.configure(func(s settings) { delete(s, "radarr"); delete(s, "radarr_4k") })
	if resp := w.check(t, "radarr_4k", form(w.radarr4.URL, map[string]any{"quality_profile_id": arrtest.ProfileUHD}), true); resp.GetFieldErrors()["url"] != "Set up Radarr first." {
		t.Errorf("4K without Standard: %v", resp)
	}
}

func TestCheckRemoval(t *testing.T) {
	w := newWorld(t)
	asked := false
	for _, server := range []*arrtest.Sonarr{w.sonarr, w.sonarr4} {
		server.Intercept(func(http.ResponseWriter, *http.Request) bool { asked = true; return false })
	}
	if resp := w.check(t, "sonarr", nil, true); resp.GetMessage() != "Remove 4K Sonarr first." {
		t.Errorf("removing Sonarr before 4K Sonarr: %v", resp)
	}
	// Without an address it is only removed by a save; a test asks for one.
	if resp := w.check(t, "sonarr_4k", nil, false); resp.GetFieldErrors()["url"] == "" {
		t.Errorf("testing nothing: %v", resp)
	}
	if resp := w.check(t, "sonarr_4k", map[string]any{"search_on_add": true}, true); !resp.GetOk() {
		t.Errorf("removing 4K Sonarr: %v", resp)
	}
	w.configure(func(s settings) { delete(s, "sonarr_4k") })
	if resp := w.check(t, "sonarr", nil, true); !resp.GetOk() {
		t.Errorf("removing Sonarr alone: %v", resp)
	}
	if asked {
		t.Error("removing a server contacted it")
	}
}

// Silo 0.24 does not say which server is edited, and shows only the message.
func TestCheckForASiloThatNamesNoServer(t *testing.T) {
	if checkTimeout >= 20*time.Second {
		t.Errorf("Silo does not wait %v for a check", checkTimeout)
	}
	w := withBooks(t)
	good := map[string]any{"url": w.books.URL, "api_key": shelfarrtest.Token}
	wrong := map[string]any{"url": w.books.URL, "api_key": "shf_other"}
	video := map[string]any{"url": w.radarr.URL, "api_key": arrtest.Key}
	const noToken = "Shelfarr: Shelfarr does not accept this token."
	for name, test := range map[string]struct {
		entries []any // keys and values
		want    string
	}{
		"nothing":            {nil, "Enter an address and an API key first."},
		"only empty ones":    {[]any{bookServer, map[string]any{"url": " ", "books_page": forAdmins}, "radarr", map[string]any{}}, "Enter an address and an API key first."},
		"books":              {[]any{"radarr", map[string]any{}, bookServer, good}, ""},
		"both":               {[]any{"radarr", video, bookServer, good}, ""},
		"a wrong token":      {[]any{"radarr", video, bookServer, wrong}, noToken},
		"no token":           {[]any{bookServer, map[string]any{"url": w.books.URL}}, "Shelfarr: Enter the API key. A new address needs it again."},
		"nothing but token":  {[]any{bookServer, map[string]any{"api_key": shelfarrtest.Token}}, "Shelfarr: Enter an address that starts with http:// or https://."},
		"several":            {[]any{"radarr", map[string]any{"url": w.sonarr.URL, "api_key": arrtest.Key}, bookServer, wrong}, "Radarr: This is Sonarr, not Radarr. " + noToken},
		"one in a list":      {[]any{"more_radarr/a", map[string]any{"name": "Anime", "version": standard, "url": w.radarr.URL, "api_key": "other"}}, "Anime: Radarr does not accept the API key."},
		"what is unreadable": {[]any{bookServer, map[string]any{"url": 5}, "radarr", video}, "Shelfarr: The settings cannot be read."},
		"another setting":    {[]any{"other", good, "", good}, "Enter an address and an API key first."},
	} {
		t.Run(name, func(t *testing.T) {
			req := &pluginv1.TestConfigurationRequest{}
			for i := 0; i < len(test.entries); i += 2 {
				value, err := structpb.NewStruct(test.entries[i+1].(map[string]any))
				if err != nil {
					t.Fatal(err)
				}
				req.Config = append(req.Config, &pluginv1.ConfigEntry{Key: test.entries[i].(string), Value: value})
			}
			resp, err := Checks{}.TestConfiguration(t.Context(), req)
			if err != nil || resp.GetOk() != (test.want == "") || resp.GetMessage() != test.want {
				t.Errorf("got %v %v, want %q", resp, err, test.want)
			}
		})
	}
}

// The form offers whom the page for books can be for, and nothing else is saved.
func TestCheckWhoCanUseTheBooksPage(t *testing.T) {
	w := withBooks(t)
	server := func(whom any) map[string]any {
		return map[string]any{"url": w.books.URL, "api_key": shelfarrtest.Token, "books_page": whom}
	}
	m, offered := declared(t), []string{}
	for _, schema := range m.GetGlobalConfigSchema() {
		for _, field := range schema.GetAdminForm().GetFields() {
			if schema.GetKey() != bookServer || field.GetKey() != "books_page" {
				continue
			}
			for _, option := range field.GetOptions() {
				offered = append(offered, option.GetValue())
			}
			if field.GetDefaultValue().GetStringValue() != forAdmins {
				t.Errorf("without a choice it is for %v", field.GetDefaultValue())
			}
		}
	}
	if want := []string{forAdmins, forPrimary, forEveryone}; !slices.Equal(offered, want) {
		t.Errorf("the form offers %v, want %v", offered, want)
	}
	for _, whom := range append(offered, "") {
		if err := config.ValidateManifestGlobalValue(m, bookServer, server(whom)); err != nil {
			t.Errorf("%q does not fit the manifest: %v", whom, err)
		}
		if resp := w.check(t, bookServer, server(whom), true); !resp.GetOk() {
			t.Errorf("%q cannot be saved: %v", whom, resp)
		}
	}
	if resp := w.check(t, bookServer, server("friends"), true); resp.GetFieldErrors()["books_page"] != pickOne {
		t.Errorf("an unknown choice: %v", resp)
	}
	if resp := w.check(t, bookServer, server("friends"), false); !resp.GetOk() {
		t.Errorf("it stands in the way of a connection test: %v", resp)
	}
	if err := w.plugin.Configure(t.Context(), []*pluginv1.ConfigEntry{{Key: bookServer, Value: values("url", w.books.URL, "api_key", shelfarrtest.Token, "books_page", forPrimary)}}); err != nil {
		t.Fatal(err)
	}
	if got := w.plugin.current().books(); got.BooksPage != forPrimary {
		t.Errorf("the plugin has %+v", got)
	}
}

func declared(t *testing.T) *pluginv1.PluginManifest {
	t.Helper()
	raw, err := os.ReadFile("../../manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	m, err := manifest.Load(raw)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// What Silo stores for an administrator fits the manifest, and works after
// the restart that follows a save.
func TestStoredSettingsAfterRestart(t *testing.T) {
	w := newWorld(t)
	stored := form(w.radarr.URL+"/", map[string]any{"tags": []any{7}, "search_on_add": false, "anime_enabled": true, "anime_quality_profile_id": 0})
	if err := config.ValidateManifestGlobalValue(declared(t), "radarr", stored); err != nil {
		t.Errorf("the settings do not fit the manifest: %v", err)
	}
	value, err := structpb.NewStruct(stored)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.plugin.Configure(t.Context(), []*pluginv1.ConfigEntry{{Key: "radarr", Value: value}, {Key: "sonarr", Value: &structpb.Struct{}}}); err != nil {
		t.Fatal(err)
	}
	got := w.plugin.current()["radarr"]
	if got == nil || got.APIKey != arrtest.Key || got.URL != w.radarr.URL || got.SearchOnAdd || !got.MonitorMovies || len(got.Tags) != 1 {
		t.Errorf("the plugin has %+v", got)
	}
	if len(w.plugin.current()) != 1 {
		t.Errorf("the plugin has servers nobody set up: %v", w.plugin.current())
	}
}
