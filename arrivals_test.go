package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// arrivalsAPI fakes the two Miniflux endpoints the daily sweep uses. The
// after_entry_id page ignores the cursor so tests can force an already-exported
// id back at the client and exercise the manifest dedupe.
type arrivalsAPI struct {
	feeds       []apiFeed
	window      []apiEntry
	arrivals    []apiEntry
	feedEntries []apiEntry

	mu       sync.Mutex
	afterIDs []int64
}

func (a *arrivalsAPI) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		a.mu.Lock()
		defer a.mu.Unlock()

		switch {
		case r.URL.Path == "/v1/feeds":
			_ = json.NewEncoder(w).Encode(a.feeds)
		case r.URL.Path == "/v1/entries":
			q := r.URL.Query()
			if raw := q.Get("after_entry_id"); raw != "" {
				id, err := strconv.ParseInt(raw, 10, 64)
				if err != nil {
					t.Errorf("after_entry_id = %q, want an integer", raw)
				}
				a.afterIDs = append(a.afterIDs, id)
				_ = json.NewEncoder(w).Encode(entriesPage{Total: len(a.arrivals), Entries: a.arrivals})
				return
			}
			_ = json.NewEncoder(w).Encode(entriesPage{Total: len(a.window), Entries: a.window})
		case strings.HasPrefix(r.URL.Path, "/v1/feeds/") && strings.HasSuffix(r.URL.Path, "/entries"):
			_ = json.NewEncoder(w).Encode(entriesPage{Total: len(a.feedEntries), Entries: a.feedEntries})
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

func (a *arrivalsAPI) sweepBaselines() []int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]int64(nil), a.afterIDs...)
}

// seedManifest writes a pre-existing real run manifest so the sweep has a
// baseline. seedBackfillManifest writes one reconstructed after the fact.
func seedManifest(t *testing.T, out string, maxEntryID int64, ids ...int64) {
	t.Helper()
	seedManifestMode(t, out, "send", maxEntryID, ids...)
}

func seedBackfillManifest(t *testing.T, out string, maxEntryID int64, ids ...int64) {
	t.Helper()
	seedManifestMode(t, out, "backfill", maxEntryID, ids...)
}

func seedManifestMode(t *testing.T, out, mode string, maxEntryID int64, ids ...int64) {
	t.Helper()
	_, err := writeRunManifest(out, runManifest{
		CreatedAt:  time.Now().Add(-time.Hour),
		Title:      "seed",
		Mode:       mode,
		MaxEntryID: maxEntryID,
		Parts:      []manifestPart{{File: "seed.epub", Entries: append([]int64{}, ids...), Feeds: []string{}}},
	})
	if err != nil {
		t.Fatalf("writing seed manifest: %v", err)
	}
}

// runDaily runs a plain daily digest over the fake API and returns the run's
// result, the API and the manifest it wrote.
func runDaily(t *testing.T, maxEntryID int64, ids []int64, window, arrivals []apiEntry) (*runResult, *arrivalsAPI, runManifest) {
	t.Helper()
	out := t.TempDir()
	if maxEntryID > 0 || len(ids) > 0 {
		seedManifest(t, out, maxEntryID, ids...)
	}
	return runDailyIn(t, out, window, arrivals)
}

// runDailyIn is runDaily over an output dir the caller has already seeded.
func runDailyIn(t *testing.T, out string, window, arrivals []apiEntry) (*runResult, *arrivalsAPI, runManifest) {
	t.Helper()
	api := &arrivalsAPI{
		feeds:    []apiFeed{{ID: 42, Title: "Example Feed"}},
		window:   window,
		arrivals: arrivals,
	}
	srv := httptest.NewServer(api.handler(t))
	t.Cleanup(srv.Close)

	cfg := &Config{MinifluxURL: srv.URL, MinifluxAPIKey: "secret", OutputDir: out, MaxPartBytes: defaultMaxPartBytes}
	result, err := runDigest(cfg, &logger{buf: io.Discard}, time.Now(), options{})
	if err != nil {
		t.Fatalf("runDigest: %v", err)
	}

	digests := recentDigests(out, maxRecentDigests)
	if len(digests) == 0 {
		t.Fatal("daily run wrote no manifest")
	}
	m, err := loadRunManifest(out, digests[0].ID)
	if err != nil {
		t.Fatalf("loadRunManifest: %v", err)
	}
	return result, api, *m
}

