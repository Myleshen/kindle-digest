package main

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"image"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/html"
)

// imageFlightServer serves distinct PNGs per path and records the peak number
// of requests in flight.
func imageFlightServer(t *testing.T, delay time.Duration) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var inFlight, peak atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			old := peak.Load()
			if cur <= old || peak.CompareAndSwap(old, cur) {
				break
			}
		}
		time.Sleep(delay)
		var n, k int
		if _, err := fmt.Sscanf(strings.TrimPrefix(r.URL.Path, "/"), "e%di%d.png", &n, &k); err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(makeTestPNG(40+10*n, 20+5*k, false))
	}))
	t.Cleanup(srv.Close)
	return srv, &peak
}

func TestPrepareAllDownloadsImagesConcurrentlyInOrder(t *testing.T) {
	srv, peak := imageFlightServer(t, 25*time.Millisecond)
	const articles = 6
	var entries []apiEntry
	for n := 0; n < articles; n++ {
		var b strings.Builder
		fmt.Fprintf(&b, "<p>article %d</p>", n)
		for k := 1; k <= 3; k++ {
			fmt.Fprintf(&b, `<img src="%s/e%di%d.png">`, srv.URL, n, k)
		}
		entries = append(entries, apiEntry{
			ID: int64(n + 1), FeedID: 1, Title: fmt.Sprintf("article %d", n),
			Content: b.String(), PublishedAt: time.Now(),
		})
	}
	feeds := map[int64]apiFeed{1: {ID: 1, Title: "Feed"}}

	prepared, err := prepareAll(context.Background(), entries, feeds, defaultMaxPartBytes,
		newImageDownloader(), nil, &logger{buf: io.Discard})
	if err != nil {
		t.Fatalf("prepareAll: %v", err)
	}
	if len(prepared) != articles {
		t.Fatalf("prepared = %d, want %d", len(prepared), articles)
	}
	if got := peak.Load(); got <= 1 || got > maxConcurrentImages {
		t.Errorf("peak in-flight image requests = %d, want 2..%d", got, maxConcurrentImages)
	}
	for n, e := range prepared {
		if len(e.images) != 3 {
			t.Fatalf("article %d images = %d, want 3", n, len(e.images))
		}
		for k, img := range e.images {
			wantName := fmt.Sprintf("e%d-i%d.jpg", n+1, k+1)
			if img.Filename != wantName {
				t.Errorf("article %d image %d filename = %q, want %q", n, k, img.Filename, wantName)
			}
			decoded, _, err := image.Decode(bytes.NewReader(img.Data))
			if err != nil {
				t.Fatalf("article %d image %d decode: %v", n, k, err)
			}
			if got, want := decoded.Bounds().Dx(), 40+10*n; got != want {
				t.Errorf("article %d image %d width = %d, want %d (bytes landed in the wrong article)", n, k, got, want)
			}
		}
	}
}

func TestPrepareAllSkipsFailedImage(t *testing.T) {
	ok := atomic.Int64{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "bad.png") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		ok.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(makeTestPNG(60, 30, false))
	}))
	defer srv.Close()

	entry := apiEntry{
		ID: 1, FeedID: 1, Title: "partial", PublishedAt: time.Now(),
		Content: `<p>body</p><img src="` + srv.URL + `/a.png">` +
			`<img src="` + srv.URL + `/bad.png"><img src="` + srv.URL + `/c.png">`,
	}
	prepared, err := prepareAll(context.Background(), []apiEntry{entry},
		map[int64]apiFeed{1: {ID: 1, Title: "Feed"}}, defaultMaxPartBytes,
		newImageDownloader(), nil, &logger{buf: io.Discard})
	if err != nil {
		t.Fatalf("prepareAll: %v", err)
	}
	if len(prepared) != 1 {
		t.Fatalf("prepared = %d, want 1 (a failed image must not drop the article)", len(prepared))
	}
	e := prepared[0]
	if len(e.images) != 2 || e.images[0].Filename != "e1-i1.jpg" || e.images[1].Filename != "e1-i3.jpg" {
		t.Errorf("images = %+v, want e1-i1.jpg and e1-i3.jpg", e.images)
	}
	if got := strings.Count(e.HTML(), "[image unavailable]"); got != 1 {
		t.Errorf("unavailable placeholders = %d, want 1", got)
	}
	if ok.Load() != 2 {
		t.Errorf("successful image downloads = %d, want 2", ok.Load())
	}
}

