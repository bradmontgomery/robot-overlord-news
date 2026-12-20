package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// setupDB points the package-level db at a fresh SQLite file with the schema
// from schema.sql, and restores nothing afterwards (each test gets its own).
func setupDB(t *testing.T) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	var err error
	db, err = sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	db.SetMaxOpenConns(1)

	stmts := []string{
		`CREATE TABLE news_results (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			topic TEXT NOT NULL,
			title TEXT,
			url TEXT,
			summary TEXT,
			fetched_at TEXT NOT NULL,
			published_on TEXT,
			model_name TEXT
		)`,
		`CREATE UNIQUE INDEX idx_news_url ON news_results (url)`,
		`CREATE TABLE news_summaries (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			date TEXT NOT NULL UNIQUE,
			summary TEXT NOT NULL,
			created_at TEXT NOT NULL,
			model_name TEXT
		)`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("init schema: %v", err)
		}
	}
	t.Cleanup(func() { _ = db.Close() })
}

var loadOnce sync.Once
var loadErr error

// setupApp gives the test a fresh DB and parsed templates.
func setupApp(t *testing.T) {
	t.Helper()
	setupDB(t)
	loadOnce.Do(func() { loadErr = loadTemplates() })
	if loadErr != nil {
		t.Fatalf("loadTemplates: %v", loadErr)
	}
}

func insertArticle(t *testing.T, topic, title, url, summary, fetchedAt, publishedOn string) {
	t.Helper()
	_, err := db.Exec(
		`INSERT INTO news_results (topic, title, url, summary, fetched_at, published_on) VALUES (?, ?, ?, ?, ?, ?)`,
		topic, title, url, summary, fetchedAt, publishedOn,
	)
	if err != nil {
		t.Fatalf("insert article: %v", err)
	}
}

