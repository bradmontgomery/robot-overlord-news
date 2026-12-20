package main

import (
	"bytes"
	"database/sql"
	"embed"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"html/template"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yuin/goldmark"
	_ "modernc.org/sqlite"
)

//go:embed templates/* static/*
var content embed.FS

const (
	pageSize = 20
	// maxPage bounds ?page= so (page-1)*pageSize can't overflow and huge
	// OFFSET scans can't be used to burn CPU.
	maxPage = 1_000_000
	// /api/present returns up to this many articles when no page is selected;
	// ?limit= can lower (or raise, up to the max) it.
	presentDefaultLimit = 2000
	presentMaxLimit     = 2000
)

// siteBaseURL is the canonical public origin used to build absolute URLs
// (RSS links). It is baked into the binary -- override at build time with
// `go build -ldflags "-X main.siteBaseURL=https://example.test"` -- and is
// never reconstructed from request headers, which clients can spoof.
var siteBaseURL = "https://robot-overlord.news"

type Article struct {
	ID          int
	Topics      []string
	Title       string
	URL         string
	Summary     string
	FetchedAt   string
	PublishedOn string
}

type DayCount struct {
	Date  string // 2006-01-02
	Label string // e.g. "Jun 22"
	Count int
	Pct   int // bar height as percent of the busiest day (0-100)
}

type NameCount struct {
	Name  string
	Count int
}

// RSS 2.0 feed types. These exist only to be marshaled by encoding/xml --
// string fields are plain chardata so the encoder handles escaping (article
// titles routinely contain curly quotes and ampersands).
type rssFeed struct {
	XMLName xml.Name   `xml:"rss"`
	Version string     `xml:"version,attr"`
	Atom    string     `xml:"xmlns:atom,attr"`
	Channel rssChannel `xml:"channel"`
}

type rssChannel struct {
	Title         string      `xml:"title"`
	Link          string      `xml:"link"`
	Description   string      `xml:"description"`
	Language      string      `xml:"language"`
	LastBuildDate string      `xml:"lastBuildDate,omitempty"`
	AtomLink      rssAtomLink `xml:"atom:link"`
	Items         []rssItem   `xml:"item"`
}

type rssAtomLink struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr"`
	Type string `xml:"type,attr"`
}

type rssItem struct {
	Title       string   `xml:"title"`
	Link        string   `xml:"link"`
	GUID        rssGUID  `xml:"guid"`
	PubDate     string   `xml:"pubDate,omitempty"`
	Description string   `xml:"description"`
	Categories  []string `xml:"category"`
}

type rssGUID struct {
	Value       string `xml:",chardata"`
	IsPermaLink bool   `xml:"isPermaLink,attr"`
}

type PageData struct {
	Articles       []Article
	Topics         []NameCount
	AllTopicsCount int
	CurrentPage    int
	TotalPages     int
	FilterTopic    string
	FilterDate     string
	RecentDates    []string
	DailyCounts    []DayCount
	TopicCounts    []NameCount
	SourceCounts   []NameCount
	TotalCount     int
	DailySummary   string
	FilterQuery    string
}

var db *sql.DB
var indexTmpl *template.Template
var statsTmpl *template.Template

func main() {
	dbPath := os.Getenv("NEWS_DB")
	if dbPath == "" {
		dbPath = "../agent/news_data.db"
	}

	// The "file:" prefix is required: modernc.org/sqlite ignores mode=ro on a bare
	// path and opens read-write, creating the file if it is missing. _pragma applies
	// query_only to every pooled connection, not just the first.
	var err error
	db, err = sql.Open("sqlite", "file:"+dbPath+"?mode=ro&_pragma=query_only(1)")
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	defer db.Close()

	db.SetMaxOpenConns(1)

	// sql.Open is lazy; fail at startup on a bad path instead of 500ing every request.
	if err = db.Ping(); err != nil {
		log.Fatalf("open db %s: %v", dbPath, err)
	}

	if err = loadTemplates(); err != nil {
		log.Fatalf("parse templates: %v", err)
	}

	addr := os.Getenv("NEWS_LISTEN_ADDR")
	if addr == "" {
		addr = "127.0.0.1:8080"
	}
	log.Printf("listening on http://%s  db=%s", addr, dbPath)
	log.Fatal(newServer(addr, securityHeaders(newMux())).ListenAndServe())
}

