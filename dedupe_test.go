package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var (
	stateTitleRE = regexp.MustCompile(`(?m)^\[(\d+)\] Title: (.*)$`)
	statePairRE  = regexp.MustCompile(`\[(\d+)\] and \[(\d+)\]`)
)

func decisionScoreForTitles(a, b string) float64 {
	a, b = strings.ToLower(a), strings.ToLower(b)
	if strings.Contains(a, "meta") && strings.Contains(b, "meta") &&
		strings.Contains(a, "glasses") && strings.Contains(b, "glasses") {
		return 0.97
	}
	if strings.Contains(a, "hackintosh") && strings.Contains(b, "hackintosh") {
		return 0.94
	}
	return 0.02
}

func answerDecisionRequest(t *testing.T, req decisionRequest) decisionResponse {
	t.Helper()
	titles := map[int]string{}
	for _, m := range stateTitleRE.FindAllStringSubmatch(req.State, -1) {
		n, _ := strconv.Atoi(m[1])
		titles[n] = m[2]
	}
	answers := make(map[string]decisionAnswer, len(req.Questions))
	for key, q := range req.Questions {
		pair := statePairRE.FindStringSubmatch(q.Instructions)
		if len(pair) != 3 {
			t.Fatalf("question %q instructions missing item pair: %q", key, q.Instructions)
		}
		a, _ := strconv.Atoi(pair[1])
		b, _ := strconv.Atoi(pair[2])
		answers[key] = decisionAnswer{Type: "noul", Noul: decisionScoreForTitles(titles[a], titles[b])}
	}
	return decisionResponse{Answers: answers}
}

func TestDedupeEntriesClustersAndPicksRepresentative(t *testing.T) {
	var mu sync.Mutex
	var requests []decisionRequest
	var gotAuth, gotUA, gotSession string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req decisionRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decoding decision request: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		mu.Lock()
		requests = append(requests, req)
		gotAuth = r.Header.Get("Authorization")
		gotUA = r.Header.Get("User-Agent")
		gotSession = r.Header.Get("x-opencode-session")
		mu.Unlock()
		if err := json.NewEncoder(w).Encode(answerDecisionRequest(t, req)); err != nil {
			t.Errorf("encoding decision response: %v", err)
		}
	}))
	defer srv.Close()

	feeds := map[int64]apiFeed{
		1: {ID: 1, Title: "Hacker News", SiteURL: "https://news.ycombinator.com"},
		2: {ID: 2, Title: "The Register", SiteURL: "https://www.theregister.com"},
		3: {ID: 3, Title: "The Verge", SiteURL: "https://www.theverge.com"},
		4: {ID: 4, Title: "Jeff Geerling", SiteURL: "https://www.jeffgeerling.com"},
		5: {ID: 5, Title: "Rust Blog", SiteURL: "https://blog.rust-lang.org"},
		6: {ID: 6, Title: "Lobsters", SiteURL: "https://lobste.rs"},
	}
	base := time.Date(2026, 12, 25, 1, 0, 0, 0, time.UTC)
	entries := []apiEntry{
		{ID: 10, FeedID: 1, URL: "https://news.ycombinator.com/item?id=101",
			Title: "Dutch court bans Meta glasses in the Netherlands", Content: "<p>short HN post</p>", PublishedAt: base},
		{ID: 11, FeedID: 2, URL: "https://www.theregister.com/2026/12/25/meta-glasses-ban/",
			Title: "Dutch court bans Meta 'pervert glasses'", Content: "<p>" + strings.Repeat("Register report ", 20) + "</p>", PublishedAt: base},
		{ID: 12, FeedID: 3, URL: "https://www.theverge.com/news/meta-glasses-netherlands",
			Title: "Meta ordered to stop selling smart glasses in the Netherlands", Content: "<p>The Verge report here with details.</p>", PublishedAt: base.Add(time.Hour)},
		{ID: 13, FeedID: 1, URL: "https://news.ycombinator.com/item?id=102",
			Title: "Sale of Meta glasses banned in the Netherlands", Content: "<p>another short post</p>", PublishedAt: base.Add(2 * time.Hour)},
		{ID: 14, FeedID: 4, URL: "https://www.jeffgeerling.com/blog/2026/hackintosh",
			Title: "Hackintosh in 2026", Content: "<p>original post</p>", PublishedAt: base},
		{ID: 15, FeedID: 1, URL: "http://jeffgeerling.com/blog/2026/hackintosh/",
			Title: "Hackintosh in 2026", Content: "<p>" + strings.Repeat("HN rehash ", 50) + "</p>", PublishedAt: base.Add(time.Hour)},
		{ID: 16, FeedID: 5, URL: "https://blog.rust-lang.org/2026/12/25/Rust-1.101.0.html",
			Title: "Announcing Rust 1.101.0", Content: "<p>Rust release notes.</p>", PublishedAt: base},
		{ID: 17, FeedID: 6, URL: "https://lobste.rs/s/abc",
			Title: "Rust 1.101.0 released", Content: "<p>Lobsters discussion.</p>", PublishedAt: base},
	}

	log := &logger{buf: &bytes.Buffer{}}
	s := newSummarizer("test-key", log)
	s.decisionEndpoint = srv.URL
	s.retryBase = time.Millisecond
	s.startGap = 0
	s.sleep = func(context.Context, time.Duration) error { return nil }

	kept := s.dedupeEntries(context.Background(), entries, feeds, log)
	wantIDs := []int64{11, 14, 16, 17}
	if len(kept) != len(wantIDs) {
		t.Fatalf("kept = %d entries (%v), want %d entries %v", len(kept), keptTitles(kept), len(wantIDs), wantIDs)
	}
	for i, want := range wantIDs {
		if kept[i].ID != want {
			t.Errorf("kept[%d].ID = %d (%q), want %d", i, kept[i].ID, kept[i].Title, want)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 1 {
		t.Fatalf("decision requests = %d, want 1", len(requests))
	}
	if gotAuth != "Bearer test-key" || gotUA != "kindle-digest/1.0" {
		t.Errorf("auth=%q UA=%q", gotAuth, gotUA)
	}
	if gotSession != "" {
		t.Errorf("unexpected session header on decision request: %q", gotSession)
	}
	if requests[0].Model != decisionModel {
		t.Errorf("decision model = %q, want %q", requests[0].Model, decisionModel)
	}
	if len(requests[0].Questions) == 0 || len(requests[0].Questions) > dedupePairsPerRequest {
		t.Errorf("questions = %d, want 1..%d", len(requests[0].Questions), dedupePairsPerRequest)
	}
	for key, q := range requests[0].Questions {
		if !strings.Contains(q.Instructions, "multi-topic roundup") || !strings.Contains(q.Instructions, "distinct opinion pieces") ||
			!strings.Contains(q.Instructions, "short summary of the other") {
			t.Errorf("question %q missing summary/roundup/opinion guidance: %q", key, q.Instructions)
		}
	}
	logged := log.buf.(*bytes.Buffer).String()
	if !strings.Contains(logged, "dropped 4 duplicate(s), kept 4 of 8 entries") {
		t.Errorf("log missing dedupe summary: %q", logged)
	}
	if !strings.Contains(logged, `dropped "Meta ordered to stop selling smart glasses in the Netherlands"`) {
		t.Errorf("log missing dropped duplicate line: %q", logged)
	}
}

func keptTitles(entries []apiEntry) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.Title
	}
	return out
}