func TestPrepareEntrySanitizesAndRewritesImages(t *testing.T) {
	var gotUA, gotReferer string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/img.png" {
			http.NotFound(w, r)
			return
		}
		gotUA = r.Header.Get("User-Agent")
		gotReferer = r.Header.Get("Referer")
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(makeTestPNG(40, 20, true))
	}))
	defer srv.Close()

	content := `<div>
		<script>alert("xss")</script>
		<style>body{display:none}</style>
		<iframe src="https://evil.example"></iframe>
		<form><input name="q"></form>
		<nav>navigation</nav>
		<button>click</button>
		<svg><circle r="1"></circle></svg>
		<ins>inserted</ins>
		<p>hello <em>world</em></p>
		<img src="data:image/png;base64,AAAA">
		<img src="/relative.png">
		<img src="` + srv.URL + `/img.png">
	</div>`

	entry := apiEntry{
		ID:          9,
		FeedID:      42,
		Title:       "Sanitize me",
		URL:         "https://example.org/post",
		Author:      "Alice",
		Content:     content,
		PublishedAt: time.Date(2026, 11, 26, 20, 0, 0, 0, time.UTC),
	}
	feed := apiFeed{ID: 42, Title: "Example Feed", SiteURL: "https://example.org/feed"}

	e, err := prepareEntry(context.Background(), 0, entry, feed, defaultMaxPartBytes, newImageDownloader())
	if err != nil {
		t.Fatalf("prepareEntry: %v", err)
	}

	body := e.HTML()
	for _, banned := range []string{"<script", "alert(", "<iframe", "<nav", "<button", "<svg", "<ins", "<form", "data:image"} {
		if strings.Contains(body, banned) {
			t.Errorf("output still contains %q:\n%s", banned, body)
		}
	}
	if !strings.Contains(body, "hello") || !strings.Contains(body, "<em>world</em>") {
		t.Errorf("sanitizer dropped wanted markup:\n%s", body)
	}
	if got := strings.Count(body, "[image unavailable]"); got != 1 {
		t.Errorf("unavailable placeholders = %d, want 1:\n%s", got, body)
	}
	if len(e.images) != 1 {
		t.Fatalf("images = %d, want 1", len(e.images))
	}
	if e.images[0].Filename != "e1-i3.jpg" {
		t.Errorf("image filename = %q, want e1-i3.jpg", e.images[0].Filename)
	}
	if !strings.Contains(body, `src="../images/e1-i3.jpg"`) {
		t.Errorf("image src not rewritten:\n%s", body)
	}

	if gotReferer != "https://example.org" {
		t.Errorf("Referer = %q, want https://example.org", gotReferer)
	}
	if !strings.Contains(gotUA, "Chrome/") {
		t.Errorf("User-Agent = %q, want a Chrome UA", gotUA)
	}

	// The alpha PNG must have been flattened onto white and encoded as JPEG.
	if _, format, err := image.Decode(bytes.NewReader(e.images[0].Data)); err != nil {
		t.Fatalf("decoding processed image: %v", err)
	} else if format != "jpeg" {
		t.Errorf("processed image format = %q, want jpeg", format)
	}
}