// loadTemplates parses every embedded template once at startup. Extracted
// from main so tests can initialize the same global templates.
func loadTemplates() error {
	funcMap := templateFuncs()

	var err error
	indexTmpl, err = template.New("").Funcs(funcMap).ParseFS(content,
		"templates/base.html", "templates/index.html", "templates/histogram.html")
	if err != nil {
		return fmt.Errorf("parse index templates: %w", err)
	}

	statsTmpl, err = template.New("").Funcs(funcMap).ParseFS(content,
		"templates/base.html", "templates/stats.html", "templates/histogram.html")
	if err != nil {
		return fmt.Errorf("parse stats templates: %w", err)
	}
	return nil
}

// newServer builds the HTTP server with defensive timeouts so slow clients
// can't tie up connections or goroutines indefinitely.
func newServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
}

// newMux wires every route. Extracted from main so tests can exercise the
// same routing table.
func newMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/", handleIndex)
	mux.HandleFunc("/stats", handleStats)
	mux.HandleFunc("/rss", handleRSS)
	mux.HandleFunc("/api/present", handlePresent)
	mux.Handle("/static/", noDirListing(http.FileServer(http.FS(content))))
	for path, file := range metaFiles {
		mux.HandleFunc(path, serveMeta(file))
	}
	return mux
}

// noDirListing hides http.FileServer's generated directory indexes (e.g.
// /static/ and /static/meta/).
func noDirListing(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func templateFuncs() template.FuncMap {
	return template.FuncMap{
		"markdown": func(s string) template.HTML {
			var buf bytes.Buffer
			if err := goldmark.Convert([]byte(s), &buf); err != nil {
				return template.HTML(template.HTMLEscapeString(s))
			}
			return template.HTML(buf.String())
		},
		"add": func(a, b int) int { return a + b },
		"sub": func(a, b int) int { return a - b },
		"seq": func(n int) []int {
			s := make([]int, n)
			for i := range s {
				s[i] = i + 1
			}
			return s
		},
		"topicColor": topicColor,
		"domain":     fqdn,
		"safeURL":    safeHTTPURL,
		"formatDate": func(dateStr string) string {
			t, err := time.Parse("2006-01-02", dateStr)
			if err != nil {
				return dateStr
			}
			today := time.Now().Format("2006-01-02")
			yesterday := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
			switch dateStr {
			case today:
				return "Today (" + t.Format("Jan 2") + ")"
			case yesterday:
				return "Yesterday (" + t.Format("Jan 2") + ")"
			default:
				return t.Format("Jan 2")
			}
		},
		"truncate": truncate,
		"formatTime": func(s string) string {
			t, err := time.Parse(time.RFC3339Nano, s)
			if err != nil {
				return s
			}
			return t.Format("Jan 2, 2006 3:04 PM")
		},
		"toJSON": func(v interface{}) (string, error) {
			b, err := json.Marshal(v)
			if err != nil {
				return "", err
			}
			return string(b), nil
		},
		// filterQuery builds a "?k=v&..." query string from name/value
		// pairs, skipping any pair whose value is empty. Used to carry the
		// active topic/date/q filters (and page) across links without the
		// ambiguous-URL-context errors html/template raises on branching
		// href="...{{if}}...{{end}}" constructions.
		"filterQuery": func(pairs ...string) (string, error) {
			if len(pairs)%2 != 0 {
				return "", fmt.Errorf("filterQuery: odd number of args")
			}
			v := url.Values{}
			for i := 0; i+1 < len(pairs); i += 2 {
				if pairs[i+1] != "" {
					v.Set(pairs[i], pairs[i+1])
				}
			}
			if len(v) == 0 {
				return "", nil
			}
			return "?" + v.Encode(), nil
		},
	}
}

// truncate shortens s to at most n runes, appending an ellipsis when it
// actually cuts. Rune-aware so multi-byte characters are never split.
func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	if n <= 0 {
		return "…"
	}
	return string(r[:n]) + "…"
}

// metaFiles maps root-level well-known URLs to their embedded source files.
var metaFiles = map[string]string{
	"/robots.txt":               "static/meta/robots.txt",
	"/humans.txt":               "static/meta/humans.txt",
	"/ai.txt":                   "static/meta/ai.txt",
	"/llms.txt":                 "static/meta/llms.txt",
	"/.well-known/security.txt": "static/meta/security.txt",
}

