package archiveorg

import (
	"context"
	"crypto/sha1"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestParseWaybackSource(t *testing.T) {
	cases := []struct {
		source  string
		want    WaybackQuery
		wantErr bool
	}{
		{"https://web.archive.org/web/*/https://www.sparc.com/standards/*",
			WaybackQuery{URL: "https://www.sparc.com/standards/", MatchType: "prefix"}, false},
		{"https://web.archive.org/web/*/https://www.sparc.com/standards/v8.pdf",
			WaybackQuery{URL: "https://www.sparc.com/standards/v8.pdf", MatchType: "exact"}, false},
		{"https://web.archive.org/web/2003*/www.sparc.com/*",
			WaybackQuery{URL: "http://www.sparc.com/", MatchType: "prefix", From: "2003", To: "2003"}, false},
		{"http://web.archive.org/web/2003-2005/http://www.sparc.com/",
			WaybackQuery{URL: "http://www.sparc.com/", MatchType: "exact", From: "2003", To: "2005"}, false},
		{"https://web.archive.org/web/20030101000000id_/http://www.sparc.com/",
			WaybackQuery{URL: "http://www.sparc.com/", MatchType: "exact", From: "20030101000000", To: "20030101000000"}, false},
		{"https://web.archive.org/web/https://www.sparc.com/x",
			WaybackQuery{URL: "https://www.sparc.com/x", MatchType: "exact"}, false},
		{"https://web.archive.org/web/*/*.sparc.com",
			WaybackQuery{URL: "http://sparc.com", MatchType: "domain"}, false},
		{"https://web.archive.org/web/yesterday/http://www.sparc.com/", WaybackQuery{}, true},
		{"https://www.sparc.com/standards/", WaybackQuery{}, true},
		{"https://archive.org/details/some-item", WaybackQuery{}, true},
	}
	for _, c := range cases {
		t.Run(c.source, func(t *testing.T) {
			got, err := ParseWaybackSource(c.source)
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, c.wantErr)
			}
			if !c.wantErr && *got != c.want {
				t.Errorf("got %+v, want %+v", *got, c.want)
			}
		})
	}
}

func TestWaybackMatch(t *testing.T) {
	m := waybackURLRe.MatchString
	if !m("https://web.archive.org/web/*/https://www.sparc.com/standards/*") {
		t.Error("Wayback URL not matched")
	}
	if m("https://archive.org/details/some-item") || m("https://www.sparc.com/") {
		t.Error("non-Wayback URL matched")
	}
}

func TestWaybackInScope(t *testing.T) {
	q := &WaybackQuery{URL: "https://www.sparc.com/standards/", MatchType: "prefix"}
	for orig, want := range map[string]bool{
		"http://www.sparc.com:80/standards/":       true,
		"http://sparc.com/standards/V8.pdf":        true,
		"https://WWW.sparc.com/standards/a/b.html": true,
		"http://www.sparc.com/standards":           true,
		"http://www.sparc.com/standards.html":      false,
		"http://www.sparc.com/standards-old/x":     false,
		"http://other.com/standards/x":             false,
		"http://www.sparc.com:8080/standards/x":    false,
	} {
		if got := q.inScope(orig); got != want {
			t.Errorf("inScope(%q) = %v, want %v", orig, got, want)
		}
	}
}

func TestIsSortVariant(t *testing.T) {
	for orig, want := range map[string]bool{
		"http://www.sparc.com:80/standards/GIF/?M=D":          true,
		"http://www.sparc.com/standards/images/?N=A":          true,
		"http://www.sparc.com/standards/?C=N;O=D":             true,
		"http://www.sparc.com/standards/?C=M&O=A":             true,
		"http://www.sparc.com/standards/?C=S":                 true,
		"http://www.sparc.com/standards/?sort=name&order=asc": true,
		"http://www.sparc.com/standards/":                     false,
		"http://www.sparc.com/standards/page.php?N=A":         false,
		"http://www.sparc.com/standards/?id=3":                false,
	} {
		if got := isSortVariant(orig); got != want {
			t.Errorf("isSortVariant(%q) = %v, want %v", orig, got, want)
		}
	}
}