func TestSanitizeDropsEmbeddedMedia(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		absent  []string
		present []string
	}{
		{
			name: "embedded media elements are removed with their subtrees",
			input: `<div>
				<video controls=""><source src="https://example.org/2.webm" type="video/webm"/>video fallback</video>
				<audio controls=""><source src="https://example.org/a.mp3" type="audio/mpeg"/>audio fallback</audio>
				<iframe src="https://evil.example">iframe fallback</iframe>
				<object data="https://example.org/x.swf">object fallback</object>
				<embed src="https://example.org/y.swf"/>
				<canvas>canvas fallback</canvas>
				<p>keep this</p>
			</div>`,
			absent: []string{
				"<video", "2.webm", "video fallback",
				"<audio", "a.mp3", "audio fallback",
				"<iframe", "iframe fallback",
				"<object", "object fallback",
				"<embed", "y.swf",
				"<canvas", "canvas fallback",
			},
			present: []string{"keep this", "<p>"},
		},
		{
			name:   "picture keeps its img but drops the source",
			input:  `<figure><picture><source srcset="https://example.org/p.webp" type="image/webp"><img src="https://example.org/p.png" alt="pic"></picture><figcaption>caption</figcaption></figure>`,
			absent: []string{"<source", "p.webp", "srcset"},
			present: []string{
				"<figure", "<picture", "<img", "p.png", "<figcaption", "caption",
			},
		},
		{
			name:    "malformed and invalid attributes are removed",
			input:   `<p>text</p><img onerror="this.style.display='none'" src="https://example.org/x.png" alt="pic" ,="" width="600" srcset="https://example.org/x2.png 2x"><table cellpadding="0" cellspacing="0" border="3"><tr><td align="left" bgcolor="#fff" width="10">cell</td></tr></table>`,
			absent:  []string{`,=""`, "onerror", "srcset", "cellpadding", "cellspacing", `border="3"`, "align=", "bgcolor", `width="10"`},
			present: []string{"<p>", "text", "<img", `src="https://example.org/x.png"`, `alt="pic"`, "<table", "<tr", "<td", "cell"},
		},
		{
			name:    "video inside a paragraph leaves the paragraph and text intact",
			input:   `<p>before the clip <video controls=""><source src="https://example.org/v.webm" type="video/webm"/></video> after the clip</p>`,
			absent:  []string{"<video", "v.webm"},
			present: []string{"<p>", "before the clip", "after the clip"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := sanitizeFragment(t, tt.input)
			for _, banned := range tt.absent {
				if strings.Contains(body, banned) {
					t.Errorf("output still contains %q:\n%s", banned, body)
				}
			}
			for _, want := range tt.present {
				if !strings.Contains(body, want) {
					t.Errorf("output is missing %q:\n%s", want, body)
				}
			}
			if err := xml.Unmarshal([]byte("<root>"+body+"</root>"), new(any)); err != nil {
				t.Errorf("output is not well-formed XML: %v\n%s", err, body)
			}
		})
	}
}

// sanitizeFragment runs the same parse-and-strip path prepareEntry uses.
func sanitizeFragment(t *testing.T, content string) string {
	t.Helper()
	doc, err := html.Parse(strings.NewReader(content))
	if err != nil {
		t.Fatalf("parsing HTML: %v", err)
	}
	body := findElement(doc, "body")
	if body == nil {
		t.Fatal("parsed HTML has no body element")
	}
	stripElements(body)
	sanitizeNesting(body)
	cleanupXHTML(body)
	out, err := renderChildren(body)
	if err != nil {
		t.Fatalf("rendering HTML: %v", err)
	}
	return out
}

