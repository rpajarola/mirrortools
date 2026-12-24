package archiveorg

// The wayback method: mirrors what the Wayback Machine (web.archive.org)
// captured of a URL, or of everything under a URL prefix, into one plain
// directory tree, as if it had been mirrored from the live site.
//
// Every capture is listed through the Wayback CDX API, and the original
// bytes are fetched through the "id_" playback mode, which serves them
// without the Wayback Machine's toolbar and link rewriting. Only captures
// archived with status 200 are considered, so redirects and error pages
// are never stored, and identical captures of a URL are stored only once.
// The URL's newest version sits at its plain path; older versions that
// differ from it sit next to it with their capture time in the file name.

import (
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/base32"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/rpajarola/mirrortools/mirror"
	_ "modernc.org/sqlite"
)

func init() {
	mirror.Register(&mirror.Method{
		Name:     "wayback",
		Source:   "a Wayback Machine URL, e.g. https://web.archive.org/web/*/https://example.com/docs/* (a trailing * mirrors everything under the URL)",
		Describe: "mirror every distinct archived version of a URL or URL prefix from the Wayback Machine",
		SetupFlags: func(fs *flag.FlagSet) mirror.Func {
			wait := fs.Duration("wait", time.Second, "delay between requests")
			retries := fs.Int("retries", 8, "times to retry a request that failed with 429, a 5xx status or a network error")
			retryFailed := fs.Bool("retry-failed", false, "try captures again that earlier runs gave up on (e.g. 403 or 404 from the Wayback Machine)")
			return func(ctx context.Context, source, destDir string) error {
				return MirrorWayback(ctx, source, destDir, WaybackOptions{Wait: *wait, Retries: *retries, RetryFailed: *retryFailed})
			}
		},
		Match:  func(source string) bool { return waybackURLRe.MatchString(source) },
		Subdir: func(string) string { return "wayback" },
	})
}

// waybackBase is where the CDX API and playback are served from. A var so
// tests can point it at a fake server.
var waybackBase = "https://web.archive.org"

// waybackURLRe splits a Wayback Machine URL into its timestamp part ("*",
// "2003*", "20030101000000", ...) and the archived URL after it.
var waybackURLRe = regexp.MustCompile(`^https?://(?:web\.|www\.)?archive\.org/web/([^/]*)/(.+)$`)

// timeSpecRe matches the timestamp part of a Wayback Machine URL: empty or
// "*" for every capture, a timestamp prefix ("2003", "200305*") for the
// captures in that period, or a range ("2003-2005"). A playback modifier
// such as "id_" or "if_" is allowed and ignored.
var timeSpecRe = regexp.MustCompile(`^(\d{0,14})\*?(?:-(\d{0,14})\*?)?(?:[a-z]{2}_)?$`)

// WaybackQuery is what a wayback source asks for: the CDX API's url,
// matchType, from and to parameters.
type WaybackQuery struct {
	URL       string // the archived URL, without a trailing "*"
	MatchType string // "exact", "prefix" or "domain"
	From, To  string // timestamp bounds, 1-14 digits each, or empty
}

// ParseWaybackSource parses a Wayback Machine URL such as
// https://web.archive.org/web/*/https://www.example.com/docs/* into the
// query it stands for. A trailing "*" on the archived URL asks for every
// URL under it, and a leading "*." on its host for the whole domain.
func ParseWaybackSource(source string) (*WaybackQuery, error) {
	m := waybackURLRe.FindStringSubmatch(strings.TrimSpace(source))
	if m == nil {
		return nil, fmt.Errorf("not a Wayback Machine URL: %q", source)
	}
	spec, target := m[1], m[2]
	if strings.Contains(spec, ":") {
		// No timestamp at all: web.archive.org/web/https://...
		spec, target = "", spec+"/"+target
	}
	tm := timeSpecRe.FindStringSubmatch(spec)
	if tm == nil {
		return nil, fmt.Errorf("%q: bad timestamp %q", source, spec)
	}
	q := &WaybackQuery{From: tm[1], To: tm[1], MatchType: "exact"}
	if strings.Contains(spec, "-") {
		q.To = tm[2]
	}
	if strings.HasSuffix(target, "*") {
		target = strings.TrimSuffix(target, "*")
		q.MatchType = "prefix"
	}
	if !strings.Contains(target, "://") {
		target = "http://" + target
	}
	u, err := url.Parse(target)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("%q: bad archived URL %q", source, target)
	}
	if strings.HasPrefix(u.Host, "*.") {
		u.Host = strings.TrimPrefix(u.Host, "*.")
		q.MatchType = "domain"
	}
	q.URL = u.String()
	return q, nil
}