func TestWaybackLocalPath(t *testing.T) {
	for orig, want := range map[string]string{
		"http://www.sparc.com:80/standards/":     "www.sparc.com/standards/index.html",
		"https://WWW.Sparc.com/standards/V8.pdf": "www.sparc.com/standards/V8.pdf",
		"http://www.sparc.com:8080/a":            "www.sparc.com:8080/a",
		"http://www.sparc.com/x.php?a=1/2":       "www.sparc.com/x.php?a=1%2F2",
		"http://www.sparc.com/../../etc/passwd":  "www.sparc.com/etc/passwd",
		"http://www.sparc.com":                   "www.sparc.com/index.html",
	} {
		got, err := waybackLocalPath(orig)
		if err != nil || got != want {
			t.Errorf("waybackLocalPath(%q) = %q, %v; want %q", orig, got, err, want)
		}
	}
}

func TestVersionPath(t *testing.T) {
	for in, want := range map[string]string{
		"h/docs/spec.pdf":   "h/docs/spec@20030307052459.pdf",
		"h/docs/index.html": "h/docs/index@20030307052459.html",
		"h/README":          "h/README@20030307052459",
		"h/.htaccess":       "h/.htaccess@20030307052459",
		"h/page.php?id=3.5": "h/page@20030307052459.php?id=3.5",
		"h/archive.tar.gz":  "h/archive.tar@20030307052459.gz",
	} {
		if got := versionPath(in, "20030307052459"); got != want {
			t.Errorf("versionPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseCDXPage(t *testing.T) {
	page := [][]string{
		{"urlkey", "timestamp", "original", "digest"},
		{"com,x)/a", "20010101000000", "http://x.com/a", "sha1:abc"},
		{},
		{"RESUME"},
	}
	rows, key, err := parseCDXPage(page)
	if err != nil {
		t.Fatal(err)
	}
	if key != "RESUME" || len(rows) != 1 || rows[0].digest != "ABC" || rows[0].original != "http://x.com/a" {
		t.Errorf("got %+v, %q", rows, key)
	}
	if rows, key, err := parseCDXPage(nil); err != nil || rows != nil || key != "" {
		t.Errorf("empty listing: got %v, %q, %v", rows, key, err)
	}
	if _, _, err := parseCDXPage([][]string{{"urlkey", "timestamp", "original", "digest"}, {"k", "2001", "u", "d"}}); err == nil {
		t.Error("short timestamp accepted")
	}
}

// ---- end to end ----

func digestOf(body string) string {
	s := sha1.Sum([]byte(body))
	return waybackDigest(s[:])
}

type fakeCapture struct {
	urlkey, ts, original, body string
	digest                     string // listed digest; digestOf(body) if empty
	status                     int    // playback status; 200 if 0
	lastModified               string
	truncated                  bool // declare more bytes than the body has, as for a capture cut short in the archive
	stalls                     int  // playbacks that stop sending halfway through before one that works
}

// fakeWayback stands in for the Wayback Machine's CDX API and id_
// playback.
type fakeWayback struct {
	mu        sync.Mutex
	captures  []fakeCapture
	playback  []string       // timestamp + original of every playback request
	noMemento map[string]int // playbacks to answer without Memento-Datetime first
}

func (f *fakeWayback) add(c fakeCapture) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.captures = append(f.captures, c)
	sort.SliceStable(f.captures, func(i, j int) bool {
		a, b := f.captures[i], f.captures[j]
		if a.urlkey != b.urlkey {
			return a.urlkey < b.urlkey
		}
		return a.ts < b.ts
	})
}

func (f *fakeWayback) playbacks() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.playback...)
}