func serveMeta(file string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, err := content.ReadFile(file)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.Write(b)
	}
}

const csp = "default-src 'none'; script-src 'self'; style-src 'self'; style-src-attr 'unsafe-inline'; " +
	"img-src 'self' data:; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'"

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=(), usb=()")
		if r.Header.Get("X-Forwarded-Proto") == "https" {
			h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		next.ServeHTTP(w, r)
	})
}

// parsePage parses a ?page= value, clamping to [1, maxPage]. Non-numeric or
// below-1 values become 1.
func parsePage(raw string) int {
	p, err := strconv.Atoi(raw)
	if err != nil || p < 2 {
		return 1
	}
	if p > maxPage {
		return maxPage
	}
	return p
}

// parseLimit parses a ?limit= value. Missing or non-numeric values use def;
// numeric values are clamped to [1, max].
func parseLimit(raw string, def, max int) int {
	n, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	if n < 1 {
		return 1
	}
	if n > max {
		return max
	}
	return n
}

func handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}

	topic := r.URL.Query().Get("topic")
	dateFilter := r.URL.Query().Get("date")
	q := r.URL.Query().Get("q")
	page := parsePage(r.URL.Query().Get("page"))

	recentDates := lastNDates(5)

	summaryDate := dateFilter
	if summaryDate == "" {
		summaryDate = time.Now().Format("2006-01-02")
	}
	dailySummary, err := getDailySummary(summaryDate)
	if err != nil {
		log.Println("getDailySummary:", err)
		dailySummary = ""
	}

	topics, err := getTopics(dateFilter, q)
	if err != nil {
		http.Error(w, "db error", 500)
		log.Println("getTopics:", err)
		return
	}

	allTopicsCount, err := getFilteredTotalCount(dateFilter, q)
	if err != nil {
		http.Error(w, "db error", 500)
		log.Println("getFilteredTotalCount:", err)
		return
	}

	dailyCounts, err := getDailyCounts(10)
	if err != nil {
		log.Println("getDailyCounts:", err)
		dailyCounts = nil
	}

	// Count first so an out-of-range ?page= is clamped before the paginated
	// query runs; otherwise /?page=50 with 3 pages would fetch an empty page
	// and then label it "page 3 of 3".
	total, err := countArticles(topic, dateFilter, q)
	if err != nil {
		http.Error(w, "db error", 500)
		log.Println("countArticles:", err)
		return
	}

	totalPages := int(math.Ceil(float64(total) / float64(pageSize)))
	if totalPages == 0 {
		totalPages = 1
	}
	if page > totalPages {
		page = totalPages
	}

	_, articles, err := getArticles(topic, dateFilter, q, page)
	if err != nil {
		http.Error(w, "db error", 500)
		log.Println("getArticles:", err)
		return
	}

	data := PageData{
		Articles:       articles,
		Topics:         topics,
		AllTopicsCount: allTopicsCount,
		CurrentPage:    page,
		TotalPages:     totalPages,
		FilterTopic:    topic,
		FilterDate:     dateFilter,
		FilterQuery:    q,
		RecentDates:    recentDates,
		DailyCounts:    dailyCounts,
		TotalCount:     total,
		DailySummary:   dailySummary,
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := indexTmpl.ExecuteTemplate(w, "base.html", data); err != nil {
		log.Println("template:", err)
	}
}

const statsDays = 10