// inScope reports whether original, a URL the CDX API listed for q, is one
// q asked for. A prefix query matches on the CDX API's canonical form of
// URLs, which drops a trailing "/", so asking for /docs/* also lists
// /docs.html and /docs-old/; those are left out here, the page at /docs
// itself is kept.
func (q *WaybackQuery) inScope(original string) bool {
	if q.MatchType != "prefix" {
		return true
	}
	want, err := url.Parse(q.URL)
	if err != nil {
		return true
	}
	got, err := url.Parse(original)
	if err != nil {
		return false
	}
	if canonicalHost(got) != canonicalHost(want) {
		return false
	}
	gp, wp := got.Path, want.Path
	if got.RawQuery != "" {
		gp += "?" + got.RawQuery
	}
	if wp == "" || wp == "/" {
		return true
	}
	if !strings.HasSuffix(wp, "/") {
		return strings.HasPrefix(gp, wp)
	}
	return strings.HasPrefix(gp, wp) || gp == strings.TrimSuffix(wp, "/")
}

// canonicalHost is u's host the way the CDX API compares hosts: lowercase,
// without "www." and without a default port.
func canonicalHost(u *url.URL) string {
	h := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	if p := u.Port(); p != "" && p != "80" && p != "443" {
		h += ":" + p
	}
	return h
}

// WaybackOptions control a MirrorWayback run.
type WaybackOptions struct {
	// Wait is the delay between requests.
	Wait time.Duration
	// Retries is how many times a request is tried again after a 429, a
	// 5xx status or a network error, waiting longer each time.
	Retries int
	// RetryFailed tries captures again that earlier runs gave up on
	// because the Wayback Machine refused them (403, 404, ...) or because
	// they are truncated in the archive.
	RetryFailed bool
}

// waybackDBName holds the list of captures and what became of each, in
// destDir itself, above the per-host directories.
const waybackDBName = ".wayback.db"

// waybackTmpSuffix marks a download in progress.
const waybackTmpSuffix = ".wayback-tmp"

// waybackIdleTimeout aborts a request that has received nothing, headers
// or body, for this long. A var so tests can shorten it.
var waybackIdleTimeout = 2 * time.Minute

// cdxPageSize is how many captures one CDX API request lists. A var so
// tests can exercise paging.
var cdxPageSize = 5000

// Capture states in the database.
const (
	capPending = "pending" // not fetched yet
	capDone    = "done"    // stored as a version of its own
	capDup     = "dup"     // same content as the done capture in dupof
	capError   = "error"   // failed even after retries; tried again next run
	capFailed  = "failed"  // refused by the Wayback Machine, or truncated in the archive; tried again with RetryFailed
)

const waybackSchema = `
CREATE TABLE IF NOT EXISTS urls (
	urlkey TEXT PRIMARY KEY,           -- the CDX API's canonical form of the URL
	path   TEXT NOT NULL               -- where its newest version is stored, relative to destDir
);
CREATE TABLE IF NOT EXISTS captures (
	urlkey    TEXT NOT NULL,
	timestamp TEXT NOT NULL,           -- 14 digits, UTC
	original  TEXT NOT NULL,           -- the URL as captured
	digest    TEXT NOT NULL,           -- base32 SHA-1 of the content, as listed
	sha1      TEXT,                    -- base32 SHA-1 of the content, as downloaded
	state     TEXT NOT NULL DEFAULT 'pending',
	dupof     TEXT,                    -- for dup: the timestamp of the done capture with the same content
	file      TEXT,                    -- for done: where it is stored, relative to destDir
	error     TEXT,
	PRIMARY KEY (urlkey, timestamp)
);
`