func (f *fakeWayback) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == "/cdx/search/cdx":
		q := r.URL.Query()
		if q.Get("filter") != "statuscode:200" || q.Get("output") != "json" {
			http.Error(w, "unexpected query", http.StatusBadRequest)
			return
		}
		start, _ := strconv.Atoi(q.Get("resumeKey"))
		limit, _ := strconv.Atoi(q.Get("limit"))
		out := [][]string{{"urlkey", "timestamp", "original", "digest"}}
		i := start
		for ; i < len(f.captures) && i < start+limit; i++ {
			c := f.captures[i]
			d := c.digest
			if d == "" {
				d = digestOf(c.body)
			}
			out = append(out, []string{c.urlkey, c.ts, c.original, d})
		}
		if i < len(f.captures) {
			out = append(out, []string{}, []string{strconv.Itoa(i)})
		}
		json.NewEncoder(w).Encode(out)
	case strings.HasPrefix(r.RequestURI, "/web/"):
		rest := strings.TrimPrefix(r.RequestURI, "/web/")
		ts, orig, ok := strings.Cut(rest, "id_/")
		if !ok {
			http.NotFound(w, r)
			return
		}
		f.playback = append(f.playback, ts+" "+orig)
		if f.noMemento[ts+" "+orig] > 0 {
			f.noMemento[ts+" "+orig]--
			w.Write([]byte("<html>Temporarily Offline</html>"))
			return
		}
		for _, c := range f.captures {
			if c.ts == ts && c.original == orig {
				if c.status != 0 && c.status != http.StatusOK {
					w.WriteHeader(c.status)
					return
				}
				w.Header().Set("Memento-Datetime", "whenever")
				if c.lastModified != "" {
					w.Header().Set("X-Archive-Orig-Last-Modified", c.lastModified)
				}
				if c.truncated {
					w.Header().Set("Content-Length", strconv.Itoa(len(c.body)+100))
				}
				if c.stalls > 0 {
					for i := range f.captures {
						if f.captures[i].ts == ts && f.captures[i].original == orig {
							f.captures[i].stalls--
						}
					}
					w.Write([]byte(c.body[:len(c.body)/2]))
					w.(http.Flusher).Flush()
					f.mu.Unlock()
					time.Sleep(300 * time.Millisecond)
					f.mu.Lock()
					return
				}
				w.Write([]byte(c.body))
				return
			}
		}
		http.NotFound(w, r)
	default:
		http.NotFound(w, r)
	}
}

