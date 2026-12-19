package ui

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"blite/internal/i18n"
)

var (
	// t("...") and n("...") in app.js: the call and its key.
	jsKey = regexp.MustCompile(`\b([tn])\("((?:[^"\\]|\\.)*)"`)
	// data-i18n="..." and data-i18n-<attribute>="..." in index.html.
	htmlKey = regexp.MustCompile(`\bdata-i18n(?:-[a-z-]+)?="([^"]*)"`)
)

// webKeys finds the strings the page translates: key -> plural (n).
func webKeys(t *testing.T) map[string]bool {
	t.Helper()
	keys := map[string]bool{}
	js, err := webFS.ReadFile("web/app.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range jsKey.FindAllStringSubmatch(string(js), -1) {
		k, err := strconv.Unquote(`"` + m[2] + `"`)
		if err != nil {
			t.Fatalf("app.js: %s(%q): %v", m[1], m[2], err)
		}
		keys[k] = m[1] == "n"
	}
	html, err := webFS.ReadFile("web/index.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range htmlKey.FindAllStringSubmatch(string(html), -1) {
		keys[m[1]] = false
	}
	if len(keys) < 100 {
		t.Fatalf("found only %d keys: the patterns no longer match the page", len(keys))
	}
	return keys
}

func catalogFile(t *testing.T, tag string) map[string]any {
	t.Helper()
	b, err := os.ReadFile("../i18n/translations/" + tag + ".json")
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("%s.json: %v", tag, err)
	}
	return m
}

// TestWebStringsInCatalogs: every string the page translates is in the
// English catalog (plurals as plurals) and in every language's.
func TestWebStringsInCatalogs(t *testing.T) {
	keys := webKeys(t)
	en := catalogFile(t, "en")
	for k, plural := range keys {
		v, ok := en[k]
		switch {
		case !ok:
			t.Errorf("en.json lacks %q", k)
			continue
		case plural:
			if _, ok := v.(map[string]any); !ok {
				t.Errorf("%q: n(), but en.json has no plural forms", k)
			}
		default:
			if s, ok := v.(string); !ok || s != k {
				t.Errorf("%q: t(), but en.json doesn't map it to itself", k)
			}
		}
	}
	if len(i18n.Languages) != 28 {
		t.Errorf("%d languages, want 28", len(i18n.Languages))
	}
	for _, l := range i18n.Languages {
		c := catalogFile(t, l.Tag)
		for k := range keys {
			if _, ok := c[k]; !ok {
				t.Errorf("%s.json lacks %q", l.Tag, k)
			}
		}
	}
}

// TestI18nEndpoint: /api/i18n needs the cookie and serves the app's
// language; /api/state says which it is, and errors come translated.
func TestI18nEndpoint(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AppData", t.TempDir())
	if err := i18n.SetPreference("de"); err != nil {
		t.Fatal(err)
	}
	defer i18n.SetPreference("")
	de := catalogFile(t, "de")

	s, be, base := start(t)
	c := noRedirect()
	if r := do(t, c, "GET", base+"/api/i18n", nil); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("without the cookie: %d", r.StatusCode)
	}
	ck := do(t, c, "GET", s.URL(), nil).Cookies()[0]
	get := func(method, path string) (*http.Response, []byte) {
		t.Helper()
		req, _ := http.NewRequest(method, base+path, strings.NewReader("{}"))
		req.Header.Set("Cookie", ck.Name+"="+ck.Value)
		req.Header.Set("X-Blite", "1")
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res, b
	}

	res, b := get("GET", "/api/i18n")
	var j struct {
		Lang     string         `json:"lang"`
		RTL      bool           `json:"rtl"`
		Messages map[string]any `json:"messages"`
	}
	if res.StatusCode != 200 || json.Unmarshal(b, &j) != nil {
		t.Fatalf("GET /api/i18n = %d %s", res.StatusCode, b)
	}
	if j.Lang != "de" || j.RTL {
		t.Errorf("lang %q rtl %v, want de", j.Lang, j.RTL)
	}
	if got, want := j.Messages["Copy share link"], de["Copy share link"]; got != want || got == "Copy share link" {
		t.Errorf("Copy share link = %v, want %v", got, want)
	}
	if forms, ok := j.Messages["{{.Count}} frames"].(map[string]any); !ok || forms["one"] == nil || forms["other"] == nil {
		t.Errorf("plural forms = %v", j.Messages["{{.Count}} frames"])
	}

	if res, _ := get("GET", "/api/state"); res.Header.Get("Content-Language") != "de" {
		t.Errorf("state Content-Language = %q", res.Header.Get("Content-Language"))
	}

	be.kickErr = errors.New("only the room's owner can do that")
	_, b = get("POST", "/api/kick")
	var e struct{ Error string }
	json.Unmarshal(b, &e)
	if want := de["only the room's owner can do that"]; e.Error != want {
		t.Errorf("error = %q, want %q", e.Error, want)
	}

	// The backend's English text comes translated: the state's (a
	// Localizer), in GET and after a POST, and a list's error.
	note := "Sharing stopped: the window you shared was closed."
	be.state = noted{note}
	_, b = get("GET", "/api/state")
	var st noted
	json.Unmarshal(b, &st)
	if st.Note != de[note] || st.Note == note {
		t.Errorf("state note = %q, want %q", st.Note, de[note])
	}
	_, b = get("POST", "/api/watch")
	var p struct{ State noted }
	json.Unmarshal(b, &p)
	if p.State.Note != de[note] {
		t.Errorf("state after a POST: note = %q, want %q", p.State.Note, de[note])
	}
	be.sources = map[string]any{"targets": []string{}, "error": "not in a session"}
	_, b = get("GET", "/api/sources")
	json.Unmarshal(b, &e)
	if want := de["not in a session"]; e.Error != want || want == "" {
		t.Errorf("sources error = %q, want %q", e.Error, want)
	}

	// The pages for a missing cookie and for a stale link.
	for path, key := range map[string]string{
		"/api/state": "open Bellion Share from its tray icon",
		"/?t=stale":  "stale link: open Bellion Share from its tray icon",
	} {
		res, err := c.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if got := strings.TrimSpace(string(b)); res.StatusCode != http.StatusUnauthorized || got != de[key] || got == key {
			t.Errorf("GET %s = %d %q, want 401 %q", path, res.StatusCode, got, de[key])
		}
	}
}

// noted is a state with a note made in English.
type noted struct {
	Note string `json:"note"`
}

func (n noted) Localized() any { return noted{i18n.Msg(n.Note)} }
