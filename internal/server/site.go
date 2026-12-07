package server

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	molt "moltclient"
)

//go:embed chrome.html download.html terms.html privacy.html
var pageFiles embed.FS

//go:embed site
var siteFiles embed.FS

//go:embed docs/*.html
var docsFiles embed.FS

// siteURL is the canonical origin for the public pages.
const siteURL = "https://bellion.app"

// canonicalHost redirects page requests on Config.SiteAliases to siteURL, so
// search engines index one name. Only pages: the app may still use /ws and
// /v1 on those hosts.
func (s *Server) canonicalHost(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if slices.Contains(s.cfg.SiteAliases, strings.ToLower(r.Host)) {
			http.Redirect(w, r, siteURL+r.URL.RequestURI(), http.StatusMovedPermanently)
			return
		}
		h(w, r)
	}
}

// siteFile serves an embedded icon or image.
func siteFile(name, ctype string) http.HandlerFunc {
	b, err := siteFiles.ReadFile("site/" + name)
	if err != nil {
		panic(err)
	}
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", ctype)
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.Write(b)
	}
}

// siteCSS is the stylesheet every public page shares, served at
// /static/site.css. Pages link it with a content hash (siteCSSURL), so
// browsers can cache it for long and still get a new one after a deploy.
var siteCSS = func() []byte {
	b, err := siteFiles.ReadFile("site/site.css")
	if err != nil {
		panic(err)
	}
	return b
}()

var siteCSSVersion = func() string {
	h := sha256.Sum256(siteCSS)
	return hex.EncodeToString(h[:6])
}()

var siteCSSURL = "/static/site.css?v=" + siteCSSVersion

func handleSiteCSS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	if r.URL.Query().Get("v") == siteCSSVersion {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=300")
	}
	w.Write(siteCSS)
}

// siteFuncs are the template functions the page chrome (chrome.html) uses.
var siteFuncs = template.FuncMap{
	"hasPrefix": strings.HasPrefix,
	"css":       func() string { return siteCSSURL },
}

// sitePage parses a page from pageFiles together with the shared chrome.
func sitePage(name string) *template.Template {
	return template.Must(template.New(name).Funcs(siteFuncs).ParseFS(pageFiles, "chrome.html", name))
}

// renderPage renders a page that doesn't change at runtime.
func renderPage(name string) []byte {
	var b strings.Builder
	if err := sitePage(name).ExecuteTemplate(&b, name, nil); err != nil {
		panic(err)
	}
	return []byte(b.String())
}

var (
	termsHTML   = renderPage("terms.html")
	privacyHTML = renderPage("privacy.html")
)

// siteShots are the app screenshots on the download page and in the docs,
// served at /static/shots/<name>.
var siteShots = []string{"call.webp", "lobby.webp", "lobby-discord.webp", "lobby-watch.webp", "share-options.webp", "person-panel.webp"}

// docPage is one page of the docs section.
type docPage struct {
	Path, Label, File string
}

var docPages = []docPage{
	{"/docs", "Overview", "index.html"},
	{"/docs/getting-started", "Getting started", "getting-started.html"},
	{"/docs/features", "Features", "features.html"},
	{"/docs/discord", "Discord", "discord.html"},
	{"/docs/relays", "Relays: bigger groups", "relays.html"},
	{"/docs/self-hosting", "Self-hosting", "self-hosting.html"},
	{"/docs/troubleshooting", "Troubleshooting", "troubleshooting.html"},
}

// tocEntry is one section in a docs page's "On this page" list.
type tocEntry struct {
	ID    string
	Label template.HTML
}

// docSection matches a docs page's section headings: the h2s that start a
// line (cards and the like nest theirs in other elements).
var docSection = regexp.MustCompile(`(?m)^<h2(?: id="([^"]*)")?>(.*?)</h2>`)

var (
	tagRE  = regexp.MustCompile(`<[^>]*>`)
	slugRE = regexp.MustCompile(`[^a-z0-9]+`)
)

// sectionTOC gives every section heading in body an id (a slug of its text,
// unless it has one) and returns the body and its table of contents.
func sectionTOC(body string) (string, []tocEntry) {
	var toc []tocEntry
	seen := map[string]bool{}
	body = docSection.ReplaceAllStringFunc(body, func(h string) string {
		m := docSection.FindStringSubmatch(h)
		id, label := m[1], m[2]
		if id == "" {
			id = strings.Trim(slugRE.ReplaceAllString(strings.ToLower(tagRE.ReplaceAllString(label, "")), "-"), "-")
			for base, n := id, 2; seen[id]; n++ {
				id = fmt.Sprintf("%s-%d", base, n)
			}
		}
		seen[id] = true
		toc = append(toc, tocEntry{id, template.HTML(tagRE.ReplaceAllString(label, ""))})
		return `<h2 id="` + id + `">` + label + `</h2>`
	})
	return body, toc
}