// handleStats serves a stand-alone page summarizing article activity over
// the last statsDays days: the daily histogram plus per-topic and
// per-source (FQDN) counts.
func handleStats(w http.ResponseWriter, r *http.Request) {
	topics, err := getTopics("", "")
	if err != nil {
		http.Error(w, "db error", 500)
		log.Println("getTopics:", err)
		return
	}

	total, err := getTotalCount()
	if err != nil {
		http.Error(w, "db error", 500)
		log.Println("getTotalCount:", err)
		return
	}

	dailyCounts, err := getDailyCounts(statsDays)
	if err != nil {
		log.Println("getDailyCounts:", err)
		dailyCounts = nil
	}

	topicCounts, err := getTopicCounts(statsDays)
	if err != nil {
		http.Error(w, "db error", 500)
		log.Println("getTopicCounts:", err)
		return
	}

	sourceCounts, err := getSourceCounts(statsDays)
	if err != nil {
		http.Error(w, "db error", 500)
		log.Println("getSourceCounts:", err)
		return
	}

	data := PageData{
		Topics:         topics,
		AllTopicsCount: total,
		TotalCount:     total,
		RecentDates:    lastNDates(5),
		DailyCounts:    dailyCounts,
		TopicCounts:    topicCounts,
		SourceCounts:   sourceCounts,
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := statsTmpl.ExecuteTemplate(w, "base.html", data); err != nil {
		log.Println("template:", err)
	}
}

// handlePresent serves the article list for presentation mode as JSON. It
// respects the topic/date filters, but only respects pagination if a page
// was explicitly selected in the query string — otherwise it returns up to
// presentDefaultLimit matching articles (newest first; override with
// ?limit=, clamped to presentMaxLimit) so presentation mode isn't limited
// to the first page but can't dump the whole table either.
func handlePresent(w http.ResponseWriter, r *http.Request) {
	topic := r.URL.Query().Get("topic")
	dateFilter := r.URL.Query().Get("date")
	q := r.URL.Query().Get("q")
	pageStr := r.URL.Query().Get("page")

	var articles []Article
	var err error

	if pageStr != "" {
		_, articles, err = getArticles(topic, dateFilter, q, parsePage(pageStr))
	} else {
		limit := parseLimit(r.URL.Query().Get("limit"), presentDefaultLimit, presentMaxLimit)
		articles, err = getAllArticles(topic, dateFilter, q, limit)
	}

	if err != nil {
		http.Error(w, "db error", 500)
		log.Println("handlePresent:", err)
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(w).Encode(articles); err != nil {
		log.Println("handlePresent encode:", err)
	}
}

const (
	feedDefaultLimit = 50
	feedMaxLimit     = 500
)

// baseURL returns the site's canonical absolute origin (see siteBaseURL).
// It is deliberately not reconstructed from r.Host or X-Forwarded-Proto:
// both are attacker-controlled, and reflecting them would let a spoofed
// request poison the links in the RSS feed.
func baseURL() string {
	return strings.TrimRight(siteBaseURL, "/")
}

// rssSelfURL builds the feed's atom:link self URL from known query params
// only, instead of reflecting the raw request URI into the feed.
func rssSelfURL(base, topic, date string, limit int) string {
	v := url.Values{}
	if topic != "" {
		v.Set("topic", topic)
	}
	if date != "" {
		v.Set("date", date)
	}
	if limit != feedDefaultLimit {
		v.Set("limit", strconv.Itoa(limit))
	}
	if len(v) == 0 {
		return base + "/rss"
	}
	return base + "/rss?" + v.Encode()
}

// rssPubDate converts a stored fetched_at into the RFC1123Z format RSS
// requires. A handful of legacy rows hold a bare date rather than a full
// timestamp; those fall back to midnight, and anything unparseable returns ""
// so the pubDate element is omitted entirely rather than emitted malformed.
func rssPubDate(fetchedAt string) string {
	if t, err := time.Parse(time.RFC3339Nano, fetchedAt); err == nil {
		return t.Format(time.RFC1123Z)
	}
	if t, err := time.Parse("2006-01-02", fetchedAt); err == nil {
		return t.Format(time.RFC1123Z)
	}
	return ""
}

// handleRSS serves the article list as an RSS 2.0 feed, honoring the same
// topic/date filters as the listing page plus a ?limit= override.
func handleRSS(w http.ResponseWriter, r *http.Request) {
	topic := r.URL.Query().Get("topic")
	dateFilter := r.URL.Query().Get("date")

	limit := feedDefaultLimit
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil {
		limit = n
	}
	if limit < 1 {
		limit = 1
	}
	if limit > feedMaxLimit {
		limit = feedMaxLimit
	}

	articles, err := getFeedArticles(topic, dateFilter, limit)
	if err != nil {
		http.Error(w, "db error", 500)
		log.Println("getFeedArticles:", err)
		return
	}

	base := baseURL()

	title := "Robot Overlord News"
	switch {
	case topic != "" && dateFilter != "":
		title += " — " + topic + ", " + dateFilter
	case topic != "":
		title += " — " + topic
	case dateFilter != "":
		title += " — " + dateFilter
	}

	items := make([]rssItem, 0, len(articles))
	for _, a := range articles {
		if safeHTTPURL(a.URL) == "" {
			continue
		}
		desc := a.Summary
		if a.PublishedOn != "" {
			// Original publication date belongs in the body, not pubDate --
			// see the ordering note below.
			desc = strings.TrimSpace(desc + "\n\nPublished: " + a.PublishedOn)
		}

		items = append(items, rssItem{
			Title: a.Title,
			Link:  a.URL,
			// url carries a unique index, so it's a stable permalink-style id.
			GUID: rssGUID{Value: a.URL, IsPermaLink: true},
			// pubDate is fetched_at, NOT published_on: readers re-sort and
			// de-duplicate by pubDate, so using the (often stale, often
			// missing) publication date here would silently discard the
			// save-order this feed is meant to syndicate.
			PubDate:     rssPubDate(a.FetchedAt),
			Description: desc,
			Categories:  a.Topics,
		})
	}

	lastBuild := ""
	if len(items) > 0 {
		lastBuild = items[0].PubDate
	}

	feed := rssFeed{
		Version: "2.0",
		Atom:    "http://www.w3.org/2005/Atom",
		Channel: rssChannel{
			Title:         title,
			Link:          base + "/",
			Description:   "Your new AI masters, summarized for your convenience.",
			Language:      "en-us",
			LastBuildDate: lastBuild,
			AtomLink: rssAtomLink{
				Href: rssSelfURL(base, topic, dateFilter, limit),
				Rel:  "self",
				Type: "application/rss+xml",
			},
			Items: items,
		},
	}

	w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
	if _, err := w.Write([]byte(xml.Header)); err != nil {
		log.Println("handleRSS write header:", err)
		return
	}
	enc := xml.NewEncoder(w)
	enc.Indent("", "  ")
	if err := enc.Encode(feed); err != nil {
		log.Println("handleRSS encode:", err)
	}
}

// getTopics returns per-topic article counts for the sidebar menu, honoring
// the same date/search filters as getArticles (but never the topic filter
// itself, since that would zero out every topic but the selected one).
func getTopics(date, q string) ([]NameCount, error) {
	clause, args := articleFilter("", date, q)
	where := ""
	if clause != "" {
		where = ` WHERE ` + clause
	}

	rows, err := db.Query(`SELECT topic FROM news_results`+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	counts := map[string]int{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		for _, t := range splitTopics(raw) {
			counts[t]++
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return sortedNameCounts(counts), nil
}

// sortedNameCounts converts a name->count map into a slice sorted by count
// desc, then name asc.
func sortedNameCounts(counts map[string]int) []NameCount {
	nc := make([]NameCount, 0, len(counts))
	for name, cnt := range counts {
		nc = append(nc, NameCount{name, cnt})
	}
	sort.Slice(nc, func(i, j int) bool {
		if nc[i].Count != nc[j].Count {
			return nc[i].Count > nc[j].Count
		}
		return nc[i].Name < nc[j].Name
	})
	return nc
}

// cutoffDate returns the earliest calendar date (inclusive) covered by a
// window of the last `days` days, ending today.
func cutoffDate(days int) string {
	return time.Now().AddDate(0, 0, -(days - 1)).Format("2006-01-02")
}

// getTopicCounts returns per-topic article counts for the last `days` days.
func getTopicCounts(days int) ([]NameCount, error) {
	rows, err := db.Query(`SELECT topic FROM news_results WHERE DATE(fetched_at) >= ?`, cutoffDate(days))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	counts := map[string]int{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		for _, t := range splitTopics(raw) {
			counts[t]++
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return sortedNameCounts(counts), nil
}

// getSourceCounts returns per-source (FQDN) article counts for the last
// `days` days. URL parsing can't be done cleanly in SQL, so the tally
// happens in Go using fqdn().
func getSourceCounts(days int) ([]NameCount, error) {
	rows, err := db.Query(`SELECT url FROM news_results WHERE DATE(fetched_at) >= ?`, cutoffDate(days))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	counts := map[string]int{}
	for rows.Next() {
		var rawURL string
		if err := rows.Scan(&rawURL); err != nil {
			return nil, err
		}
		if d := fqdn(rawURL); d != "" {
			counts[d]++
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return sortedNameCounts(counts), nil
}

// getTotalCount returns the total number of articles, ignoring any filter.
func getTotalCount() (int, error) {
	var total int
	err := db.QueryRow(`SELECT COUNT(*) FROM news_results`).Scan(&total)
	return total, err
}

// getFilteredTotalCount returns the distinct article count under the
// date/search filters, for the "All topics" sidebar badge. Topic tallies
// can't be summed for this since one article can list multiple topics.
func getFilteredTotalCount(date, q string) (int, error) {
	clause, args := articleFilter("", date, q)
	where := ""
	if clause != "" {
		where = ` WHERE ` + clause
	}
	var total int
	err := db.QueryRow(`SELECT COUNT(*) FROM news_results`+where, args...).Scan(&total)
	return total, err
}

// fqdn extracts the hostname from a URL, stripped of a leading "www.".
func fqdn(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return ""
	}
	return strings.TrimPrefix(u.Hostname(), "www.")
}

// safeHTTPURL returns rawURL if it is an absolute http(s) URL, else "".
func safeHTTPURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return rawURL
}

// lastNDates returns the last n calendar dates (today first, oldest last)
// formatted as "2006-01-02".
func lastNDates(n int) []string {
	dates := make([]string, n)
	for i := 0; i < n; i++ {
		dates[i] = time.Now().AddDate(0, 0, -i).Format("2006-01-02")
	}
	return dates
}

func splitTopics(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// likeEscaper neutralizes LIKE wildcards so user input matches literally
// when the pattern uses ESCAPE '\'.
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// escapeLike escapes LIKE metacharacters in s.
func escapeLike(s string) string {
	return likeEscaper.Replace(s)
}

// articleFilter builds the WHERE clause (without the "WHERE" keyword) and its
// bind args for the optional topic/date/search filters shared by getArticles,
// getAllArticles, and getFeedArticles. Returns an empty clause when none of
// the filters are set.
func articleFilter(topic, date, q string) (string, []interface{}) {
	const topicFilter = `',' || topic || ',' LIKE '%,' || ? || ',%' ESCAPE '\'`
	const dateFilter = `DATE(fetched_at) = ?`
	const searchFilter = `(title LIKE '%' || ? || '%' ESCAPE '\' OR summary LIKE '%' || ? || '%' ESCAPE '\')`

	var clauses []string
	var args []interface{}

	if topic != "" {
		clauses = append(clauses, topicFilter)
		args = append(args, escapeLike(topic))
	}
	if date != "" {
		clauses = append(clauses, dateFilter)
		args = append(args, date)
	}
	if q != "" {
		clauses = append(clauses, searchFilter)
		eq := escapeLike(q)
		args = append(args, eq, eq)
	}

	return strings.Join(clauses, " AND "), args
}

func scanArticles(rows *sql.Rows) ([]Article, error) {
	articles := []Article{}
	for rows.Next() {
		var a Article
		var rawTopic string
		if err := rows.Scan(&a.ID, &rawTopic, &a.Title, &a.URL, &a.Summary, &a.FetchedAt, &a.PublishedOn); err != nil {
			return nil, err
		}
		a.Topics = splitTopics(rawTopic)
		articles = append(articles, a)
	}
	return articles, rows.Err()
}

// countArticles returns the number of articles matching the optional
// topic/date/search filters. Handlers use it to compute totalPages and clamp
// the requested page before running the paginated query.
func countArticles(topic, date, q string) (int, error) {
	clause, args := articleFilter(topic, date, q)
	where := ""
	if clause != "" {
		where = ` WHERE ` + clause
	}
	var total int
	err := db.QueryRow(`SELECT COUNT(*) FROM news_results`+where, args...).Scan(&total)
	return total, err
}

func getArticles(topic, date, q string, page int) (int, []Article, error) {
	offset := (page - 1) * pageSize

	total, err := countArticles(topic, date, q)
	if err != nil {
		return 0, nil, err
	}

	clause, args := articleFilter(topic, date, q)
	where := ""
	if clause != "" {
		where = ` WHERE ` + clause
	}

	const cols = `SELECT id, topic, COALESCE(title,''), COALESCE(url,''), COALESCE(summary,''), fetched_at, COALESCE(published_on,'') FROM news_results`
	rows, err := db.Query(cols+where+` ORDER BY fetched_at DESC LIMIT ? OFFSET ?`, append(append([]interface{}{}, args...), pageSize, offset)...)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()

	articles, err := scanArticles(rows)
	return total, articles, err
}

// getAllArticles returns up to limit articles matching the topic/date/search
// filters, newest first. Used by presentation mode when no page has been
// explicitly selected; the limit is applied in SQL so a request can't
// materialize the whole table in memory.
func getAllArticles(topic, date, q string, limit int) ([]Article, error) {
	clause, args := articleFilter(topic, date, q)
	where := ""
	if clause != "" {
		where = ` WHERE ` + clause
	}

	const cols = `SELECT id, topic, COALESCE(title,''), COALESCE(url,''), COALESCE(summary,''), fetched_at, COALESCE(published_on,'') FROM news_results`
	rows, err := db.Query(cols+where+` ORDER BY fetched_at DESC LIMIT ?`, append(append([]interface{}{}, args...), limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	return scanArticles(rows)
}

// getFeedArticles returns the newest `limit` articles matching the topic/date
// filter, ordered by fetched_at desc. Rows with a blank url are excluded --
// an RSS item with an empty link and guid is invalid, and the data contains a
// few such rows.
func getFeedArticles(topic, date string, limit int) ([]Article, error) {
	clause, args := articleFilter(topic, date, "")
	where := ` WHERE COALESCE(url,'') != ''`
	if clause != "" {
		where += ` AND (` + clause + `)`
	}

	const cols = `SELECT id, topic, COALESCE(title,''), COALESCE(url,''), COALESCE(summary,''), fetched_at, COALESCE(published_on,'') FROM news_results`
	rows, err := db.Query(cols+where+` ORDER BY fetched_at DESC LIMIT ?`, append(append([]interface{}{}, args...), limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	return scanArticles(rows)
}

// getDailyCounts returns article counts per day for the last `days` calendar
// days (inclusive of today), oldest first, with zero-fill for empty days. It
// is a fixed overview of all articles and ignores any active topic/date filter.
func getDailyCounts(days int) ([]DayCount, error) {
	now := time.Now()

	rows, err := db.Query(
		`SELECT DATE(fetched_at) AS d, COUNT(*) FROM news_results WHERE DATE(fetched_at) >= ? GROUP BY d`,
		cutoffDate(days),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	counts := map[string]int{}
	for rows.Next() {
		var d string
		var c int
		if err := rows.Scan(&d, &c); err != nil {
			return nil, err
		}
		counts[d] = c
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]DayCount, days)
	max := 0
	for i := 0; i < days; i++ {
		t := now.AddDate(0, 0, -(days - 1 - i))
		date := t.Format("2006-01-02")
		c := counts[date]
		if c > max {
			max = c
		}
		out[i] = DayCount{Date: date, Label: t.Format("Jan 2"), Count: c}
	}

	for i := range out {
		if max > 0 && out[i].Count > 0 {
			pct := out[i].Count * 100 / max
			if pct < 4 {
				pct = 4 // keep a sliver visible for low-but-nonzero days
			}
			out[i].Pct = pct
		}
	}
	return out, nil
}

func getDailySummary(date string) (string, error) {
	var s string
	err := db.QueryRow(`SELECT summary FROM news_summaries WHERE date = ?`, date).Scan(&s)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return s, err
}

var topicColors = []string{
	"#3b82f6", "#8b5cf6", "#10b981", "#f59e0b", "#ef4444",
	"#06b6d4", "#ec4899", "#84cc16", "#f97316", "#6366f1",
}

// topicColor deterministically maps a topic name to one of topicColors. It's a
// pure hash over a short string, so it's called fresh on every render rather
// than memoized -- a cache here would need locking to be safe across concurrent
// requests, and would cost more than it saves.
//
// Keep in sync with topicColor() in static/favorites.js: both hash Unicode
// code points into a uint32 with h = h*31 + r.
func topicColor(topic string) string {
	h := uint32(0)
	for _, c := range strings.ToLower(topic) {
		h = h*31 + uint32(c)
	}
	return topicColors[h%uint32(len(topicColors))]
}