func openWaybackDB(dbPath string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, err
	}
	// One connection: the run is sequential, and it sidesteps SQLite's
	// locking between connections of the same process.
	db.SetMaxOpenConns(1)
	_, _ = db.Exec("PRAGMA journal_mode=WAL;")
	_, _ = db.Exec("PRAGMA busy_timeout=5000;")
	if _, err := db.Exec(waybackSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("initializing %s: %w", dbPath, err)
	}
	return db, nil
}

// wayback is one MirrorWayback run.
type wayback struct {
	db      *sql.DB
	client  *http.Client
	pacer   *pacer
	destDir string
	q       *WaybackQuery
	// truncated holds, per capture, how many bytes its last download got
	// before the connection broke off.
	truncated map[string]int64
}

// MirrorWayback mirrors the captures that source, a Wayback Machine URL,
// asks for into destDir/<host>/<path>.
//
// Only captures archived with status 200 are fetched, and each through
// the "id_" playback mode, so the files hold the bytes the site originally
// served. Of the captures of one URL, only those whose content differs from
// every capture stored before are kept: the version the URL had in its
// newest capture at the URL's plain path, and the others next to it as
// <name>@<timestamp>.<ext>, timestamp being when that content was first
// captured. Each file's mtime is the Last-Modified the site sent, or else
// the capture time.
//
// What has been fetched is kept in destDir/.wayback.db, so a later run
// fetches only captures that are new since, or that failed.
func MirrorWayback(ctx context.Context, source, destDir string, opts WaybackOptions) error {
	q, err := ParseWaybackSource(source)
	if err != nil {
		return err
	}
	db, err := openWaybackDB(filepath.Join(destDir, waybackDBName))
	if err != nil {
		return err
	}
	defer db.Close()

	transport := http.DefaultTransport
	if t, ok := transport.(*http.Transport); ok {
		t = t.Clone()
		t.ResponseHeaderTimeout = 10 * time.Minute
		// Store content as the site served it, gzip included, which is
		// also what the CDX digest is computed over.
		t.DisableCompression = true
		transport = t
	}
	w := &wayback{
		db:        db,
		client:    &http.Client{Transport: transport},
		pacer:     &pacer{name: "wayback", wait: opts.Wait, retries: opts.Retries},
		destDir:   destDir,
		q:         q,
		truncated: map[string]int64{},
	}

	retry := []any{capError}
	if opts.RetryFailed {
		retry = append(retry, capFailed)
	}
	if _, err := db.ExecContext(ctx, `UPDATE captures SET state = 'pending', error = NULL WHERE state IN (?`+strings.Repeat(", ?", len(retry)-1)+`)`, retry...); err != nil {
		return err
	}

	listed, err := w.list(ctx)
	if err != nil {
		return fmt.Errorf("listing captures of %s: %w", q.URL, err)
	}
	if err := w.assignPaths(ctx); err != nil {
		return err
	}

	var urlkeys []string
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT urlkey FROM captures WHERE state = 'pending' ORDER BY urlkey`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			rows.Close()
			return err
		}
		urlkeys = append(urlkeys, k)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	log.Printf("wayback: %s: %d captures listed, %d URLs with captures to fetch", q.URL, listed, len(urlkeys))
	for _, k := range urlkeys {
		if err := w.mirrorURL(ctx, k); err != nil {
			return err
		}
	}

	counts := map[string]int{}
	rows, err = db.QueryContext(ctx, `SELECT state, COUNT(*) FROM captures GROUP BY state`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var s string
		var n int
		if err := rows.Scan(&s, &n); err != nil {
			rows.Close()
			return err
		}
		counts[s] = n
	}
	rows.Close()
	log.Printf("wayback: done: %d versions stored, %d duplicate captures skipped, %d refused or truncated, %d failed",
		counts[capDone], counts[capDup], counts[capFailed], counts[capError])
	if counts[capError] > 0 {
		return fmt.Errorf("%d captures could not be fetched; run again to retry them", counts[capError])
	}
	return nil
}

// list asks the CDX API for every status-200 capture q matches, page by
// page, and records those not yet in the database. It returns how many
// captures were listed.
func (w *wayback) list(ctx context.Context) (int, error) {
	params := url.Values{}
	params.Set("url", w.q.URL)
	params.Set("matchType", w.q.MatchType)
	params.Set("output", "json")
	params.Set("fl", "urlkey,timestamp,original,digest")
	params.Set("filter", "statuscode:200")
	// Leaves out consecutive captures of a URL with the same content.
	params.Set("collapse", "digest")
	params.Set("showResumeKey", "true")
	params.Set("limit", fmt.Sprint(cdxPageSize))
	if w.q.From != "" {
		params.Set("from", w.q.From)
	}
	if w.q.To != "" {
		params.Set("to", w.q.To)
	}

	total := 0
	for {
		var page [][]string
		err := w.pacer.do(ctx, "CDX listing", func() error {
			resp, err := get(ctx, w.client, waybackBase+"/cdx/search/cdx?"+params.Encode())
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			page = nil
			if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
				// The Wayback Machine answers with an HTML page, status
				// 200, while it's down for maintenance.
				return &retryableError{err: fmt.Errorf("decoding CDX listing: %w", err)}
			}
			return nil
		})
		if err != nil {
			return total, err
		}
		rows, resumeKey, err := parseCDXPage(page)
		if err != nil {
			return total, err
		}
		for _, r := range rows {
			if !w.q.inScope(r.original) || isSortVariant(r.original) {
				continue
			}
			total++
			if _, err := w.db.ExecContext(ctx, `INSERT OR IGNORE INTO captures (urlkey, timestamp, original, digest) VALUES (?, ?, ?, ?)`,
				r.urlkey, r.timestamp, r.original, r.digest); err != nil {
				return total, err
			}
		}
		if resumeKey == "" {
			return total, nil
		}
		params.Set("resumeKey", resumeKey)
	}
}

// sortQueryRe matches the query of a directory listing's column-sorting
// link: Apache 1.3's "M=D", Apache 2's "C=N;O=D" (also "C=M&O=A"), and
// Caddy's "sort=name&order=asc".
var sortQueryRe = regexp.MustCompile(`^(?:[NMSD]=[AD]|C=[NMSD](?:[;&]O=[AD])?|sort=\w+&order=\w+|order=\w+&sort=\w+)$`)

// isSortVariant reports whether original is a directory listing sorted
// differently, e.g. /docs/?M=D: the same listing as /docs/ in another
// order, not worth a file of its own.
func isSortVariant(original string) bool {
	u, err := url.Parse(original)
	return err == nil && strings.HasSuffix(u.Path, "/") && sortQueryRe.MatchString(u.RawQuery)
}

type cdxRow struct {
	urlkey, timestamp, original, digest string
}

// parseCDXPage splits one page of the CDX API's JSON output into its
// captures and the key to resume from for the next page, if any. The
// output is a header row of field names, a row per capture and, if there
// are more, an empty row followed by a row holding the resume key.
func parseCDXPage(page [][]string) ([]cdxRow, string, error) {
	if len(page) == 0 {
		return nil, "", nil
	}
	col := map[string]int{}
	for i, name := range page[0] {
		col[name] = i
	}
	for _, name := range []string{"urlkey", "timestamp", "original", "digest"} {
		if _, ok := col[name]; !ok {
			return nil, "", fmt.Errorf("CDX listing has no %s field", name)
		}
	}
	var rows []cdxRow
	for i, r := range page[1:] {
		if len(r) == 0 {
			if rest := page[i+2:]; len(rest) > 0 && len(rest[0]) > 0 {
				return rows, rest[0][0], nil
			}
			break
		}
		if len(r) != len(page[0]) {
			return nil, "", fmt.Errorf("CDX listing: row %d has %d fields, want %d", i+1, len(r), len(page[0]))
		}
		row := cdxRow{
			urlkey:    r[col["urlkey"]],
			timestamp: r[col["timestamp"]],
			original:  r[col["original"]],
			digest:    strings.ToUpper(strings.TrimPrefix(r[col["digest"]], "sha1:")),
		}
		if len(row.timestamp) != 14 || strings.Trim(row.timestamp, "0123456789") != "" {
			return nil, "", fmt.Errorf("CDX listing: bad timestamp %q", row.timestamp)
		}
		rows = append(rows, row)
	}
	return rows, "", nil
}

// assignPaths picks the local path of every URL that doesn't have one yet,
// from its newest capture. A path stays the same once picked, so every
// version of a URL lands in the same place however its later captures
// spell it (http or https, with or without www. or a default port).
//
// A URL whose path is also a directory, because other URLs lie below it
// (e.g. /docs next to /docs/a.pdf), is stored as index.html in that
// directory.
func (w *wayback) assignPaths(ctx context.Context) error {
	type pending struct{ urlkey, original string }
	var todo []pending
	rows, err := w.db.QueryContext(ctx, `
		SELECT c.urlkey, c.original FROM captures c
		WHERE c.urlkey NOT IN (SELECT urlkey FROM urls)
		  AND c.timestamp = (SELECT MAX(timestamp) FROM captures WHERE urlkey = c.urlkey)`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.urlkey, &p.original); err != nil {
			rows.Close()
			return err
		}
		todo = append(todo, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(todo) == 0 {
		return nil
	}

	var all []string
	rows, err = w.db.QueryContext(ctx, `SELECT path FROM urls`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			rows.Close()
			return err
		}
		all = append(all, p)
	}
	rows.Close()

	paths := make([]string, len(todo))
	for i, t := range todo {
		p, err := waybackLocalPath(w.preferHost(t.original))
		if err != nil {
			log.Printf("wayback: %s: %v", t.original, err)
			if _, err := w.db.ExecContext(ctx, `UPDATE captures SET state = ?, error = ? WHERE urlkey = ? AND state = 'pending'`, capFailed, err.Error(), t.urlkey); err != nil {
				return err
			}
			continue
		}
		paths[i] = p
		all = append(all, p)
	}
	dirs := map[string]bool{}
	for _, p := range all {
		for d := path.Dir(p); d != "." && d != "/"; d = path.Dir(d) {
			dirs[d] = true
		}
	}
	for i, t := range todo {
		p := paths[i]
		if p == "" {
			continue
		}
		if dirs[p] {
			p += "/index.html"
		} else if fi, err := os.Stat(filepath.Join(w.destDir, filepath.FromSlash(p))); err == nil && fi.IsDir() {
			p += "/index.html"
		}
		if _, err := w.db.ExecContext(ctx, `INSERT INTO urls (urlkey, path) VALUES (?, ?)`, t.urlkey, p); err != nil {
			return err
		}
	}
	return nil
}

// preferHost respells original's host the way the query does if they're
// the same host, so captures of http://sparc.com:80/x and
// https://www.sparc.com/x both land under www.sparc.com/ when that's what
// was asked for.
func (w *wayback) preferHost(original string) string {
	u, err := url.Parse(original)
	if err != nil {
		return original
	}
	want, err := url.Parse(w.q.URL)
	if err != nil || canonicalHost(u) != canonicalHost(want) {
		return original
	}
	u.Host = want.Host
	return u.String()
}

// waybackLocalPath maps an archived URL to <host>/<path>, slash-separated
// and relative to destDir, the same layout the http method uses: a path
// ending in "/" gets index.html appended, a query string stays part of the
// file name (with any "/" in it escaped), and a default port is dropped.
func waybackLocalPath(original string) (string, error) {
	u, err := url.Parse(original)
	if err != nil {
		return "", err
	}
	host := strings.ToLower(u.Hostname())
	if p := u.Port(); p != "" && p != "80" && p != "443" {
		host += ":" + p
	}
	if host == "" || host == "." || host == ".." || strings.ContainsAny(host, `/\`) {
		return "", fmt.Errorf("unusable host %q", host)
	}
	p := u.Path
	if p == "" || strings.HasSuffix(p, "/") {
		p += "index.html"
	}
	if u.RawQuery != "" {
		p += "?" + strings.ReplaceAll(u.RawQuery, "/", "%2F")
	}
	// Cleaning a rooted path drops any ".." that would climb above it.
	p = path.Clean("/" + p)
	if strings.HasSuffix(p, waybackTmpSuffix) {
		return "", fmt.Errorf("path %q collides with temp file naming", u.Path)
	}
	return host + p, nil
}

// versionPath is where the version of the URL stored at p that was first
// captured at timestamp ts goes when it isn't the newest one:
// "docs/spec.pdf" becomes "docs/spec@20030307052459.pdf", keeping the
// extension so it still opens with the right application.
func versionPath(p, ts string) string {
	dir, base := path.Split(p)
	name, query, _ := strings.Cut(base, "?")
	if query != "" {
		query = "?" + query
	}
	ext := path.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	if stem == "" {
		stem, ext = ext, ""
	}
	return dir + stem + "@" + ts + ext + query
}

// capture is one row of the captures table.
type capture struct {
	timestamp, original, digest, sha1, state, dupof, file string
}

// mirrorURL fetches the pending captures of one URL, keeps those whose
// content is new, and moves the newest version to the URL's plain path.
func (w *wayback) mirrorURL(ctx context.Context, urlkey string) error {
	var base string
	if err := w.db.QueryRowContext(ctx, `SELECT path FROM urls WHERE urlkey = ?`, urlkey).Scan(&base); err != nil {
		return fmt.Errorf("%s: %w", urlkey, err)
	}
	caps, err := w.captures(ctx, urlkey)
	if err != nil {
		return err
	}

	// The content already stored, by digest, and which capture has it.
	have := map[string]string{}
	for _, c := range caps {
		if c.state == capDone {
			have[c.digest] = c.timestamp
			if c.sha1 != "" {
				have[c.sha1] = c.timestamp
			}
		}
	}

	for i := range caps {
		c := &caps[i]
		if c.state != capPending {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if ts, ok := have[c.digest]; ok {
			c.state, c.dupof = capDup, ts
			if err := w.setDup(ctx, urlkey, c); err != nil {
				return err
			}
			continue
		}

		rel := versionPath(base, c.timestamp)
		log.Printf("wayback: fetching %s @ %s", c.original, c.timestamp)
		var sum string
		err := w.pacer.do(ctx, c.original+" @ "+c.timestamp, func() (err error) {
			sum, err = w.download(ctx, c, filepath.Join(w.destDir, filepath.FromSlash(rel)))
			return err
		})
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			state := capError
			var se *statusError
			var re *retryableError
			var te *truncatedError
			if errors.As(err, &se) && !errors.As(err, &re) || errors.As(err, &te) {
				state = capFailed
			}
			log.Printf("wayback: %s @ %s: %v", c.original, c.timestamp, err)
			c.state = state
			if _, err := w.db.ExecContext(ctx, `UPDATE captures SET state = ?, error = ? WHERE urlkey = ? AND timestamp = ?`, state, err.Error(), urlkey, c.timestamp); err != nil {
				return err
			}
			continue
		}

		if ts, ok := have[sum]; ok {
			// Listed with a digest of its own, but the same bytes as a
			// version already stored.
			if err := os.Remove(filepath.Join(w.destDir, filepath.FromSlash(rel))); err != nil {
				return err
			}
			c.state, c.dupof, c.sha1 = capDup, ts, sum
			if err := w.setDup(ctx, urlkey, c); err != nil {
				return err
			}
			continue
		}
		c.state, c.sha1, c.file = capDone, sum, rel
		have[c.digest], have[sum] = c.timestamp, c.timestamp
		if _, err := w.db.ExecContext(ctx, `UPDATE captures SET state = ?, sha1 = ?, file = ?, error = NULL WHERE urlkey = ? AND timestamp = ?`,
			capDone, sum, rel, urlkey, c.timestamp); err != nil {
			return err
		}
	}
	return w.arrange(ctx, urlkey, base, caps)
}

func (w *wayback) setDup(ctx context.Context, urlkey string, c *capture) error {
	_, err := w.db.ExecContext(ctx, `UPDATE captures SET state = ?, dupof = ?, sha1 = NULLIF(?, ''), error = NULL WHERE urlkey = ? AND timestamp = ?`,
		capDup, c.dupof, c.sha1, urlkey, c.timestamp)
	return err
}

// captures returns every capture of urlkey, oldest first.
func (w *wayback) captures(ctx context.Context, urlkey string) ([]capture, error) {
	rows, err := w.db.QueryContext(ctx, `
		SELECT timestamp, original, digest, IFNULL(sha1, ''), state, IFNULL(dupof, ''), IFNULL(file, '')
		FROM captures WHERE urlkey = ? ORDER BY timestamp`, urlkey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var caps []capture
	for rows.Next() {
		var c capture
		if err := rows.Scan(&c.timestamp, &c.original, &c.digest, &c.sha1, &c.state, &c.dupof, &c.file); err != nil {
			return nil, err
		}
		caps = append(caps, c)
	}
	return caps, rows.Err()
}

// arrange puts the version of the URL's newest capture at the URL's plain
// path base, and every other stored version at its versionPath.
func (w *wayback) arrange(ctx context.Context, urlkey, base string, caps []capture) error {
	newest := ""
	for _, c := range caps {
		switch c.state {
		case capDone:
			newest = c.timestamp
		case capDup:
			newest = c.dupof
		}
	}
	if newest == "" {
		return nil
	}
	want := func(c capture) string {
		if c.timestamp == newest {
			return base
		}
		return versionPath(base, c.timestamp)
	}
	// Versions move out of base before the newest one moves in. Every
	// other target name is unique to its capture, so nothing is
	// overwritten.
	var last *capture
	for i := range caps {
		c := &caps[i]
		if c.state != capDone || c.file == want(*c) {
			continue
		}
		if want(*c) == base {
			last = c
			continue
		}
		if err := w.move(ctx, urlkey, c, want(*c)); err != nil {
			return err
		}
	}
	if last != nil {
		return w.move(ctx, urlkey, last, base)
	}
	return nil
}

// move renames the file of capture c to rel and records that. If an
// earlier run was interrupted after renaming but before recording it, the
// file is already at rel, and only the record is updated.
func (w *wayback) move(ctx context.Context, urlkey string, c *capture, rel string) error {
	from := filepath.Join(w.destDir, filepath.FromSlash(c.file))
	to := filepath.Join(w.destDir, filepath.FromSlash(rel))
	if fi, err := os.Stat(to); err == nil && fi.IsDir() {
		return fmt.Errorf("%s: is a directory, cannot store %s there", to, c.original)
	}
	if err := os.Rename(from, to); err != nil {
		if _, serr := os.Stat(from); !os.IsNotExist(serr) {
			return err
		}
		if _, serr := os.Stat(to); serr != nil {
			return err
		}
	}
	c.file = rel
	_, err := w.db.ExecContext(ctx, `UPDATE captures SET file = ? WHERE urlkey = ? AND timestamp = ?`, rel, urlkey, c.timestamp)
	return err
}

// idleReader pushes back the idle timer every time data arrives.
type idleReader struct {
	r     io.Reader
	timer *time.Timer
}

func (r idleReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 {
		r.timer.Reset(waybackIdleTimeout)
	}
	return n, err
}

// truncatedError is a capture whose playback breaks off at the same point
// every time, because the archived copy is incomplete.
type truncatedError struct{ got, want int64 }

func (e *truncatedError) Error() string {
	if e.want > 0 {
		return fmt.Sprintf("capture is truncated in the archive: playback stops at %d of %d bytes", e.got, e.want)
	}
	return fmt.Sprintf("capture is truncated in the archive: playback stops at %d bytes", e.got)
}

// waybackDigest is the CDX API's digest of content: its SHA-1, base32.
func waybackDigest(sum []byte) string {
	return base32.StdEncoding.EncodeToString(sum)
}

// download fetches capture c's original bytes into finalPath and returns
// their digest. A digest different from the listed one is only logged: the
// Wayback Machine's playback doesn't always serve byte for byte what its
// index describes, and the content is still what was archived.
func (w *wayback) download(ctx context.Context, c *capture, finalPath string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(finalPath), 0o755); err != nil {
		return "", err
	}
	// Cancel the request if it goes quiet: a stalled transfer otherwise
	// blocks forever.
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	idle := time.AfterFunc(waybackIdleTimeout, cancel)
	defer idle.Stop()
	resp, err := get(reqCtx, w.client, waybackBase+"/web/"+c.timestamp+"id_/"+c.original)
	if err != nil {
		if ctx.Err() == nil && reqCtx.Err() != nil {
			return "", &retryableError{err: fmt.Errorf("no response for %v", waybackIdleTimeout)}
		}
		return "", err
	}
	defer resp.Body.Close()
	if resp.Header.Get("Memento-Datetime") == "" {
		// Not a playback of an archived capture, e.g. the maintenance
		// page the Wayback Machine serves while it's down.
		return "", &retryableError{err: errors.New("response is not an archived capture (no Memento-Datetime)")}
	}

	tmpPath := finalPath + waybackTmpSuffix
	out, err := os.Create(tmpPath)
	if err != nil {
		return "", err
	}
	h := sha1.New()
	n, copyErr := io.Copy(io.MultiWriter(out, h), idleReader{resp.Body, idle})
	closeErr := out.Close()
	if copyErr != nil {
		os.Remove(tmpPath)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if reqCtx.Err() != nil {
			return "", &retryableError{err: fmt.Errorf("no data for %v after %d bytes", waybackIdleTimeout, n)}
		}
		// Some captures are cut short in the archive itself, and their
		// playback breaks off at the same byte every time. Twice is
		// enough to tell that from a flaky connection.
		key := c.timestamp + " " + c.original
		if prev, ok := w.truncated[key]; ok && prev == n {
			return "", &truncatedError{got: n, want: resp.ContentLength}
		}
		w.truncated[key] = n
		return "", &retryableError{err: copyErr}
	}
	if closeErr != nil {
		os.Remove(tmpPath)
		return "", closeErr
	}
	sum := waybackDigest(h.Sum(nil))
	if sum != c.digest {
		log.Printf("wayback: %s @ %s: content digest %s differs from the listed %s", c.original, c.timestamp, sum, c.digest)
	}

	mtime, _ := time.Parse("20060102150405", c.timestamp)
	if lm, err := http.ParseTime(resp.Header.Get("X-Archive-Orig-Last-Modified")); err == nil && !lm.After(mtime) && lm.Year() > 1970 {
		mtime = lm
	}
	if err := os.Chtimes(tmpPath, mtime, mtime); err != nil {
		os.Remove(tmpPath)
		return "", err
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		os.Remove(tmpPath)
		return "", err
	}
	return sum, nil
}