func TestSanitizeCleansInvalidXHTML(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		absent  []string
		present []string
	}{
		{
			name:    "dead fragment links lose href but live targets keep it",
			input:   `<a id="live"></a><a href="#live">go</a><a href="#missing">dead</a><a href="#gone"></a><span id="with space"></span><a href="#with%20space">spaced</a>`,
			absent:  []string{`href="#missing"`, `href="#gone"`},
			present: []string{`href="#live"`, `href="#with%20space"`},
		},
		{
			name:    "invalid attributes and datetime values are dropped",
			input:   `<a trigger-id="1" href="https://example.org">link</a><time datetime="2026-2-5">Feb 5</time><time datetime="2026-02-05">Feb 5</time>`,
			absent:  []string{"trigger-id"},
			present: []string{`href="https://example.org"`, `datetime="2026-02-05"`, "Feb 5"},
		},
		{
			name:    "inline styles are dropped",
			input:   `<div style="position:relative;--radix-scroll-area-corner-width:0px">box</div><code style="display:grid">x := 1</code><img src="../images/a.jpg" style="position:absolute;height:100%;color:transparent">`,
			absent:  []string{"style=", "position:", "display:grid", "--radix", "color:transparent"},
			present: []string{"box", "x := 1", `src="../images/a.jpg"`},
		},
		{
			name:    "block elements inside phrasing content become spans",
			input:   `<h1 id="h">Title<div><div id="§title"></div></div></h1><span><div>inside</div></span><figure><figcaption>ok</figcaption></figure><figcaption>orphan</figcaption>`,
			absent:  []string{"<div", "<figcaption>orphan"},
			present: []string{"<span", "inside", "<figure><figcaption>ok</figcaption></figure>", "<p>orphan</p>"},
		},
		{
			name:    "links are validated and query spaces encoded",
			input:   `<a href="https://selfh.st/apps?tag=Habit Tracking">ok</a><a href="%5Bhttps://example.org%5D(https://example.org)" target="_blank" rel="noopener">bad</a><a href="/relative">rel</a><a href="mailto:a@example.org">mail</a>`,
			absent:  []string{"%5Bhttps", `href="/relative"`, "target="},
			present: []string{`href="https://selfh.st/apps?tag=Habit%20Tracking"`, `href="mailto:a@example.org"`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := sanitizeFragment(t, tt.input)
			for _, banned := range tt.absent {
				if strings.Contains(body, banned) {
					t.Errorf("output still contains %q:\n%s", banned, body)
				}
			}
			for _, want := range tt.present {
				if !strings.Contains(body, want) {
					t.Errorf("output is missing %q:\n%s", want, body)
				}
			}
			if err := xml.Unmarshal([]byte("<root>"+body+"</root>"), new(any)); err != nil {
				t.Errorf("output is not well-formed XML: %v\n%s", err, body)
			}
		})
	}
}

func TestSanitizeSplitsLargeTables(t *testing.T) {
	row := `<tr><td>row</td><td>value</td></tr>`
	large := `<table id="big" class="data"><thead><tr><th>Run</th><th>Value</th></tr></thead><tbody>` +
		strings.Repeat(row, 2*maxTableRows+1) + `</tbody></table>`
	out := sanitizeFragment(t, large)

	if got := strings.Count(out, "<table"); got != 3 {
		t.Errorf("expected 3 split tables, got %d: %s", got, out)
	}
	if got := strings.Count(out, "<th>Run</th>"); got != 3 {
		t.Errorf("expected header repeated in 3 tables, got %d: %s", got, out)
	}
	if got := strings.Count(out, "<td>row</td>"); got != 2*maxTableRows+1 {
		t.Errorf("expected all data rows preserved, got %d: %s", got, out)
	}
	if got := strings.Count(out, `id="big"`); got != 1 {
		t.Errorf("expected id only on first table, got %d: %s", got, out)
	}
	if got := strings.Count(out, `class="data"`); got != 3 {
		t.Errorf("expected table attributes on every chunk, got %d: %s", got, out)
	}
	if err := xml.Unmarshal([]byte("<root>"+out+"</root>"), new(any)); err != nil {
		t.Errorf("split table is not well-formed: %v: %s", err, out)
	}

	small := sanitizeFragment(t, `<table><tbody>`+strings.Repeat(row, maxTableRows)+`</tbody></table>`)
	if got := strings.Count(small, "<table"); got != 1 {
		t.Errorf("expected small table to stay intact, got %d: %s", got, small)
	}
}

func TestProcessImageFlattensAlpha(t *testing.T) {
	out, err := processImage(makeTestPNG(100, 40, true))
	if err != nil {
		t.Fatalf("processImage: %v", err)
	}
	img, format, err := image.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatalf("decoding output: %v", err)
	}
	if format != "jpeg" {
		t.Fatalf("format = %q, want jpeg", format)
	}
	if got := img.Bounds().Dx(); got != 100 {
		t.Errorf("width = %d, want 100 (no upscale)", got)
	}

	r, g, b, _ := img.At(5, 20).RGBA()
	if r>>8 < 235 || g>>8 < 235 || b>>8 < 235 {
		t.Errorf("transparent area = (%d,%d,%d), want near white", r>>8, g>>8, b>>8)
	}
	r, g, b, _ = img.At(90, 20).RGBA()
	if r>>8 < 150 || g>>8 > 120 || b>>8 > 120 {
		t.Errorf("opaque area = (%d,%d,%d), want red", r>>8, g>>8, b>>8)
	}
}