func newFakeWayback(t *testing.T) *fakeWayback {
	t.Helper()
	f := &fakeWayback{noMemento: map[string]int{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	orig, origPage := waybackBase, cdxPageSize
	waybackBase, cdxPageSize = srv.URL, 2
	t.Cleanup(func() { waybackBase, cdxPageSize = orig, origPage })
	fastRetries(t)
	idle := waybackIdleTimeout
	waybackIdleTimeout = 50 * time.Millisecond
	t.Cleanup(func() { waybackIdleTimeout = idle })
	return f
}

// tree returns every file under dir (but the database), relative and
// slash-separated, with its content.
func tree(t *testing.T, dir string) map[string]string {
	t.Helper()
	got := map[string]string{}
	err := filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if strings.HasPrefix(rel, waybackDBName) {
			return nil
		}
		b, err := os.ReadFile(p)
		got[filepath.ToSlash(rel)] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

const sparcSource = "https://web.archive.org/web/*/https://www.sparc.com/standards/*"

func TestMirrorWaybackEndToEnd(t *testing.T) {
	f := newFakeWayback(t)
	const k = "com,sparc)/standards"
	// The index page: A, then B, then A again.
	f.add(fakeCapture{urlkey: k, ts: "20010101000000", original: "http://www.sparc.com:80/standards/", body: "A"})
	f.add(fakeCapture{urlkey: k, ts: "20020101000000", original: "http://www.sparc.com:80/standards/", body: "B"})
	f.add(fakeCapture{urlkey: k, ts: "20030101000000", original: "https://sparc.com/standards/", body: "A"})
	// A PDF captured twice with the same content, the second time listed
	// with a different digest.
	f.add(fakeCapture{urlkey: k + "/v8.pdf", ts: "20010101000000", original: "http://www.sparc.com/standards/V8.pdf", body: "pdf",
		lastModified: "Tue, 31 Aug 1999 22:10:23 GMT"})
	f.add(fakeCapture{urlkey: k + "/v8.pdf", ts: "20050101000000", original: "https://www.sparc.com/standards/V8.pdf", body: "pdf", digest: "OTHER"})
	// A page that is also a directory.
	f.add(fakeCapture{urlkey: k + "/sub", ts: "20010101000000", original: "http://www.sparc.com/standards/sub", body: "sub"})
	f.add(fakeCapture{urlkey: k + "/sub/x.txt", ts: "20010101000000", original: "http://www.sparc.com/standards/sub/x.txt", body: "x"})
	// A capture the Wayback Machine refuses to play back.
	f.add(fakeCapture{urlkey: k + "/gone.html", ts: "20010101000000", original: "http://www.sparc.com/standards/gone.html", body: "-", status: 403})
	// A directory listing sorted differently is left out.
	f.add(fakeCapture{urlkey: k + "/sub?m=d", ts: "20010101000000", original: "http://www.sparc.com/standards/sub/?M=D", body: "sorted"})
	// Out of scope: the CDX prefix match also lists siblings.
	f.add(fakeCapture{urlkey: k + ".html", ts: "20010101000000", original: "http://www.sparc.com/standards.html", body: "sibling"})

	dest := t.TempDir()
	if err := MirrorWayback(context.Background(), sparcSource, dest, WaybackOptions{Retries: 2}); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"www.sparc.com/standards/index.html":                "A",
		"www.sparc.com/standards/index@20020101000000.html": "B",
		"www.sparc.com/standards/V8.pdf":                    "pdf",
		"www.sparc.com/standards/sub/index.html":            "sub",
		"www.sparc.com/standards/sub/x.txt":                 "x",
	}
	if got := tree(t, dest); !reflect.DeepEqual(got, want) {
		t.Errorf("files:\n got %v\nwant %v", got, want)
	}

	fi, err := os.Stat(filepath.Join(dest, "www.sparc.com/standards/V8.pdf"))
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(1999, 8, 31, 22, 10, 23, 0, time.UTC); !fi.ModTime().Equal(want) {
		t.Errorf("V8.pdf mtime = %v, want Last-Modified %v", fi.ModTime(), want)
	}
	fi, err = os.Stat(filepath.Join(dest, "www.sparc.com/standards/index@20020101000000.html"))
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2002, 1, 1, 0, 0, 0, 0, time.UTC); !fi.ModTime().Equal(want) {
		t.Errorf("index@ mtime = %v, want capture time %v", fi.ModTime(), want)
	}

	// The second A of the index page is known from its digest and never
	// fetched.
	for _, p := range f.playbacks() {
		if strings.HasPrefix(p, "20030101000000 ") {
			t.Errorf("duplicate capture fetched: %s", p)
		}
	}

	// A later run fetches only what's new. The index page changes back
	// to B, so B moves to the plain name and A next to it.
	before := len(f.playbacks())
	f.add(fakeCapture{urlkey: k, ts: "20060101000000", original: "https://www.sparc.com/standards/", body: "B"})
	f.add(fakeCapture{urlkey: k, ts: "20070101000000", original: "https://www.sparc.com/standards/", body: "C"})
	f.add(fakeCapture{urlkey: k, ts: "20080101000000", original: "https://www.sparc.com/standards/", body: "B"})
	if err := MirrorWayback(context.Background(), sparcSource, dest, WaybackOptions{Retries: 2}); err != nil {
		t.Fatal(err)
	}
	if got := f.playbacks()[before:]; !reflect.DeepEqual(got, []string{"20070101000000 https://www.sparc.com/standards/"}) {
		t.Errorf("second run fetched %v, want only the new content C", got)
	}
	want["www.sparc.com/standards/index.html"] = "B"
	delete(want, "www.sparc.com/standards/index@20020101000000.html")
	want["www.sparc.com/standards/index@20010101000000.html"] = "A"
	want["www.sparc.com/standards/index@20070101000000.html"] = "C"
	if got := tree(t, dest); !reflect.DeepEqual(got, want) {
		t.Errorf("files after second run:\n got %v\nwant %v", got, want)
	}

	// The refused capture is only tried again when asked to.
	before = len(f.playbacks())
	if err := MirrorWayback(context.Background(), sparcSource, dest, WaybackOptions{Retries: 2}); err != nil {
		t.Fatal(err)
	}
	if got := f.playbacks()[before:]; len(got) != 0 {
		t.Errorf("third run fetched %v, want nothing", got)
	}
	if err := MirrorWayback(context.Background(), sparcSource, dest, WaybackOptions{Retries: 2, RetryFailed: true}); err != nil {
		t.Fatal(err)
	}
	if got := f.playbacks()[before:]; !reflect.DeepEqual(got, []string{"20010101000000 http://www.sparc.com/standards/gone.html"}) {
		t.Errorf("-retry-failed run fetched %v, want the refused capture", got)
	}
}

func TestMirrorWaybackRetriesMaintenancePage(t *testing.T) {
	f := newFakeWayback(t)
	const orig = "http://www.sparc.com/standards/a.txt"
	f.add(fakeCapture{urlkey: "com,sparc)/standards/a.txt", ts: "20010101000000", original: orig, body: "real"})
	f.noMemento["20010101000000 "+orig] = 1

	dest := t.TempDir()
	if err := MirrorWayback(context.Background(), sparcSource, dest, WaybackOptions{Retries: 2}); err != nil {
		t.Fatal(err)
	}
	if got := tree(t, dest); got["www.sparc.com/standards/a.txt"] != "real" {
		t.Errorf("files = %v, want the real content after a retry", got)
	}
}

func TestMirrorWaybackFailsAfterRetriesAndResumes(t *testing.T) {
	f := newFakeWayback(t)
	const orig = "http://www.sparc.com/standards/a.txt"
	f.add(fakeCapture{urlkey: "com,sparc)/standards/a.txt", ts: "20010101000000", original: orig, body: "real"})
	f.noMemento["20010101000000 "+orig] = 10

	dest := t.TempDir()
	if err := MirrorWayback(context.Background(), sparcSource, dest, WaybackOptions{Retries: 1}); err == nil {
		t.Fatal("want an error when a capture keeps failing")
	}
	if got := tree(t, dest); len(got) != 0 {
		t.Errorf("files = %v, want none", got)
	}
	f.noMemento["20010101000000 "+orig] = 0
	if err := MirrorWayback(context.Background(), sparcSource, dest, WaybackOptions{Retries: 1}); err != nil {
		t.Fatal(err)
	}
	if got := tree(t, dest); got["www.sparc.com/standards/a.txt"] != "real" {
		t.Errorf("files = %v, want the capture fetched on the next run", got)
	}
}

func TestMirrorWaybackRetriesStalledDownload(t *testing.T) {
	f := newFakeWayback(t)
	f.add(fakeCapture{urlkey: "com,sparc)/standards/a.txt", ts: "20010101000000", original: "http://www.sparc.com/standards/a.txt",
		body: "the whole file", stalls: 1})

	dest := t.TempDir()
	if err := MirrorWayback(context.Background(), sparcSource, dest, WaybackOptions{Retries: 2}); err != nil {
		t.Fatal(err)
	}
	if got := tree(t, dest); got["www.sparc.com/standards/a.txt"] != "the whole file" {
		t.Errorf("files = %v, want the whole file after the stalled attempt", got)
	}
	if n := len(f.playbacks()); n != 2 {
		t.Errorf("%d playback requests, want 2", n)
	}
}

func TestMirrorWaybackGivesUpOnTruncatedCapture(t *testing.T) {
	f := newFakeWayback(t)
	f.add(fakeCapture{urlkey: "com,sparc)/standards/a.pdf", ts: "20010101000000", original: "http://www.sparc.com/standards/a.pdf",
		body: "cut short", truncated: true})
	f.add(fakeCapture{urlkey: "com,sparc)/standards/a.pdf", ts: "20020101000000", original: "http://www.sparc.com/standards/a.pdf",
		body: "complete"})

	dest := t.TempDir()
	// Plenty of retries, but the second identical truncation ends them,
	// and it doesn't fail the run.
	if err := MirrorWayback(context.Background(), sparcSource, dest, WaybackOptions{Retries: 8}); err != nil {
		t.Fatal(err)
	}
	if got := tree(t, dest); !reflect.DeepEqual(got, map[string]string{"www.sparc.com/standards/a.pdf": "complete"}) {
		t.Errorf("files = %v, want only the complete capture", got)
	}
	if n := len(f.playbacks()); n != 3 {
		t.Errorf("%d playback requests, want 2 for the truncated capture and 1 for the complete one", n)
	}

	// A later run doesn't try the truncated capture again.
	before := len(f.playbacks())
	if err := MirrorWayback(context.Background(), sparcSource, dest, WaybackOptions{Retries: 8}); err != nil {
		t.Fatal(err)
	}
	if got := f.playbacks()[before:]; len(got) != 0 {
		t.Errorf("second run fetched %v, want nothing", got)
	}
}