func TestBetterDedupeRepRules(t *testing.T) {
	feed := func(site string) apiFeed {
		return apiFeed{ID: 1, Title: "Feed", SiteURL: site}
	}
	entry := func(id int64, articleURL string, published time.Time) apiEntry {
		return apiEntry{ID: id, URL: articleURL, PublishedAt: published}
	}
	origFeed := feed("https://example.com")
	aggFeed := feed("https://news.ycombinator.com")
	orig := entry(1, "https://example.com/story", time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC))
	nonorig := entry(2, "https://other.org/story", time.Date(2026, 12, 25, 1, 0, 0, 0, time.UTC))
	text := func(n int) string { return strings.Repeat("x", n) }

	for _, tc := range []struct {
		name    string
		origLen int
		other   int
		wantNew bool // true means non-original entry b wins
	}{
		{"much longer full article beats short original summary", 100, 1000, true},
		{"2x but under extra 500 chars keeps original", 400, 800, false},
		{"2x and 500+ extra prefers longer article", 1000, 2000, true},
		{"comparable lengths keep original publisher", 1000, 1500, false},
		{"empty original loses to substantial article", 0, 600, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bWins := betterDedupeRep(nonorig, aggFeed, text(tc.other), orig, origFeed, text(tc.origLen))
			if bWins != tc.wantNew {
				t.Errorf("non-original wins = %v, want %v", bWins, tc.wantNew)
			}
		})
	}

	if !betterDedupeRep(nonorig, aggFeed, text(1000), entry(3, "https://third.org/story", orig.PublishedAt), aggFeed, text(600)) {
		t.Error("longer article lost between two non-original sources")
	}
	earlier := entry(4, "https://other.org/story", time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC))
	if !betterDedupeRep(earlier, aggFeed, text(500), nonorig, aggFeed, text(500)) {
		t.Error("equal-length tie did not pick earlier published entry")
	}
}

func TestDedupeEntriesUnionsSameURLWithoutDecisionCall(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "unexpected", http.StatusInternalServerError)
	}))
	defer srv.Close()

	feeds := map[int64]apiFeed{
		1: {ID: 1, Title: "Publisher", SiteURL: "https://example.com"},
		2: {ID: 2, Title: "Aggregator", SiteURL: "https://news.ycombinator.com"},
	}
	entries := []apiEntry{
		{ID: 1, FeedID: 1, Title: "Original title", URL: "https://example.com/post", Content: "<p>short</p>"},
		{ID: 2, FeedID: 2, Title: "Completely different headline", URL: "http://www.example.com/post/", Content: "<p>longer</p>"},
	}
	log := &logger{buf: &bytes.Buffer{}}
	s := newSummarizer("test-key", log)
	s.decisionEndpoint = srv.URL
	s.startGap = 0

	kept := s.dedupeEntries(context.Background(), entries, feeds, log)
	if calls.Load() != 0 {
		t.Errorf("decision calls = %d, want 0 for identical normalized URL", calls.Load())
	}
	if len(kept) != 1 || kept[0].ID != 1 {
		t.Fatalf("kept = %v, want original publisher entry 1", kept)
	}
	if !strings.Contains(log.buf.(*bytes.Buffer).String(), "dropped 1 duplicate(s), kept 1 of 2 entries") {
		t.Errorf("log missing dedupe summary: %q", log.buf.(*bytes.Buffer).String())
	}
}