func TestProcessImageDownscalesWebP(t *testing.T) {
	raw, err := os.ReadFile("testdata/alpha.webp")
	if err != nil {
		t.Fatalf("reading fixture: %v", err)
	}
	out, err := processImage(raw)
	if err != nil {
		t.Fatalf("processImage(webp): %v", err)
	}
	img, format, err := image.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatalf("decoding output: %v", err)
	}
	if format != "jpeg" {
		t.Errorf("format = %q, want jpeg", format)
	}
	if img.Bounds().Dx() != 64 || img.Bounds().Dy() != 48 {
		t.Errorf("bounds = %v, want 64x48", img.Bounds())
	}
	// Left half was transparent; it must be white now.
	r, g, b, _ := img.At(2, 2).RGBA()
	if r>>8 < 235 || g>>8 < 235 || b>>8 < 235 {
		t.Errorf("transparent area = (%d,%d,%d), want near white", r>>8, g>>8, b>>8)
	}
}

func TestProcessImageDownscalesTo800(t *testing.T) {
	out, err := processImage(makeTestPNG(1600, 800, false))
	if err != nil {
		t.Fatalf("processImage: %v", err)
	}
	img, _, err := image.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatalf("decoding output: %v", err)
	}
	if img.Bounds().Dx() != maxImageWidth || img.Bounds().Dy() != 400 {
		t.Errorf("bounds = %v, want 800x400", img.Bounds())
	}
}

func TestDropOversizedImages(t *testing.T) {
	images := []preparedImage{
		{Filename: "small.jpg", Data: make([]byte, 300_000)},
		{Filename: "large.jpg", Data: make([]byte, 1_500_000)},
		{Filename: "medium.jpg", Data: make([]byte, 1_000_000)},
	}
	kept, dropped := dropOversizedImages(images, 2_000_000)
	total := 0
	for _, img := range kept {
		total += len(img.Data)
	}
	if total > 2_000_000 {
		t.Errorf("kept %d bytes, want <= 2000000", total)
	}
	if len(dropped) != 1 || dropped[0] != "large.jpg" {
		t.Errorf("dropped = %v, want [large.jpg]", dropped)
	}
}

func TestTruncateHTML(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 4000; i++ {
		fmt.Fprintf(&b, "<p>paragraph %d with some text</p>", i)
	}
	long := b.String()
	limit := 50_000
	out := truncateHTML(long, limit)
	if len(out) > limit {
		t.Errorf("truncated length = %d, want <= %d", len(out), limit)
	}
	if !strings.HasSuffix(out, "<p><em>[content truncated]</em></p>") {
		t.Errorf("missing truncation note: %q", out[len(out)-100:])
	}
	if _, err := html.Parse(strings.NewReader(out)); err != nil {
		t.Errorf("truncated HTML does not parse: %v", err)
	}
	if got := truncateHTML("short", 100); got != "short" {
		t.Errorf("short HTML changed to %q", got)
	}
}

func TestShrinkToFitSingleEntry(t *testing.T) {
	html := strings.Repeat("<p>lots of text</p>", 400_000) // ~6.4 MB
	e := &preparedEntry{htmlBody: html}
	if !e.shrinkToFit(defaultMaxPartBytes) {
		t.Fatal("shrinkToFit = false, want true (text truncation)")
	}
	if len(e.htmlBody) > defaultMaxPartBytes {
		t.Errorf("html length = %d, want <= %d", len(e.htmlBody), defaultMaxPartBytes)
	}

	tiny := &preparedEntry{htmlBody: "<p>tiny</p>"}
	if tiny.shrinkToFit(defaultMaxPartBytes) {
		t.Error("shrinkToFit on tiny entry = true, want false")
	}
}

func TestShrinkToFitDropsImagesFirst(t *testing.T) {
	e := &preparedEntry{
		htmlBody: "<p>body</p>",
		images: []preparedImage{
			{Filename: "big.jpg", Data: make([]byte, 2_000_000)},
			{Filename: "small.jpg", Data: make([]byte, 1_000_000)},
		},
	}
	if !e.shrinkToFit(defaultMaxPartBytes) {
		t.Fatal("shrinkToFit = false, want true")
	}
	if len(e.images) != 1 || e.images[0].Filename != "small.jpg" {
		t.Errorf("images after shrink = %+v, want only small.jpg", e.images)
	}
}