func manifestIDs(m runManifest) []int64 {
	var ids []int64
	for _, p := range m.Parts {
		ids = append(ids, p.Entries...)
	}
	return ids
}

func hasID(ids []int64, want int64) bool {
	for _, id := range ids {
		if id == want {
			return true
		}
	}
	return false
}

func countID(ids []int64, want int64) int {
	n := 0
	for _, id := range ids {
		if id == want {
			n++
		}
	}
	return n
}

func TestFetchEntriesAfterIDPagination(t *testing.T) {
	var afterIDs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/entries" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		q := r.URL.Query()
		if got := q.Get("limit"); got != "100" {
			t.Errorf("limit = %q, want 100", got)
		}
		after := q.Get("after_entry_id")
		afterIDs = append(afterIDs, after)
		w.Header().Set("Content-Type", "application/json")
		switch after {
		case "0":
			page := make([]apiEntry, 0, minifluxPageSize)
			for i := 1; i <= minifluxPageSize; i++ {
				page = append(page, apiEntry{ID: int64(i)})
			}
			_ = json.NewEncoder(w).Encode(entriesPage{Total: 103, Entries: page})
		case "100":
			_ = json.NewEncoder(w).Encode(entriesPage{Total: 103, Entries: []apiEntry{
				{ID: 101}, {ID: 102}, {ID: 103},
			}})
		default:
			t.Errorf("unexpected after_entry_id %q", after)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	entries, err := newMinifluxClient(srv.URL, "secret").fetchEntriesAfterID(context.Background(), 0)
	if err != nil {
		t.Fatalf("fetchEntriesAfterID: %v", err)
	}
	if len(entries) != 103 {
		t.Fatalf("entries = %d, want 103", len(entries))
	}
	if len(afterIDs) != 2 || afterIDs[0] != "0" || afterIDs[1] != "100" {
		t.Errorf("after_entry_id sequence = %v, want [0 100]", afterIDs)
	}
}

func TestLateArrivalsIncludeWithinGrace(t *testing.T) {
	now := time.Now().In(digestLocation)
	late := apiEntry{ID: 1262, FeedID: 42, Title: "Stranded", Content: "<p>late</p>", PublishedAt: now.Add(-30 * time.Hour)}

	result, api, m := runDaily(t, 1261, []int64{1261}, nil, []apiEntry{late})
	if result.Entries != 1 {
		t.Fatalf("entries = %d, want 1 late arrival", result.Entries)
	}
	if !hasID(manifestIDs(m), 1262) {
		t.Errorf("manifest entries = %v, want 1262", manifestIDs(m))
	}
	if got := api.sweepBaselines(); len(got) != 1 || got[0] != 1261 {
		t.Errorf("after_entry_id calls = %v, want [1261]", got)
	}
}

func TestLateArrivalsExcludeOlderThanGrace(t *testing.T) {
	now := time.Now().In(digestLocation)
	window := []apiEntry{{ID: 1001, FeedID: 42, Title: "Window", Content: "<p>window</p>", PublishedAt: now.Add(-2 * time.Hour)}}
	tooOld := apiEntry{ID: 1262, FeedID: 42, Title: "Too old", Content: "<p>old</p>", PublishedAt: now.Add(-50 * time.Hour)}

	result, _, m := runDaily(t, 1261, []int64{1261}, window, []apiEntry{tooOld})
	if result.Entries != 1 {
		t.Fatalf("entries = %d, want only the window entry", result.Entries)
	}
	if hasID(manifestIDs(m), 1262) {
		t.Errorf("manifest entries = %v, must not include the out-of-grace arrival", manifestIDs(m))
	}
}

func TestLateArrivalsExcludeExportedIDs(t *testing.T) {
	now := time.Now().In(digestLocation)
	window := []apiEntry{{ID: 1001, FeedID: 42, Title: "Window", Content: "<p>window</p>", PublishedAt: now.Add(-2 * time.Hour)}}
	// The fake API returns 900 even though it is at the baseline; the manifest
	// dedupe is the belt-and-braces guard.
	exported := apiEntry{ID: 900, FeedID: 42, Title: "Already exported", Content: "<p>again</p>", PublishedAt: now.Add(-3 * time.Hour)}

	result, _, m := runDaily(t, 900, []int64{900}, window, []apiEntry{exported})
	if result.Entries != 1 {
		t.Fatalf("entries = %d, want only the window entry", result.Entries)
	}
	if countID(manifestIDs(m), 900) != 0 {
		t.Errorf("manifest entries = %v, must not repeat exported id 900", manifestIDs(m))
	}
}

func TestLateArrivalsWindowEntryNotDuplicated(t *testing.T) {
	now := time.Now().In(digestLocation)
	window := []apiEntry{{ID: 1001, FeedID: 42, Title: "Window", Content: "<p>window</p>", PublishedAt: now.Add(-2 * time.Hour)}}
	rearrival := apiEntry{ID: 1001, FeedID: 42, Title: "Window again", Content: "<p>dup</p>", PublishedAt: now.Add(-2 * time.Hour)}

	result, _, m := runDaily(t, 900, []int64{900}, window, []apiEntry{rearrival})
	if result.Entries != 1 {
		t.Fatalf("entries = %d, want 1 (arrival in the window must not duplicate)", result.Entries)
	}
	if countID(manifestIDs(m), 1001) != 1 {
		t.Errorf("manifest entries = %v, want id 1001 exactly once", manifestIDs(m))
	}
}

func TestManifestBaseline(t *testing.T) {
	out := t.TempDir()
	// Newest manifest records max_entry_id explicitly.
	seedManifest(t, out, 60, 11, 12)
	// Older manual manifest has no max_entry_id; its entry ids are the fallback.
	if _, err := writeRunManifest(out, runManifest{
		CreatedAt: time.Now().Add(-48 * time.Hour),
		Title:     "manual",
		Mode:      "manual",
		Parts:     []manifestPart{{File: "old.epub", Entries: []int64{10, 50}, Feeds: []string{}}},
	}); err != nil {
		t.Fatalf("writing fallback manifest: %v", err)
	}

	baseline, seen := manifestBaseline(out)
	if baseline != 60 {
		t.Errorf("baseline = %d, want 60", baseline)
	}
	for _, id := range []int64{10, 11, 12, 50} {
		if !seen[id] {
			t.Errorf("seen is missing id %d: %v", id, seen)
		}
	}
}

func TestManifestBaselineIgnoresBackfillManifests(t *testing.T) {
	out := t.TempDir()
	seedManifest(t, out, 1261, 1261)
	seedBackfillManifest(t, out, 1265, 1262, 1264, 1265)

	baseline, seen := manifestBaseline(out)
	if baseline != 1261 {
		t.Errorf("baseline = %d, want 1261 (backfill manifest ignored)", baseline)
	}
	if !seen[1261] {
		t.Error("seen is missing the real run's id 1261")
	}
	for _, id := range []int64{1262, 1264, 1265} {
		if seen[id] {
			t.Errorf("backfill-only id %d counted as exported", id)
		}
	}
}

func TestLateArrivalsIgnoreBackfillOnlyIDs(t *testing.T) {
	now := time.Now().In(digestLocation)
	out := t.TempDir()
	seedManifest(t, out, 1261, 1261)
	seedBackfillManifest(t, out, 1265, 1262, 1264, 1265)

	window := []apiEntry{{ID: 1001, FeedID: 42, Title: "Window", Content: "<p>window</p>", PublishedAt: now.Add(-2 * time.Hour)}}
	arrivals := []apiEntry{
		{ID: 1262, FeedID: 42, Title: "Backfill claimed one", Content: "<p>late</p>", PublishedAt: now.Add(-30 * time.Hour)},
		{ID: 1264, FeedID: 42, Title: "Backfill claimed two", Content: "<p>late</p>", PublishedAt: now.Add(-28 * time.Hour)},
	}

	result, api, m := runDailyIn(t, out, window, arrivals)
	if result.Entries != 3 {
		t.Fatalf("entries = %d, want 3 (window plus two backfill-claimed arrivals)", result.Entries)
	}
	ids := manifestIDs(m)
	for _, id := range []int64{1262, 1264} {
		if countID(ids, id) != 1 {
			t.Errorf("manifest entries = %v, want id %d exactly once", ids, id)
		}
	}
	if got := api.sweepBaselines(); len(got) != 1 || got[0] != 1261 {
		t.Errorf("after_entry_id calls = %v, want [1261]", got)
	}
}

func TestLateArrivalsSkippedInWindowedAndCollectionModes(t *testing.T) {
	now := time.Now().In(digestLocation)
	since, until := now.Add(-12*time.Hour), now.Add(-6*time.Hour)
	windowEntry := apiEntry{ID: 1001, FeedID: 42, Title: "In window", Content: "<p>window</p>", PublishedAt: now.Add(-8 * time.Hour)}
	recentArrival := apiEntry{ID: 1262, FeedID: 42, Title: "Late", Content: "<p>late</p>", PublishedAt: now.Add(-10 * time.Hour)}

	out := t.TempDir()
	seedManifest(t, out, 1261, 1261)
	api := &arrivalsAPI{
		feeds:       []apiFeed{{ID: 42, Title: "Example Feed"}},
		window:      []apiEntry{windowEntry},
		feedEntries: []apiEntry{windowEntry},
		arrivals:    []apiEntry{recentArrival},
	}
	srv := httptest.NewServer(api.handler(t))
	defer srv.Close()
	cfg := &Config{MinifluxURL: srv.URL, MinifluxAPIKey: "secret", OutputDir: out, MaxPartBytes: defaultMaxPartBytes}

	for i := 0; i < 2; i++ {
		result, err := runDigest(cfg, &logger{buf: io.Discard}, time.Now(), options{sinceTime: since, untilTime: until})
		if err != nil {
			t.Fatalf("windowed run %d: %v", i+1, err)
		}
		if result.Entries != 1 {
			t.Errorf("windowed run %d entries = %d, want 1 (same-window re-run keeps the window entry)",
				i+1, result.Entries)
		}
	}

	result, err := runCollection(cfg, &logger{buf: io.Discard}, time.Now(), options{feed: "42", limit: 5})
	if err != nil {
		t.Fatalf("runCollection: %v", err)
	}
	if result.Entries != 1 {
		t.Errorf("collection entries = %d, want 1", result.Entries)
	}
	if got := api.sweepBaselines(); len(got) != 0 {
		t.Errorf("windowed/collection runs swept with after_entry_id = %v, want none", got)
	}
}

func TestManifestMaxEntryIDRoundTrip(t *testing.T) {
	out := t.TempDir()
	parts := []*part{{path: filepath.Join(out, "digest.epub"), entries: []*preparedEntry{
		{ID: 11}, {ID: 40}, {ID: -1_000_000},
	}}}
	if err := recordRunManifest(&Config{OutputDir: out}, "Daily Digest", "send", time.Time{}, time.Time{}, parts); err != nil {
		t.Fatalf("recordRunManifest: %v", err)
	}

	digests := recentDigests(out, maxRecentDigests)
	if len(digests) != 1 {
		t.Fatalf("digests = %d, want 1", len(digests))
	}
	path := filepath.Join(out, runsDirName, digests[0].ID+".json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading manifest: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("manifest JSON: %v", err)
	}
	if got, ok := raw["max_entry_id"]; !ok || fmt.Sprint(got) != "40" {
		t.Errorf("manifest max_entry_id = %v (present=%v), want 40", got, ok)
	}

	m, err := loadRunManifest(out, digests[0].ID)
	if err != nil {
		t.Fatalf("loadRunManifest: %v", err)
	}
	if m.MaxEntryID != 40 {
		t.Errorf("loaded max_entry_id = %d, want 40 (email ids never count)", m.MaxEntryID)
	}
	baseline, _ := manifestBaseline(out)
	if baseline != 40 {
		t.Errorf("baseline = %d, want 40", baseline)
	}
}