// renderDocs renders every docs page once: they don't change at runtime.
func renderDocs() map[string][]byte {
	out := map[string][]byte{}
	for _, p := range docPages {
		t := template.Must(template.New("").Funcs(siteFuncs).ParseFS(pageFiles, "chrome.html"))
		t = template.Must(t.ParseFS(docsFiles, "docs/_layout.html", "docs/"+p.File))
		var body strings.Builder
		if err := t.ExecuteTemplate(&body, "body", nil); err != nil {
			panic(err)
		}
		html, toc := sectionTOC(body.String())
		if len(toc) < 2 {
			toc = nil
		}
		var b strings.Builder
		data := map[string]any{"Path": p.Path, "Pages": docPages, "Body": template.HTML(html), "TOC": toc}
		if err := t.ExecuteTemplate(&b, "layout", data); err != nil {
			panic(err)
		}
		out[p.Path] = []byte(b.String())
	}
	return out
}

var docsHTML = renderDocs()

const robotsTxt = `User-agent: *
Disallow: /j/
Disallow: /v1/
Disallow: /download/

Sitemap: ` + siteURL + `/sitemap.xml
`

// sitemapXML lists the public pages.
var sitemapXML = func() string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n" + `<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">` + "\n")
	paths := []string{"/"}
	for _, p := range docPages {
		paths = append(paths, p.Path)
	}
	for _, p := range append(paths, "/terms", "/privacy") {
		b.WriteString("<url><loc>" + siteURL + p + "</loc></url>\n")
	}
	b.WriteString("</urlset>\n")
	return b.String()
}()

func textFile(body, ctype string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", ctype)
		w.Header().Set("Cache-Control", "public, max-age=3600")
		w.Write([]byte(body))
	}
}

var downloadTmpl = sitePage("download.html")

func staticPage(b []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=300")
		w.Write(b)
	}
}

// release is one platform's latest build on the update server.
type release struct {
	Platform string    `json:"platform"`
	Build    int       `json:"build"`
	Filename string    `json:"filename"`
	Size     int64     `json:"size"`
	URL      string    `json:"url"`
	Released time.Time `json:"releasedAt"`
}

// releases caches the latest release per platform for the download page.
type releases struct {
	base, channel string
	keys          []ed25519.PublicKey // the app's release signing keys
	log           *slog.Logger
	mu            sync.Mutex
	at            time.Time
	byPlatform    map[string]*release
	// setupBuild has the installer on its GitHub release when setupOK.
	setupBuild int
	setupOK    bool
}

// githubReleases is where the release workflow publishes each build's files,
// including the signed Windows installer (setupAsset).
var githubReleases = "https://github.com/martinsaul/blite/releases/download"

const setupAsset = "BellionShare-Setup.exe"

// releaseTag is the tag the release workflow ran for: bN for a beta build
// (N ends in 0), bN-stable for a stable one (N ends in 1).
func releaseTag(build int) string {
	if build%10 == 1 {
		return fmt.Sprintf("b%d-stable", build)
	}
	return fmt.Sprintf("b%d", build)
}

// setupURL returns the GitHub URL of build's installer, or "" when its
// release has none (builds from before the workflow made it) or GitHub
// couldn't say. An answer is kept until the build changes.
func (r *releases) setupURL(ctx context.Context, c *http.Client, build int) string {
	u := fmt.Sprintf("%s/%s/%s", githubReleases, releaseTag(build), setupAsset)
	if r.setupBuild == build {
		if r.setupOK {
			return u
		}
		return ""
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, u, nil)
	if err != nil {
		return ""
	}
	// GitHub answers an existing asset with a redirect to its storage.
	hc := *c
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := hc.Do(req)
	if err != nil {
		r.log.Warn("download page: checking the installer on GitHub", "build", build, "err", err)
		return ""
	}
	res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK, http.StatusFound:
		r.setupBuild, r.setupOK = build, true
		return u
	case http.StatusNotFound:
		r.setupBuild, r.setupOK = build, false
	default:
		r.log.Warn("download page: checking the installer on GitHub", "build", build, "status", res.Status)
	}
	return ""
}

// downloads are the update server's packages the page offers, by key:
// the app per platform, and the Windows installer (a small bootstrapper that
// installs the latest build; it lives on stable). Builds whose GitHub
// release has the installer get it from there instead (windows-installer).
var downloads = []struct{ key, pkg, channel, platform string }{
	{"windows-amd64", "blite", "", "windows-amd64"},
	{"linux-amd64", "blite", "", "linux-amd64"},
	{"windows-setup", "blite-setup", "stable", "windows-amd64"},
}

// get returns the latest releases, refetched at most every 5 minutes. Only
// manifests that verify as the app's updater checks them count; when one
// doesn't, the page keeps the last verified build for it.
func (r *releases) get(ctx context.Context) map[string]*release {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.byPlatform != nil && time.Since(r.at) < 5*time.Minute {
		return r.byPlatform
	}
	m := map[string]*release{}
	c := http.Client{Timeout: 10 * time.Second}
	for _, d := range downloads {
		ch := d.channel
		if ch == "" {
			ch = r.channel
		}
		rel, err := r.fetch(ctx, &c, d.pkg, ch, d.platform)
		if err == nil {
			m[d.key] = rel
			continue
		}
		if errors.Is(err, molt.ErrNoRelease) {
			continue
		}
		if !errors.Is(err, errFetch) {
			r.log.Warn("download page: manifest not verified", "package", d.pkg, "platform", d.platform, "err", err)
		}
		if old := r.byPlatform[d.key]; old != nil {
			m[d.key] = old
		}
	}
	if w := m["windows-amd64"]; w != nil {
		if u := r.setupURL(ctx, &c, w.Build); u != "" {
			m["windows-installer"] = &release{Platform: w.Platform, Build: w.Build, Filename: setupAsset, URL: u, Released: w.Released}
		}
	}
	if len(m) > 0 || r.byPlatform == nil {
		r.byPlatform, r.at = m, time.Now()
	}
	return r.byPlatform
}

// errFetch marks a manifest the page couldn't get (not one that failed
// verification).
var errFetch = errors.New("fetching the manifest failed")

// fetch gets one channel manifest and checks it with the app's updater
// code: a signature by a trusted key, the package, channel and platform it
// was asked for, and that it hasn't expired.
func (r *releases) fetch(ctx context.Context, c *http.Client, pkg, ch, platform string) (*release, error) {
	u := fmt.Sprintf("%s/v1/manifest/%s/%s/%s", strings.TrimRight(r.base, "/"), url.PathEscape(pkg), url.PathEscape(ch), url.PathEscape(platform))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, errors.Join(errFetch, err)
	}
	res, err := c.Do(req)
	if err != nil {
		return nil, errors.Join(errFetch, err)
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, molt.ErrNoRelease
	default:
		return nil, fmt.Errorf("%w: %s", errFetch, res.Status)
	}
	var env molt.Envelope
	if err := json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&env); err != nil {
		return nil, errors.Join(errFetch, err)
	}
	p, err := molt.Verify(env, r.keys)
	if err == nil {
		err = p.Check(pkg, ch, platform, time.Now())
	}
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(p.URL, "https://") {
		return nil, fmt.Errorf("%w: download URL %q is not https", molt.ErrBadSignature, p.URL)
	}
	return &release{Platform: p.Platform, Build: int(p.Build), Filename: p.Filename, Size: p.Size, URL: p.URL, Released: p.ReleasedAt}, nil
}

func (s *Server) handleDownloadPage(w http.ResponseWriter, r *http.Request) {
	rel := s.releases.get(r.Context())
	type dl struct {
		Build    int
		Size     string
		Released string
	}
	data := map[string]any{}
	for p, x := range rel {
		data[strings.ReplaceAll(strings.TrimSuffix(p, "-amd64"), "-", "_")] = &dl{x.Build, fmt.Sprintf("%.0f MB", float64(x.Size)/1e6), x.Released.Format("January 2, 2006")}
	}
	if a := s.android.get(r.Context()); a != nil {
		data["android"] = newAndroidDL(a)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=60")
	downloadTmpl.Execute(w, data)
}

// handleDownload sends the latest download: windows (the installer from the
// current build's GitHub release, else the update server's, else the zip),
// windows-zip (the portable zip), linux or android (the APK).
func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	if r.PathValue("platform") == "android" {
		a := s.android.get(r.Context())
		if a == nil {
			http.Error(w, "the Android app isn't available right now; try again later", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=60")
		http.Redirect(w, r, a.URL, http.StatusFound)
		return
	}
	rel := s.releases.get(r.Context())
	var x *release
	switch p := r.PathValue("platform"); p {
	case "windows":
		for _, k := range []string{"windows-installer", "windows-setup", "windows-amd64"} {
			if x = rel[k]; x != nil {
				break
			}
		}
	case "windows-zip":
		x = rel["windows-amd64"]
	default:
		x = rel[p+"-amd64"]
	}
	if x == nil {
		http.Error(w, "no release available right now; try again later", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=60")
	http.Redirect(w, r, x.URL, http.StatusFound)
}