func TestDedupeEntriesFailsOpenOnDecisionError(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	defer srv.Close()

	feeds := map[int64]apiFeed{1: {ID: 1, Title: "Feed", SiteURL: "https://example.org"}}
	entries := []apiEntry{
		{ID: 1, FeedID: 1, Title: "Meta glasses ban lands in the Netherlands", Content: "<p>one</p>"},
		{ID: 2, FeedID: 1, Title: "Netherlands bans Meta glasses", Content: "<p>two</p>"},
	}
	log := &logger{buf: &bytes.Buffer{}}
	s := newSummarizer("test-key", log)
	s.decisionEndpoint = srv.URL
	s.retryBase = time.Millisecond
	s.startGap = 0
	s.sleep = func(context.Context, time.Duration) error { return nil }

	kept := s.dedupeEntries(context.Background(), entries, feeds, log)
	if len(kept) != 2 || kept[0].ID != 1 || kept[1].ID != 2 {
		t.Fatalf("kept = %v, want both entries unchanged", kept)
	}
	if calls.Load() != summaryAttempts {
		t.Errorf("decision attempts = %d, want %d", calls.Load(), summaryAttempts)
	}
	if !strings.Contains(log.buf.(*bytes.Buffer).String(), "decision request failed, keeping candidates") {
		t.Errorf("log missing fail-open warning: %q", log.buf.(*bytes.Buffer).String())
	}
}

func TestDedupeEntriesThresholdAndBatchSplit(t *testing.T) {
	entries := []apiEntry{
		{ID: 1, FeedID: 1, Title: "Meta glasses ban lands in the Netherlands", Content: "<p>one</p>"},
		{ID: 2, FeedID: 1, Title: "Netherlands bans Meta glasses", Content: "<p>two</p>"},
	}
	feeds := map[int64]apiFeed{1: {ID: 1, Title: "Feed"}}

	for _, tc := range []struct {
		score float64
		want  int
	}{{0.84, 2}, {0.85, 1}} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req decisionRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decoding request: %v", err)
				return
			}
			answers := map[string]decisionAnswer{}
			for key := range req.Questions {
				answers[key] = decisionAnswer{Type: "noul", Noul: tc.score}
			}
			_ = json.NewEncoder(w).Encode(decisionResponse{Answers: answers})
		}))
		s := newSummarizer("test-key", &logger{buf: io.Discard})
		s.decisionEndpoint = srv.URL
		s.startGap = 0
		s.sleep = func(context.Context, time.Duration) error { return nil }
		kept := s.dedupeEntries(context.Background(), entries, feeds, &logger{buf: io.Discard})
		srv.Close()
		if len(kept) != tc.want {
			t.Errorf("score %.2f kept %d entries, want %d", tc.score, len(kept), tc.want)
		}
	}

	// 10 similar titles produce 45 candidate pairs, which must split into
	// batches of at most dedupePairsPerRequest.
	var requests atomic.Int32
	var maxQuestions atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		var req decisionRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decoding request: %v", err)
			return
		}
		if n := int32(len(req.Questions)); n > maxQuestions.Load() {
			maxQuestions.Store(n)
		}
		answers := map[string]decisionAnswer{}
		for key := range req.Questions {
			answers[key] = decisionAnswer{Type: "noul", Noul: 0}
		}
		_ = json.NewEncoder(w).Encode(decisionResponse{Answers: answers})
	}))
	defer srv.Close()

	entries = nil
	for i := 10; i < 20; i++ {
		entries = append(entries, apiEntry{
			ID: int64(i), FeedID: 1, Title: "Global markets update " + strconv.Itoa(i), Content: "<p>body</p>",
		})
	}
	s := newSummarizer("test-key", &logger{buf: io.Discard})
	s.decisionEndpoint = srv.URL
	s.startGap = 0
	s.sleep = func(context.Context, time.Duration) error { return nil }
	kept := s.dedupeEntries(context.Background(), entries, feeds, &logger{buf: io.Discard})
	if len(kept) != len(entries) {
		t.Errorf("kept = %d, want all %d when answers are 0", len(kept), len(entries))
	}
	if requests.Load() != 2 {
		t.Errorf("requests = %d, want 2 batches for 45 pairs", requests.Load())
	}
	if maxQuestions.Load() > dedupePairsPerRequest {
		t.Errorf("max questions in a request = %d, want <= %d", maxQuestions.Load(), dedupePairsPerRequest)
	}
}
