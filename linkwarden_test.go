package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeLinkwarden serves the endpoints the tool uses. Tag pagination is two
// per page so the cursor loop is exercised; link search pages at linkPage.
type fakeLinkwarden struct {
	mu            sync.Mutex
	tags          []lwTag
	links         []lwLink
	tagPage       int
	linkPage      int
	nextTagID     int64
	postFail      bool
	listFail      bool
	searchError   string
	searchCursors []int64
	postBodies    []string
	updates       []fakeLinkUpdate
}

type fakeLinkUpdate struct {
	ID   int64
	Tags []lwTag
}

func newFakeLinkwarden(tags []lwTag, links []lwLink) *fakeLinkwarden {
	f := &fakeLinkwarden{tags: tags, links: links, tagPage: 2, linkPage: 50, nextTagID: 1000}
	for _, tag := range tags {
		if tag.ID >= f.nextTagID {
			f.nextTagID = tag.ID + 1
		}
	}
	return f
}

func (f *fakeLinkwarden) handler(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("missing or wrong bearer token")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.URL.Path == "/api/v1/tags" && r.Method == http.MethodGet:
			if f.listFail {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, "boom")
				return
			}
			cursor, _ := strconv.ParseInt(r.URL.Query().Get("cursor"), 10, 64)
			var page []lwTag
			for _, tag := range f.sortedTagsDesc() {
				if cursor != 0 && tag.ID >= cursor {
					continue
				}
				if len(page) == f.tagPage {
					break
				}
				page = append(page, tag)
			}
			var next *int64
			if len(page) == f.tagPage && len(page) > 0 {
				id := page[len(page)-1].ID
				next = &id
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"tags": page, "nextCursor": next},
			})

		case r.URL.Path == "/api/v1/tags" && r.Method == http.MethodPost:
			raw, _ := io.ReadAll(r.Body)
			f.postBodies = append(f.postBodies, string(raw))
			if f.postFail {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, "tag create unsupported")
				return
			}
			var body struct {
				Tags []struct {
					Label string `json:"label"`
				} `json:"tags"`
			}
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Errorf("POST tags body: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var created []lwTag
			for _, in := range body.Tags {
				tag, ok := f.findTag(in.Label)
				if !ok {
					tag = lwTag{ID: f.nextTagID, Name: in.Label}
					f.nextTagID++
					f.tags = append(f.tags, tag)
				}
				created = append(created, tag)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"response": created})

		case r.URL.Path == "/api/v1/search" && r.Method == http.MethodGet:
			if f.listFail {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, "boom")
				return
			}
			q := r.URL.Query()
			tagID, _ := strconv.ParseInt(q.Get("tagId"), 10, 64)
			cursor, _ := strconv.ParseInt(q.Get("cursor"), 10, 64)
			f.searchCursors = append(f.searchCursors, cursor)
			if f.searchError != "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": false, "message": f.searchError,
				})
				return
			}
			var matches []lwLink
			for _, link := range f.sortedLinksNewestFirst() {
				if tagID != 0 && !linkHasTagID(link, tagID) {
					continue
				}
				if cursor != 0 && link.ID >= cursor {
					continue
				}
				matches = append(matches, link)
			}
			page := matches
			var next *int64
			if len(matches) > f.linkPage {
				page = matches[:f.linkPage]
				id := page[len(page)-1].ID
				next = &id
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true, "message": "Success",
				"data": map[string]any{"links": page, "nextCursor": next},
			})

		case strings.HasPrefix(r.URL.Path, "/api/v1/links/") && r.Method == http.MethodPut:
			id, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/api/v1/links/"), 10, 64)
			if err != nil {
				t.Errorf("PUT path %q: %v", r.URL.Path, err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var body struct {
				ID         int64        `json:"id"`
				Collection lwCollection `json:"collection"`
				Tags       []lwTag      `json:"tags"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("PUT body: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if body.ID != id {
				t.Errorf("PUT body id %d, path id %d", body.ID, id)
			}
			if body.Collection.ID == 0 || body.Collection.OwnerID == 0 {
				t.Errorf("PUT body collection = %+v, want id and ownerId", body.Collection)
			}
			f.updates = append(f.updates, fakeLinkUpdate{ID: id, Tags: body.Tags})
			_ = json.NewEncoder(w).Encode(map[string]any{"response": map[string]any{"id": id}})

		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

func (f *fakeLinkwarden) sortedTagsDesc() []lwTag {
	out := append([]lwTag(nil), f.tags...)
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].ID > out[j-1].ID; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// sortedLinksNewestFirst mirrors the search endpoint, which returns newest
// first no matter what sort was requested.
func (f *fakeLinkwarden) sortedLinksNewestFirst() []lwLink {
	out := append([]lwLink(nil), f.links...)
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID > out[j].ID
	})
	return out
}

func (f *fakeLinkwarden) findTag(name string) (lwTag, bool) {
	for _, tag := range f.tags {
		if strings.EqualFold(tag.Name, name) {
			return tag, true
		}
	}
	return lwTag{}, false
}

func (f *fakeLinkwarden) updateCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.updates)
}

func (f *fakeLinkwarden) updateFor(id int64) (fakeLinkUpdate, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, update := range f.updates {
		if update.ID == id {
			return update, true
		}
	}
	return fakeLinkUpdate{}, false
}

func linkHasTagID(link lwLink, id int64) bool {
	for _, tag := range link.Tags {
		if tag.ID == id {
			return true
		}
	}
	return false
}

func tagNames(tags []lwTag) []string {
	names := make([]string, len(tags))
	for i, tag := range tags {
		names[i] = tag.Name
	}
	return names
}

// articleServer serves a long article by default, a thin page and a hard
// failure on dedicated paths. hits counts successful article requests.
func articleServer(t *testing.T, hits *int) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/thin"):
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, "<html><body><nav>menu</nav><article><p>too short</p></article></body></html>")
		case strings.HasPrefix(r.URL.Path, "/boom"):
			w.WriteHeader(http.StatusInternalServerError)
		case strings.HasPrefix(r.URL.Path, "/missing"):
			w.WriteHeader(http.StatusNotFound)
		default:
			mu.Lock()
			*hits++
			mu.Unlock()
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprintf(w, `<html><head><title>x</title></head><body>
<nav>site menu only</nav>
<article><h1>Article</h1>%s<p><img src="/pic.png" alt="pic"></p></article>
<footer>footer noise</footer></body></html>`,
				strings.Repeat("<p>The quick brown fox jumps over the lazy dog and keeps reading.</p>", 20))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func linkFixture(id int64, url string, tags ...lwTag) lwLink {
	return lwLink{
		ID: id, Name: fmt.Sprintf("Link %d", id), URL: url, Type: "url",
		CreatedAt: time.Date(2026, 11, 20, 9, 0, 0, 0, digestLocation),
		Tags:      tags, Collection: lwCollection{ID: 3, OwnerID: 7},
	}
}

func lwConfig(srvURL string) *Config {
	return &Config{
		LinkwardenURL: srvURL, LinkwardenToken: "tok",
		LinkwardenTag: defaultLinkwardenTag, LinkwardenSkippedTag: defaultLinkwardenSkippedTag,
		LinkwardenCompletedTag: defaultLinkwardenCompletedTag, LinkwardenMax: defaultLinkwardenMax,
	}
}

func TestLinkwardenListPagination(t *testing.T) {
	var links []lwLink
	for i := int64(1); i <= 120; i++ {
		links = append(links, linkFixture(i, fmt.Sprintf("https://example.org/%d", i), lwTag{ID: 7, Name: "kindle"}))
	}
	fake := newFakeLinkwarden([]lwTag{{ID: 7, Name: "kindle"}}, links)
	srv := httptest.NewServer(fake.handler(t))
	defer srv.Close()

	got, err := newLinkwardenClient(srv.URL, "tok").allLinks(context.Background(), 7)
	if err != nil {
		t.Fatalf("allLinks: %v", err)
	}
	if len(got) != 120 {
		t.Fatalf("links = %d, want 120", len(got))
	}
	for i, link := range got {
		if link.ID != int64(i+1) {
			t.Fatalf("link %d has id %d, want oldest-first order", i, link.ID)
		}
	}
}

// TestLinkwardenSearchFollowsNextCursor drives three pages through nextCursor,
// ending on a page that is still full but has no successor.
func TestLinkwardenSearchFollowsNextCursor(t *testing.T) {
	var links []lwLink
	for i := int64(1); i <= 5; i++ {
		links = append(links, linkFixture(i, fmt.Sprintf("https://example.org/%d", i), lwTag{ID: 7, Name: "kindle"}))
	}
	fake := newFakeLinkwarden([]lwTag{{ID: 7, Name: "kindle"}}, links)
	fake.linkPage = 2
	srv := httptest.NewServer(fake.handler(t))
	defer srv.Close()

	got, err := newLinkwardenClient(srv.URL, "tok").allLinks(context.Background(), 7)
	if err != nil {
		t.Fatalf("allLinks: %v", err)
	}
	if len(got) != 5 {
		t.Fatalf("links = %d, want 5 across 3 pages", len(got))
	}
	for i, link := range got {
		if link.ID != int64(i+1) {
			t.Fatalf("link %d has id %d, want oldest-first order", i, link.ID)
		}
	}
	if fmt.Sprint(fake.searchCursors) != "[0 4 2]" {
		t.Fatalf("search cursors = %v, want 0, 4, 2 (each page's nextCursor)", fake.searchCursors)
	}
}

// TestLinkwardenClientSideOldestFirst feeds the collector links whose ids and
// creation times disagree and whose server order is newest-first, then checks
// the cap selects the oldest by createdAt with id as tie-break.
func TestLinkwardenClientSideOldestFirst(t *testing.T) {
	hits := 0
	articles := articleServer(t, &hits)
	base := time.Date(2026, 11, 20, 9, 0, 0, 0, digestLocation)
	mk := func(id int64, created time.Time) lwLink {
		link := linkFixture(id, fmt.Sprintf("%s/article/%d", articles.URL, id), lwTag{ID: 7, Name: "kindle"})
		link.CreatedAt = created
		return link
	}
	links := []lwLink{
		mk(1, base.Add(48*time.Hour)),
		mk(2, base),
		mk(3, base.Add(24*time.Hour)),
		mk(4, base), // same time as link 2; the lower id must win
	}
	fake := newFakeLinkwarden([]lwTag{{ID: 7, Name: "kindle"}}, links)
	srv := httptest.NewServer(fake.handler(t))
	defer srv.Close()

	cfg := lwConfig(srv.URL)
	cfg.LinkwardenMax = 2
	pending, failures := collectLinkwarden(context.Background(), cfg, &logger{buf: io.Discard}, nil)
	if failures != 0 {
		t.Fatalf("collect failures = %d", failures)
	}
	var got []int64
	for _, link := range pending.Included {
		got = append(got, link.ID)
	}
	if fmt.Sprint(got) != "[2 4]" {
		t.Fatalf("included = %v, want [2 4], the oldest by createdAt then id", got)
	}
}

func TestLinkwardenSearchErrorSurfaces(t *testing.T) {
	fake := newFakeLinkwarden(nil, nil)
	fake.searchError = "invalid cursor"
	srv := httptest.NewServer(fake.handler(t))
	defer srv.Close()

	_, err := newLinkwardenClient(srv.URL, "tok").allLinks(context.Background(), 7)
	if err == nil || !strings.Contains(err.Error(), "invalid cursor") {
		t.Fatalf("error = %v, want the API message surfaced", err)
	}
}

func TestLinkwardenTagResolutionCreatesMissing(t *testing.T) {
	fake := newFakeLinkwarden([]lwTag{{ID: 3, Name: "reading"}}, nil)
	srv := httptest.NewServer(fake.handler(t))
	defer srv.Close()

	tags, err := newLinkwardenClient(srv.URL, "tok").listTags(context.Background())
	if err != nil {
		t.Fatalf("listTags: %v", err)
	}
	if len(tags) != 1 || tags[0].Name != "reading" {
		t.Fatalf("tags = %+v, want the single existing tag", tags)
	}

	tag, err := newLinkwardenClient(srv.URL, "tok").ensureTag(context.Background(), "kindle")
	if err != nil {
		t.Fatalf("ensureTag: %v", err)
	}
	if tag.ID == 0 || tag.Name != "kindle" {
		t.Fatalf("ensureTag = %+v, want a created kindle tag", tag)
	}
	if len(fake.postBodies) != 1 || !strings.Contains(fake.postBodies[0], `"label":"kindle"`) {
		t.Fatalf("POST bodies = %v, want one label=kindle", fake.postBodies)
	}

	again, err := newLinkwardenClient(srv.URL, "tok").ensureTag(context.Background(), "KINDLE")
	if err != nil || again.ID != tag.ID {
		t.Fatalf("second ensureTag = %+v, %v, want the existing tag", again, err)
	}
	if len(fake.postBodies) != 1 {
		t.Errorf("tag was created twice: %v", fake.postBodies)
	}
}

func TestLinkwardenTagCreationFallback(t *testing.T) {
	fake := newFakeLinkwarden(nil, nil)
	fake.postFail = true
	srv := httptest.NewServer(fake.handler(t))
	defer srv.Close()

	tag, err := newLinkwardenClient(srv.URL, "tok").ensureTag(context.Background(), "kindle")
	if err != nil {
		t.Fatalf("ensureTag: %v", err)
	}
	if tag.ID != 0 || tag.Name != "kindle" {
		t.Fatalf("ensureTag = %+v, want a name-only tag for the first update", tag)
	}

	pending, failures := collectLinkwarden(context.Background(), lwConfig(srv.URL), &logger{buf: io.Discard}, nil)
	if failures != 1 || pending == nil || len(pending.Included) != 0 {
		t.Fatalf("collect = %+v, failures=%d; want one failure and nothing queued", pending, failures)
	}
}

func TestLinkwardenTagSetPreservesExisting(t *testing.T) {
	link := lwLink{Tags: []lwTag{
		{ID: 1, Name: "reading"},
		{ID: 2, Name: "kindle"},
		{ID: 3, Name: "elsewhere"},
	}}
	book := []string{"kindle", "kindle-skipped", "kindle-completed"}

	got := tagNames(linkTagSet(link, []string{"kindle-completed"}, book))
	want := []string{"reading", "elsewhere", "kindle-completed"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("tags = %v, want %v", got, want)
	}

	// An existing completed tag must not be duplicated when it is the target.
	link.Tags = append(link.Tags, lwTag{ID: 4, Name: "kindle-completed"})
	got = tagNames(linkTagSet(link, []string{"kindle-completed"}, book))
	want = []string{"reading", "elsewhere", "kindle-completed"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("tags = %v, want %v without duplicates", got, want)
	}
}

func TestLinkwardenCapEnforcement(t *testing.T) {
	hits := 0
	articles := articleServer(t, &hits)
	var links []lwLink
	for i := int64(1); i <= 11; i++ {
		links = append(links, linkFixture(i, fmt.Sprintf("%s/article/%d", articles.URL, i),
			lwTag{ID: 7, Name: "kindle"}))
	}
	fake := newFakeLinkwarden([]lwTag{{ID: 7, Name: "kindle"}}, links)
	srv := httptest.NewServer(fake.handler(t))
	defer srv.Close()

	cfg := lwConfig(srv.URL)
	cfg.LinkwardenMax = 10
	pending, failures := collectLinkwarden(context.Background(), cfg, &logger{buf: io.Discard}, nil)
	if failures != 0 {
		t.Fatalf("collect failures = %d", failures)
	}
	if len(pending.Included) != 10 {
		t.Fatalf("included = %d, want 10", len(pending.Included))
	}
	if hits < 10 || hits > 12 {
		t.Errorf("article fetches = %d, want 10..12 (the 11th may be prefetched, but stays queued)", hits)
	}
	entries := linkwardenEntries(pending, map[int64]apiFeed{})
	if len(entries) != 10 || entries[0].FeedID != linkwardenFeedIDBase {
		t.Fatalf("entries = %d, want 10 in one synthetic feed", len(entries))
	}
	if entries[0].LinkwardenID != 1 || entries[0].Referer == "" {
		t.Errorf("entry = %+v, want link id and referer", entries[0])
	}
}

func TestLinkwardenSkippedPath(t *testing.T) {
	hits := 0
	articles := articleServer(t, &hits)
	links := []lwLink{
		linkFixture(1, articles.URL+"/thin", lwTag{ID: 7, Name: "kindle"}, lwTag{ID: 8, Name: "reading"}),
		linkFixture(2, "https://youtube.com/watch?v=abc", lwTag{ID: 7, Name: "kindle"}),
	}
	fake := newFakeLinkwarden([]lwTag{{ID: 7, Name: "kindle"}}, links)
	srv := httptest.NewServer(fake.handler(t))
	defer srv.Close()

	pending, failures := collectLinkwarden(context.Background(), lwConfig(srv.URL), &logger{buf: io.Discard}, nil)
	if failures != 0 {
		t.Fatalf("collect failures = %d", failures)
	}
	if len(pending.Included) != 0 || len(pending.Skipped) != 2 {
		t.Fatalf("pending = %+v, want two skipped and none included", pending)
	}
	if n := fake.updateCount(); n != 0 {
		t.Fatalf("collect made %d writes, want none before a send", n)
	}

	if failures := applyLinkwardenMutations(context.Background(), lwConfig(srv.URL), &logger{buf: io.Discard}, pending, nil); failures != 0 {
		t.Fatalf("apply failures = %d", failures)
	}
	if n := fake.updateCount(); n != 2 {
		t.Fatalf("updates = %d, want 2", n)
	}
	update, ok := fake.updateFor(1)
	if !ok {
		t.Fatal("no update for link 1")
	}
	got := tagNames(update.Tags)
	if strings.Join(got, ",") != "reading,kindle-skipped" {
		t.Errorf("link 1 tags = %v, want reading plus kindle-skipped", got)
	}
}

func TestLinkwardenTransientStaysQueued(t *testing.T) {
	hits := 0
	articles := articleServer(t, &hits)
	links := []lwLink{linkFixture(1, articles.URL+"/boom", lwTag{ID: 7, Name: "kindle"})}
	fake := newFakeLinkwarden([]lwTag{{ID: 7, Name: "kindle"}}, links)
	srv := httptest.NewServer(fake.handler(t))
	defer srv.Close()

	pending, failures := collectLinkwarden(context.Background(), lwConfig(srv.URL), &logger{buf: io.Discard}, nil)
	if failures != 0 {
		t.Fatalf("collect failures = %d, want 0 for a transient fetch", failures)
	}
	if len(pending.Included) != 0 || len(pending.Skipped) != 0 {
		t.Fatalf("pending = %+v, want the link left queued", pending)
	}
	if failures := applyLinkwardenMutations(context.Background(), lwConfig(srv.URL), &logger{buf: io.Discard}, pending, nil); failures != 0 {
		t.Fatalf("apply failures = %d", failures)
	}
	if n := fake.updateCount(); n != 0 {
		t.Errorf("updates = %d, want none for a transient link", n)
	}
}

// TestLinkwardenExtractionConcurrencyAndOrder checks that queued links are
// fetched in bounded parallel batches while the cap still selects the same
// oldest-first links a sequential pass would.
func TestLinkwardenExtractionConcurrencyAndOrder(t *testing.T) {
	var inFlight, peak atomic.Int64
	articles := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			old := peak.Load()
			if cur <= old || peak.CompareAndSwap(old, cur) {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if strings.HasPrefix(r.URL.Path, "/thin/") {
			_, _ = io.WriteString(w, "<html><body><article><p>too short</p></article></body></html>")
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/a/")
		_, _ = fmt.Fprintf(w, `<html><body><article><h1>article-%s</h1>%s</article></body></html>`,
			id, strings.Repeat("<p>The quick brown fox jumps over the lazy dog and keeps reading.</p>", 20))
	}))
	defer articles.Close()

	links := []lwLink{
		linkFixture(1, articles.URL+"/a/1", lwTag{ID: 7, Name: "kindle"}),
		linkFixture(2, articles.URL+"/thin/2", lwTag{ID: 7, Name: "kindle"}),
		linkFixture(3, articles.URL+"/a/3", lwTag{ID: 7, Name: "kindle"}),
		linkFixture(4, articles.URL+"/a/4", lwTag{ID: 7, Name: "kindle"}),
		linkFixture(5, articles.URL+"/thin/5", lwTag{ID: 7, Name: "kindle"}),
		linkFixture(6, articles.URL+"/a/6", lwTag{ID: 7, Name: "kindle"}),
	}
	fake := newFakeLinkwarden([]lwTag{{ID: 7, Name: "kindle"}}, links)
	srv := httptest.NewServer(fake.handler(t))
	defer srv.Close()

	cfg := lwConfig(srv.URL)
	cfg.LinkwardenMax = 4
	pending, failures := collectLinkwarden(context.Background(), cfg, &logger{buf: io.Discard}, nil)
	if failures != 0 {
		t.Fatalf("collect failures = %d", failures)
	}

	var got []int64
	for _, link := range pending.Included {
		got = append(got, link.ID)
		if want := fmt.Sprintf("article-%d", link.ID); !strings.Contains(link.Content, want) {
			t.Errorf("link %d content is missing %q (results crossed)", link.ID, want)
		}
	}
	want := []int64{1, 3, 4, 6}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("included = %v, want %v (same oldest-first selection as a sequential pass)", got, want)
	}
	if len(pending.Skipped) != 2 || pending.Skipped[0].ID != 2 || pending.Skipped[1].ID != 5 {
		t.Errorf("skipped = %+v, want links 2 and 5", pending.Skipped)
	}
	if n := peak.Load(); n <= 1 || n > extractConcurrency {
		t.Errorf("peak in-flight article fetches = %d, want 2..%d", n, extractConcurrency)
	}
}

// sendRecorder replaces the SMTP step and records whether it ran.
func withFakeSend(t *testing.T, sendErr error) *int {
	t.Helper()
	sent := 0
	old := sendMailer
	sendMailer = func(*mailer, context.Context, []*part, string) error {
		sent++
		return sendErr
	}
	t.Cleanup(func() { sendMailer = old })
	return &sent
}

// runLinkwardenDigest runs one daily digest against a fake Miniflux and the
// given Linkwarden server. send toggles a complete SMTP block.
func runLinkwardenDigest(t *testing.T, cfg *Config, opts options) (*runResult, error) {
	t.Helper()
	rss, _ := newDigestRSSServer(t)
	cfg.MinifluxURL = rss.URL
	cfg.MinifluxAPIKey = "secret"
	if cfg.OutputDir == "" {
		cfg.OutputDir = t.TempDir()
	}
	cfg.MaxPartBytes = defaultMaxPartBytes
	if cfg.KindleEmail != "" {
		cfg.SMTPHost = "smtp.example.org"
		cfg.SMTPPort = 587
		cfg.SMTPUsername = "user@example.org"
		cfg.SMTPPassword = "pass"
		cfg.SMTPFrom = "user@example.org"
	}
	return runDigest(cfg, &logger{buf: io.Discard}, time.Now(), opts)
}

func newLinkwardenFixture(t *testing.T) (*fakeLinkwarden, *Config, *int) {
	t.Helper()
	hits := 0
	articles := articleServer(t, &hits)
	links := []lwLink{linkFixture(1, articles.URL+"/article", lwTag{ID: 7, Name: "kindle"},
		lwTag{ID: 8, Name: "reading"})}
	fake := newFakeLinkwarden([]lwTag{{ID: 7, Name: "kindle"}}, links)
	srv := httptest.NewServer(fake.handler(t))
	t.Cleanup(srv.Close)
	cfg := lwConfig(srv.URL)
	cfg.KindleEmail = "reader@kindle.com"
	return fake, cfg, &hits
}

func TestLinkwardenCompletedSwapAfterSend(t *testing.T) {
	fake, cfg, _ := newLinkwardenFixture(t)
	sent := withFakeSend(t, nil)

	result, err := runLinkwardenDigest(t, cfg, options{})
	if err != nil {
		t.Fatalf("runDigest: %v", err)
	}
	if *sent != 1 || result.Mode != "send" {
		t.Fatalf("sent=%d mode=%q, want one send", *sent, result.Mode)
	}
	if result.Entries != 2 {
		t.Fatalf("entries = %d, want the RSS entry plus the Linkwarden link", result.Entries)
	}
	update, ok := fake.updateFor(1)
	if !ok {
		t.Fatal("send did not retag the delivered link")
	}
	got := tagNames(update.Tags)
	if strings.Join(got, ",") != "reading,kindle-completed" {
		t.Errorf("link tags = %v, want reading and kindle-completed", got)
	}

	digests := recentDigests(cfg.OutputDir, maxRecentDigests)
	if len(digests) == 0 {
		t.Fatal("no manifest written")
	}
	m, err := loadRunManifest(cfg.OutputDir, digests[0].ID)
	if err != nil {
		t.Fatalf("loadRunManifest: %v", err)
	}
	if len(m.Parts) != 1 || len(m.Parts[0].LinkwardenLinks) != 1 || m.Parts[0].LinkwardenLinks[0] != 1 {
		t.Fatalf("manifest linkwarden_links = %+v, want [1]", m.Parts)
	}
}

func TestLinkwardenSendFailureLeavesTags(t *testing.T) {
	fake, cfg, _ := newLinkwardenFixture(t)
	withFakeSend(t, fmt.Errorf("smtp down"))

	if _, err := runLinkwardenDigest(t, cfg, options{}); err == nil {
		t.Fatal("runDigest succeeded, want the send error")
	}
	if n := fake.updateCount(); n != 0 {
		t.Fatalf("updates = %d, want none after a failed send", n)
	}
}

func TestLinkwardenGenerateOnlyMutatesNothing(t *testing.T) {
	fake, cfg, _ := newLinkwardenFixture(t)
	cfg.KindleEmail = ""
	sent := withFakeSend(t, nil)

	result, err := runLinkwardenDigest(t, cfg, options{})
	if err != nil {
		t.Fatalf("runDigest: %v", err)
	}
	if *sent != 0 || result.Mode != "generate-only" {
		t.Fatalf("sent=%d mode=%q, want generate-only", *sent, result.Mode)
	}
	if result.Entries != 2 {
		t.Errorf("entries = %d, want 2", result.Entries)
	}
	if n := fake.updateCount(); n != 0 {
		t.Errorf("updates = %d, want none in generate-only mode", n)
	}
	if len(fake.postBodies) != 0 {
		t.Errorf("tag POSTs = %v, want none", fake.postBodies)
	}
}

func TestLinkwardenManifestDedupe(t *testing.T) {
	hits := 0
	articles := articleServer(t, &hits)
	links := []lwLink{
		linkFixture(1, articles.URL+"/article/1", lwTag{ID: 7, Name: "kindle"}),
		linkFixture(2, articles.URL+"/article/2", lwTag{ID: 7, Name: "kindle"}),
	}
	fake := newFakeLinkwarden([]lwTag{{ID: 7, Name: "kindle"}}, links)
	srv := httptest.NewServer(fake.handler(t))
	defer srv.Close()

	cfg := lwConfig(srv.URL)
	cfg.KindleEmail = ""
	rss, _ := newDigestRSSServer(t)
	cfg.MinifluxURL, cfg.MinifluxAPIKey = rss.URL, "secret"
	cfg.OutputDir, cfg.MaxPartBytes = t.TempDir(), defaultMaxPartBytes

	// An earlier send already delivered link 1 but crashed before the swap.
	if _, err := writeRunManifest(cfg.OutputDir, runManifest{
		CreatedAt: time.Now().Add(-time.Hour), Title: "seed", Kind: kindDaily, Mode: "send",
		Parts: []manifestPart{{File: "seed.epub", Entries: []int64{}, Feeds: []string{"Linkwarden"},
			LinkwardenLinks: []int64{1}}},
	}); err != nil {
		t.Fatalf("seed manifest: %v", err)
	}

	result, err := runLinkwardenDigest(t, cfg, options{})
	if err != nil {
		t.Fatalf("runDigest: %v", err)
	}
	if result.Entries != 2 {
		t.Fatalf("entries = %d, want the RSS entry plus only link 2", result.Entries)
	}
	pending, _ := collectLinkwarden(context.Background(), cfg, &logger{buf: io.Discard}, deliveredLinkwardenIDs(cfg.OutputDir))
	if len(pending.Included) != 1 || pending.Included[0].ID != 2 {
		t.Fatalf("included = %+v, want only link 2", pending.Included)
	}
}

func TestLinkwardenGenerateOnlyManifestDoesNotDedupe(t *testing.T) {
	dir := t.TempDir()
	if _, err := writeRunManifest(dir, runManifest{
		CreatedAt: time.Now(), Title: "gen", Kind: kindDaily, Mode: "generate-only",
		Parts: []manifestPart{{File: "gen.epub", LinkwardenLinks: []int64{5}}},
	}); err != nil {
		t.Fatalf("writeRunManifest: %v", err)
	}
	if deliveredLinkwardenIDs(dir)[5] {
		t.Error("generate-only manifest counted as delivered")
	}
}

func TestLinkwardenAPIErrorStillSends(t *testing.T) {
	fake, cfg, _ := newLinkwardenFixture(t)
	fake.listFail = true
	sent := withFakeSend(t, nil)

	result, err := runLinkwardenDigest(t, cfg, options{})
	if err == nil {
		t.Fatal("runDigest succeeded, want a non-zero-exit Linkwarden error")
	}
	if !strings.Contains(err.Error(), "linkwarden had 1 error") {
		t.Errorf("error = %q, want the Linkwarden failure", err)
	}
	if *sent != 1 || result == nil || result.Entries != 1 {
		t.Fatalf("sent=%d result=%+v, want the RSS-only digest sent", *sent, result)
	}
}

func TestLinkwardenConfigValidation(t *testing.T) {
	tests := []struct {
		name    string
		fields  map[string]any
		wantErr string
		max     int
	}{
		{"none", nil, "", 0},
		{"url and token", map[string]any{
			"linkwarden_url": "http://linkwarden.example.com", "linkwarden_token": "tok",
		}, "", defaultLinkwardenMax},
		{"url only", map[string]any{"linkwarden_url": "http://linkwarden.example.com"}, "missing linkwarden_token", 0},
		{"token only", map[string]any{"linkwarden_token": "tok"}, "missing linkwarden_url", 0},
		{"tag only", map[string]any{"linkwarden_tag": "kindle"}, "missing linkwarden_url, linkwarden_token", 0},
		{"max only", map[string]any{"linkwarden_max": 5}, "missing linkwarden_url, linkwarden_token", 0},
		{"bad scheme", map[string]any{
			"linkwarden_url": "ftp://x", "linkwarden_token": "tok",
		}, "must be http or https", 0},
		{"max too high", map[string]any{
			"linkwarden_url": "http://x", "linkwarden_token": "tok", "linkwarden_max": 51,
		}, "linkwarden_max must be between 1 and 50", 0},
		{"max minimum", map[string]any{
			"linkwarden_url": "http://x", "linkwarden_token": "tok", "linkwarden_max": 1,
		}, "", 1},
		{"duplicate tags", map[string]any{
			"linkwarden_url": "http://x", "linkwarden_token": "tok",
			"linkwarden_tag": "kindle", "linkwarden_completed_tag": "KINDLE",
		}, "must be distinct", 0},
		{"custom tags", map[string]any{
			"linkwarden_url": "http://x", "linkwarden_token": "tok",
			"linkwarden_tag": "g", "linkwarden_skipped_tag": "s", "linkwarden_completed_tag": "c",
			"linkwarden_max": 3,
		}, "", 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := validConfig()
			for key, value := range tt.fields {
				raw[key] = value
			}
			cfg, err := loadConfig(writeConfigFile(t, raw))
			if tt.wantErr != "" {
				if err == nil {
					t.Fatal("loadConfig succeeded, want an error")
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("error = %q, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("loadConfig: %v", err)
			}
			if cfg.LinkwardenMax != tt.max {
				t.Errorf("LinkwardenMax = %d, want %d", cfg.LinkwardenMax, tt.max)
			}
			if tt.name == "url and token" {
				if cfg.LinkwardenTag != "kindle" || cfg.LinkwardenSkippedTag != "kindle-skipped" ||
					cfg.LinkwardenCompletedTag != "kindle-completed" {
					t.Errorf("tags = %q/%q/%q, want the defaults",
						cfg.LinkwardenTag, cfg.LinkwardenSkippedTag, cfg.LinkwardenCompletedTag)
				}
			}
		})
	}
}

func TestLinkwardenSweepDryRunNoWrites(t *testing.T) {
	hits := 0
	articles := articleServer(t, &hits)
	links := []lwLink{
		linkFixture(1, articles.URL+"/article", lwTag{ID: 7, Name: "kindle"}),
		linkFixture(2, articles.URL+"/article/2", lwTag{ID: 8, Name: "reading"}),
		linkFixture(3, articles.URL+"/thin", lwTag{ID: 8, Name: "reading"}),
		linkFixture(4, "https://twitter.com/x/status/1"),
		linkFixture(5, articles.URL+"/boom"),
	}
	fake := newFakeLinkwarden([]lwTag{{ID: 7, Name: "kindle"}, {ID: 8, Name: "reading"}}, links)
	srv := httptest.NewServer(fake.handler(t))
	defer srv.Close()

	var logBuf strings.Builder
	if err := runLinkwardenSweep(lwConfig(srv.URL), &logger{buf: &logBuf}, false); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if n := fake.updateCount(); n != 0 {
		t.Errorf("dry run made %d tag updates, want none", n)
	}
	if len(fake.postBodies) != 0 {
		t.Errorf("dry run created tags: %v", fake.postBodies)
	}
	out := logBuf.String()
	for _, want := range []string{"scanned=5", "candidates=4", "readable=1", "skipped=2", "transient=1"} {
		if !strings.Contains(out, want) {
			t.Errorf("report missing %q:\n%s", want, out)
		}
	}
	if !strings.Contains(out, "no tags changed (dry run)") {
		t.Errorf("report does not say it was a dry run:\n%s", out)
	}
}

func TestLinkwardenSweepApply(t *testing.T) {
	hits := 0
	articles := articleServer(t, &hits)
	links := []lwLink{
		linkFixture(1, articles.URL+"/article", lwTag{ID: 8, Name: "reading"}),
		linkFixture(2, articles.URL+"/thin", lwTag{ID: 8, Name: "reading"}),
		linkFixture(3, articles.URL+"/boom"),
		linkFixture(4, articles.URL+"/article/4", lwTag{ID: 7, Name: "kindle"}),
	}
	fake := newFakeLinkwarden([]lwTag{{ID: 7, Name: "kindle"}, {ID: 8, Name: "reading"}}, links)
	srv := httptest.NewServer(fake.handler(t))
	defer srv.Close()

	if err := runLinkwardenSweep(lwConfig(srv.URL), &logger{buf: io.Discard}, true); err != nil {
		t.Fatalf("sweep apply: %v", err)
	}
	if n := fake.updateCount(); n != 2 {
		t.Fatalf("updates = %d, want readable and thin only", n)
	}
	readable, ok := fake.updateFor(1)
	if !ok || strings.Join(tagNames(readable.Tags), ",") != "reading,kindle" {
		t.Errorf("readable tags = %v, want reading plus kindle", tagNames(readable.Tags))
	}
	thin, ok := fake.updateFor(2)
	if !ok || strings.Join(tagNames(thin.Tags), ",") != "reading,kindle-skipped" {
		t.Errorf("thin tags = %v, want reading plus kindle-skipped", tagNames(thin.Tags))
	}
	if _, ok := fake.updateFor(4); ok {
		t.Error("sweep retagged a link that already carried a kindle tag")
	}
}

func TestRunRejectsBothSweepFlags(t *testing.T) {
	err := run(filepath.Join(t.TempDir(), "missing.json"), options{lwSweep: true, lwSweepApply: true})
	if err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("error = %v, want the mutually-exclusive guard", err)
	}
}