func TestParsePage(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		{"", 1},
		{"abc", 1},
		{"0", 1},
		{"-5", 1},
		{"1", 1},
		{"2", 2},
		{"42", 42},
		{"1000000", maxPage},
		{"1000001", maxPage},
		{"99999999999999999999", 1}, // Atoi overflow -> default page 1
	}
	for _, c := range cases {
		if got := parsePage(c.in); got != c.want {
			t.Errorf("parsePage(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}

func TestParseLimit(t *testing.T) {
	cases := []struct {
		in       string
		def, max int
		want     int
	}{
		{"", 2000, 2000, 2000},
		{"abc", 2000, 2000, 2000},
		{"0", 2000, 2000, 1},
		{"-3", 2000, 2000, 1},
		{"1", 2000, 2000, 1},
		{"5", 2000, 2000, 5},
		{"2000", 2000, 2000, 2000},
		{"9999", 2000, 2000, 2000},
		{"99999999999999999999", 50, 100, 50},
		{"7", 50, 100, 7},
	}
	for _, c := range cases {
		if got := parseLimit(c.in, c.def, c.max); got != c.want {
			t.Errorf("parseLimit(%q, %d, %d) = %d, want %d", c.in, c.def, c.max, got, c.want)
		}
	}
}

func TestEscapeLike(t *testing.T) {
	cases := map[string]string{
		"plain":      "plain",
		"100%":       `100\%`,
		"a_b":        `a\_b`,
		`back\slash`: `back\\slash`,
		"%_\\":       `\%\_\\`,
		"":           "",
		"日本語%":       "日本語\\%",
	}
	for in, want := range cases {
		if got := escapeLike(in); got != want {
			t.Errorf("escapeLike(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestArticleFilter(t *testing.T) {
	clause, args := articleFilter("", "", "")
	if clause != "" || len(args) != 0 {
		t.Errorf("empty filter = (%q, %v), want (\"\", [])", clause, args)
	}

	clause, args = articleFilter("", "", "50%")
	if !strings.Contains(clause, `ESCAPE '\'`) {
		t.Errorf("search clause missing ESCAPE: %q", clause)
	}
	if len(args) != 2 || args[0] != `50\%` || args[1] != `50\%` {
		t.Errorf("search args = %q, want [50\\%% 50\\%%]", args)
	}

	clause, args = articleFilter("a_b", "", "")
	if !strings.Contains(clause, `ESCAPE '\'`) {
		t.Errorf("topic clause missing ESCAPE: %q", clause)
	}
	if len(args) != 1 || args[0] != `a\_b` {
		t.Errorf("topic args = %v, want [a\\_b]", args)
	}

	_, args = articleFilter("t", "2026-01-01", "q")
	if len(args) != 4 || args[0] != "t" || args[1] != "2026-01-01" || args[2] != "q" || args[3] != "q" {
		t.Errorf("combined args = %v", args)
	}
}

func TestTruncate(t *testing.T) {
	cases := []struct {
		in   string
		n    int
		want string
	}{
		{"hello", 3, "hel…"},
		{"hello", 5, "hello"},
		{"hello", 10, "hello"},
		{"héllo", 2, "hé…"},
		{"héllo", 5, "héllo"},
		{"日本語テスト", 3, "日本語…"},
		{"hello", 0, "…"},
		{"", 0, ""},
	}
	for _, c := range cases {
		if got := truncate(c.in, c.n); got != c.want {
			t.Errorf("truncate(%q, %d) = %q, want %q", c.in, c.n, got, c.want)
		}
	}
}

func TestSplitTopics(t *testing.T) {
	got := splitTopics(" ai, security ,, ")
	want := []string{"ai", "security"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("splitTopics = %v, want %v", got, want)
	}
	if len(splitTopics("  ")) != 0 {
		t.Errorf("splitTopics blank should be empty")
	}
}

func TestSafeHTTPURL(t *testing.T) {
	cases := map[string]string{
		"https://example.com/a": "https://example.com/a",
		"http://example.com":    "http://example.com",
		"javascript:alert(1)":   "",
		"data:text/html,hi":     "",
		"file:///etc/passwd":    "",
		"//example.com":         "",
		"/relative":             "",
		"https://":              "",
		"":                      "",
	}
	for in, want := range cases {
		if got := safeHTTPURL(in); got != want {
			t.Errorf("safeHTTPURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFQDN(t *testing.T) {
	cases := map[string]string{
		"https://www.example.com/path": "example.com",
		"https://sub.example.com/":     "sub.example.com",
		"not a url":                    "",
		"/relative/path":               "",
	}
	for in, want := range cases {
		if got := fqdn(in); got != want {
			t.Errorf("fqdn(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRSSPubDate(t *testing.T) {
	if got := rssPubDate("2026-01-02T03:04:05Z"); got != "Fri, 02 Jan 2026 03:04:05 +0000" {
		t.Errorf("RFC3339 pubDate = %q", got)
	}
	if got := rssPubDate("2026-01-02"); got != "Fri, 02 Jan 2026 00:00:00 +0000" {
		t.Errorf("date-only pubDate = %q", got)
	}
	if got := rssPubDate("garbage"); got != "" {
		t.Errorf("garbage pubDate = %q, want empty", got)
	}
}

// TestTopicColor pins known hashes so drift from favorites.js's mirror is
// caught. Values computed with uint32(h*31 + r).
func TestTopicColor(t *testing.T) {
	cases := map[string]string{
		"ai":       "#10b981", // hash 3112, index 2
		"security": "#3b82f6", // index 0
		"AI":       "#10b981",
		"Security": "#3b82f6",
		"zzz":      topicColor("zzz"),
		"日本語":      topicColor("日本語"),
		"":         topicColor(""),
	}
	for topic, want := range cases {
		if got := topicColor(topic); got != want {
			t.Errorf("topicColor(%q) = %q, want %q", topic, got, want)
		}
	}
}

func TestBaseURLIgnoresRequestHeaders(t *testing.T) {
	orig := siteBaseURL
	t.Cleanup(func() { siteBaseURL = orig })

	siteBaseURL = "https://example.test/"
	req := httptest.NewRequest("GET", "http://evil.example/rss", nil)
	req.Host = "evil.example"
	req.Header.Set("X-Forwarded-Proto", "http")
	if got := baseURL(); got != "https://example.test" {
		t.Errorf("baseURL() = %q, want https://example.test", got)
	}

	siteBaseURL = orig
	if strings.HasSuffix(baseURL(), "/") || !strings.HasPrefix(baseURL(), "https://") {
		t.Errorf("default baseURL() = %q", baseURL())
	}
}

func TestRSSSelfURL(t *testing.T) {
	if got := rssSelfURL("https://x.test", "", "", feedDefaultLimit); got != "https://x.test/rss" {
		t.Errorf("default self url = %q", got)
	}
	got := rssSelfURL("https://x.test", "a b", "2026-01-01", 5)
	if got != "https://x.test/rss?date=2026-01-01&limit=5&topic=a+b" {
		t.Errorf("filtered self url = %q", got)
	}
}

func TestSecurityHeaders(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	h := securityHeaders(ok)

	req := httptest.NewRequest("GET", "/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	for _, name := range []string{
		"Content-Security-Policy", "X-Content-Type-Options", "X-Frame-Options",
		"Referrer-Policy", "Permissions-Policy",
	} {
		if rec.Header().Get(name) == "" {
			t.Errorf("missing header %s", name)
		}
	}
	if rec.Header().Get("Strict-Transport-Security") != "" {
		t.Errorf("HSTS should not be set without X-Forwarded-Proto: https")
	}

	req2 := httptest.NewRequest("GET", "/", nil)
	req2.Header.Set("X-Forwarded-Proto", "https")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Header().Get("Strict-Transport-Security") == "" {
		t.Errorf("HSTS missing with X-Forwarded-Proto: https")
	}
}

func TestStaticAssetsAndNoDirListing(t *testing.T) {
	mux := newMux()

	for _, p := range []string{"/static/", "/static/meta/"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", p, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s status = %d, want 404", p, rec.Code)
		}
	}

	for _, p := range []string{"/static/style.css", "/static/theme.js", "/static/favorites.js", "/robots.txt", "/static/meta/robots.txt"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", p, nil))
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Errorf("GET %s status = %d, len = %d; want 200 non-empty", p, rec.Code, rec.Body.Len())
		}
	}
}

func TestHandleRSSUsesBakedBaseAndSkipsUnsafeURLs(t *testing.T) {
	setupApp(t)
	insertArticle(t, "ai", "Older", "https://good.example/older", "summaries", "2026-01-02T00:00:00Z", "")
	insertArticle(t, "ai", "Newer", "https://good.example/newer", "summaries", "2026-01-03T00:00:00Z", "2026-01-01")
	insertArticle(t, "ai", "Evil", "javascript:alert(1)", "bad", "2026-01-04T00:00:00Z", "")

	// limit=2 selects the two newest rows: the javascript: one (skipped by the
	// handler's safeHTTPURL check) and "Newer", so exactly one item remains.
	req := httptest.NewRequest("GET", "/rss?topic=ai&limit=2", nil)
	req.Host = "evil.example"
	req.Header.Set("X-Forwarded-Proto", "http")
	rec := httptest.NewRecorder()
	handleRSS(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "evil.example") {
		t.Errorf("feed reflects spoofed Host header")
	}
	if strings.Contains(body, "javascript:") {
		t.Errorf("feed includes unsafe javascript: URL")
	}
	if !strings.Contains(body, "<link>"+baseURL()+"/</link>") {
		t.Errorf("channel link does not use baked base URL")
	}
	if !strings.Contains(body, `href="`+baseURL()+`/rss?limit=2&amp;topic=ai"`) {
		t.Errorf("atom self link not built from known params: %s", body)
	}
	if strings.Count(body, "<item>") != 1 {
		t.Errorf("expected 1 item after unsafe URL skipped, got %d", strings.Count(body, "<item>"))
	}
	if !strings.Contains(body, "https://good.example/newer") {
		t.Errorf("newest article missing")
	}
	if !strings.Contains(body, "— ai") {
		t.Errorf("feed title missing topic filter")
	}
}

func TestHandlePresentLimitAndPage(t *testing.T) {
	setupApp(t)
	for i, u := range []string{"a", "b", "c", "d", "e"} {
		insertArticle(t, "ai", "Title-"+u, "https://example.com/"+u, "s", "2026-01-0"+string(rune('1'+i))+"T00:00:00Z", "")
	}

	cases := []struct {
		query string
		want  int
	}{
		{"/api/present?limit=2", 2},
		{"/api/present?limit=0", 1},
		{"/api/present?limit=999", 5},
		{"/api/present?limit=abc", 5},
		{"/api/present", 5},
		{"/api/present?page=1", 5},
		{"/api/present?page=2", 0},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		handlePresent(rec, httptest.NewRequest("GET", c.query, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s status = %d", c.query, rec.Code)
			continue
		}
		var got []Article
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Errorf("GET %s: bad json: %v", c.query, err)
			continue
		}
		if len(got) != c.want {
			t.Errorf("GET %s returned %d articles, want %d", c.query, len(got), c.want)
		}
	}

	rec := httptest.NewRecorder()
	handlePresent(rec, httptest.NewRequest("GET", "/api/present?limit=1", nil))
	var got []Article
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got) != 1 {
		t.Fatalf("limit=1 decode: %v, len=%d", err, len(got))
	}
	if got[0].Title != "Title-e" {
		t.Errorf("expected newest first, got %q", got[0].Title)
	}
}

func TestHandleIndexPageClamp(t *testing.T) {
	setupApp(t)
	for i := 0; i < 45; i++ { // 3 pages at pageSize=20
		u := "https://example.com/p" + string(rune('a'+i%26)) + string(rune('a'+i/26))
		insertArticle(t, "ai", "T", u, "s", "2026-01-02T00:00:00Z", "")
	}

	for _, c := range []struct {
		query string
		want  string
	}{
		{"/?page=999999", "page 3 of 3"},
		{"/?page=1000000", "page 3 of 3"},
		{"/?page=50", "page 3 of 3"},
		{"/?page=-1", "page 1 of 3"},
		{"/?page=abc", "page 1 of 3"},
		{"/?page=2", "page 2 of 3"},
	} {
		rec := httptest.NewRecorder()
		handleIndex(rec, httptest.NewRequest("GET", c.query, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s status = %d", c.query, rec.Code)
			continue
		}
		body := rec.Body.String()
		if !strings.Contains(body, c.want) {
			t.Errorf("GET %s: body missing %q", c.query, c.want)
		}
		// An out-of-range page must render the clamped page's articles, not an
		// empty list labelled with the last page number.
		if !strings.Contains(body, `href="https://example.com/`) {
			t.Errorf("GET %s: no article links rendered", c.query)
		}
		if strings.Contains(body, "No articles found") {
			t.Errorf("GET %s: rendered empty state for a clamped page", c.query)
		}
	}
}

func TestHandleIndexWildcardSearchIsLiteral(t *testing.T) {
	setupApp(t)
	insertArticle(t, "ai", "alpha", "https://example.com/alpha", "s", "2026-01-02T00:00:00Z", "")
	insertArticle(t, "ai", "zeta 50% off", "https://example.com/zeta", "s", "2026-01-02T00:00:01Z", "")

	rec := httptest.NewRecorder()
	handleIndex(rec, httptest.NewRequest("GET", "/?q=%25", nil))
	body := rec.Body.String()
	if !strings.Contains(body, "zeta 50% off") {
		t.Errorf("q=%% should match the literal-percent title")
	}
	if strings.Contains(body, `href="https://example.com/alpha"`) {
		t.Errorf("q=%% should not match every article (alpha leaked in)")
	}
}

func TestHandleStatsSmoke(t *testing.T) {
	setupApp(t)
	insertArticle(t, "ai", "T", "https://example.com/x", "s", "2026-01-02T00:00:00Z", "")
	rec := httptest.NewRecorder()
	handleStats(rec, httptest.NewRequest("GET", "/stats", nil))
	if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
		t.Errorf("GET /stats status = %d, len = %d", rec.Code, rec.Body.Len())
	}
}

func TestNewServerHasTimeouts(t *testing.T) {
	s := newServer("127.0.0.1:8080", http.NewServeMux())
	if s.Addr != "127.0.0.1:8080" {
		t.Errorf("Addr = %q", s.Addr)
	}
	if s.ReadHeaderTimeout <= 0 || s.ReadTimeout <= 0 || s.WriteTimeout <= 0 || s.IdleTimeout <= 0 {
		t.Errorf("server timeouts must all be set: %+v", s)
	}
	if s.MaxHeaderBytes <= 0 {
		t.Errorf("MaxHeaderBytes unset")
	}
}