func TestPrepareAllSummarizesWithDedicatedPool(t *testing.T) {
	var inFlight, peak atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			old := peak.Load()
			if cur <= old || peak.CompareAndSwap(old, cur) {
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"A short summary."}}]}`)
	}))
	defer srv.Close()

	const articles = 6
	entries := make([]apiEntry, 0, articles)
	for i := 0; i < articles; i++ {
		entries = append(entries, apiEntry{
			ID: int64(i + 1), FeedID: 1, Title: fmt.Sprintf("Article %d", i+1),
			Content: fmt.Sprintf("<p>Body text for article %d.</p>", i+1), PublishedAt: time.Now(),
		})
	}
	logBuf := &bytes.Buffer{}
	log := &logger{buf: logBuf}
	s := newSummarizer("test-key", log)
	s.endpoint = srv.URL
	s.startGap = 0
	s.retryBase = time.Millisecond
	s.sleep = func(context.Context, time.Duration) error { return nil }

	prepared, err := prepareAll(context.Background(), entries,
		map[int64]apiFeed{1: {ID: 1, Title: "Feed"}}, defaultMaxPartBytes,
		newImageDownloader(), s, log)
	if err != nil {
		t.Fatalf("prepareAll: %v", err)
	}
	if len(prepared) != articles {
		t.Fatalf("prepared = %d, want %d", len(prepared), articles)
	}
	for i, e := range prepared {
		if e.Summary != "A short summary." {
			t.Errorf("entry %d summary = %q", i, e.Summary)
		}
		if e.Title != entries[i].Title {
			t.Errorf("entry %d order changed: title %q", i, e.Title)
		}
	}
	if got := peak.Load(); got <= 1 || got > summaryConcurrency {
		t.Errorf("peak summary requests = %d, want 2..%d", got, summaryConcurrency)
	}
	logged := logBuf.String()
	if !strings.Contains(logged, "summaries: ok=6 skipped=0 failed=0 duration=") {
		t.Errorf("log missing summary stats: %q", logged)
	}
}

func TestPrepareAllSummaryFailureKeepsArticle(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer srv.Close()

	logBuf := &bytes.Buffer{}
	log := &logger{buf: logBuf}
	s := newSummarizer("test-key", log)
	s.endpoint = srv.URL
	s.startGap = 0

	entries := []apiEntry{{ID: 1, FeedID: 1, Title: "Article", Content: "<p>Body text.</p>", PublishedAt: time.Now()}}
	prepared, err := prepareAll(context.Background(), entries,
		map[int64]apiFeed{1: {ID: 1, Title: "Feed"}}, defaultMaxPartBytes,
		newImageDownloader(), s, log)
	if err != nil {
		t.Fatalf("prepareAll: %v", err)
	}
	if len(prepared) != 1 || prepared[0].Summary != "" {
		t.Fatalf("prepared = %+v, want one article without summary", prepared)
	}
	if !strings.Contains(logBuf.String(), "summaries: ok=0 skipped=0 failed=1") {
		t.Errorf("log missing failure stats: %q", logBuf.String())
	}
}

func TestProcessImageRejectsGarbage(t *testing.T) {
	if _, err := processImage([]byte("not an image")); err == nil {
		t.Fatal("processImage accepted garbage")
	}
}

func TestGenerateCover(t *testing.T) {
	data, err := generateCover("27 Nov 2026")
	if err != nil {
		t.Fatalf("generateCover: %v", err)
	}
	img, format, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("decoding cover: %v", err)
	}
	if format != "jpeg" {
		t.Errorf("format = %q, want jpeg", format)
	}
	if img.Bounds().Dx() != coverWidth || img.Bounds().Dy() != coverHeight {
		t.Errorf("cover bounds = %v, want %dx%d", img.Bounds(), coverWidth, coverHeight)
	}
	// Near-black background.
	r, g, b, _ := img.At(10, 10).RGBA()
	if r>>8 > 40 || g>>8 > 40 || b>>8 > 40 {
		t.Errorf("background = (%d,%d,%d), want near black", r>>8, g>>8, b>>8)
	}
}
