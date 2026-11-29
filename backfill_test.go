package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"
)

func TestBackfillManifestsSkipsExistingAndPages(t *testing.T) {
	out := t.TempDir()
	existing := time.Date(2026, 11, 27, 6, 45, 0, 0, digestLocation)
	if _, err := writeRunManifest(out, runManifest{
		CreatedAt: existing,
		Title:     "Daily Digest - 27 Nov 2026",
		Mode:      "send",
		Since:     manifestTime(existing.Add(-24 * time.Hour)),
		Until:     manifestTime(existing),
		Parts:     []manifestPart{{File: "old.epub", Entries: []int64{1}}},
	}); err != nil {
		t.Fatalf("writing existing manifest: %v", err)
	}

	writeDateDir(t, out, "2026-11-27", "a.epub", "b.epub")
	writeDateDir(t, out, "2026-11-28", "c.epub")
	writeDateDir(t, out, "2026-11-29", "notes.txt")

	var mu sync.Mutex
	var queries []url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/entries" {
			t.Errorf("unexpected path %q", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		mu.Lock()
		queries = append(queries, q)
		mu.Unlock()

		offset, _ := strconv.Atoi(q.Get("offset"))
		const total = 250
		size := min(minifluxPageSize, total-offset)
		entries := make([]apiEntry, 0, size)
		for i := 0; i < size; i++ {
			entries = append(entries, apiEntry{ID: int64(offset + i + 1)})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(entriesPage{Total: total, Entries: entries})
	}))
	defer srv.Close()

	client := newMinifluxClient(srv.URL, "secret")
	n, err := backfillManifests(context.Background(), out, client, &logger{})
	if err != nil {
		t.Fatalf("backfillManifests: %v", err)
	}
	if n != 1 {
		t.Errorf("backfilled %d dates, want 1", n)
	}

	mu.Lock()
	gotQueries := append([]url.Values(nil), queries...)
	mu.Unlock()
	if len(gotQueries) != 3 {
		t.Fatalf("requests = %d, want 3 pages (100+100+50)", len(gotQueries))
	}
	since := time.Date(2026, 11, 28, 6, 45, 0, 0, digestLocation)
	until := since.AddDate(0, 0, 1)
	for i, q := range gotQueries {
		if q.Get("published_after") != strconv.FormatInt(since.Unix(), 10) {
			t.Errorf("page %d published_after = %q, want %d", i, q.Get("published_after"), since.Unix())
		}
		if q.Get("published_before") != strconv.FormatInt(until.Unix(), 10) {
			t.Errorf("page %d published_before = %q, want %d", i, q.Get("published_before"), until.Unix())
		}
		if q.Get("limit") != "100" {
			t.Errorf("page %d limit = %q, want 100", i, q.Get("limit"))
		}
		if want := strconv.Itoa(i * 100); q.Get("offset") != want {
			t.Errorf("page %d offset = %q, want %s", i, q.Get("offset"), want)
		}
	}

	digests := recentDigests(out, maxRecentDigests)
	if len(digests) != 2 {
		t.Fatalf("digests = %d, want the existing one plus one backfill", len(digests))
	}
	byDate := map[string]digestInfo{}
	for _, d := range digests {
		byDate[d.CreatedAt.In(digestLocation).Format("2006-01-02")] = d
	}
	if _, ok := byDate["2026-11-29"]; ok {
		t.Error("a directory without EPUBs was backfilled")
	}
	d, ok := byDate["2026-11-28"]
	if !ok {
		t.Fatal("no manifest for 2026-11-28")
	}
	m, err := loadRunManifest(out, d.ID)
	if err != nil {
		t.Fatalf("loadRunManifest: %v", err)
	}
	if m.Mode != "backfill" {
		t.Errorf("mode = %q, want backfill", m.Mode)
	}
	if m.Kind != kindBackfill {
		t.Errorf("kind = %q, want %q", m.Kind, kindBackfill)
	}
	if m.Title != "Daily Digest - 2026-11-28" {
		t.Errorf("title = %q, want Daily Digest - 2026-11-28", m.Title)
	}
	if m.Since != manifestTime(since) || m.Until != manifestTime(until) {
		t.Errorf("window = [%s, %s), want [%s, %s)", m.Since, m.Until, manifestTime(since), manifestTime(until))
	}
	if len(m.Parts) != 1 {
		t.Fatalf("parts = %d, want 1", len(m.Parts))
	}
	if m.Parts[0].File != "c.epub" {
		t.Errorf("part file = %q, want c.epub", m.Parts[0].File)
	}
	if len(m.Parts[0].Entries) != 250 {
		t.Errorf("entries = %d, want 250 across pages", len(m.Parts[0].Entries))
	}
	if len(m.Parts[0].Feeds) != 0 || m.Parts[0].EmailCount != 0 {
		t.Errorf("backfill part = %+v, want empty feeds and email_count 0", m.Parts[0])
	}

	// A second run must not rewrite or re-query anything.
	mu.Lock()
	before := len(queries)
	mu.Unlock()
	n, err = backfillManifests(context.Background(), out, client, &logger{})
	if err != nil || n != 0 {
		t.Fatalf("second backfill = %d, %v; want 0, nil", n, err)
	}
	mu.Lock()
	after := len(queries)
	mu.Unlock()
	if after != before {
		t.Errorf("second run made %d extra requests, want 0", after-before)
	}
}

func writeDateDir(t *testing.T, out, date string, files ...string) {
	t.Helper()
	dir := filepath.Join(out, date)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	for _, name := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
}

func TestBackfillManifestsMissingOutputDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	n, err := backfillManifests(context.Background(), dir, newMinifluxClient("http://127.0.0.1:1", "x"), &logger{})
	if err != nil || n != 0 {
		t.Fatalf("backfill on missing output dir = %d, %v; want 0, nil", n, err)
	}
}

func TestMarkedStateRoundTrip(t *testing.T) {
	out := t.TempDir()
	id, err := writeRunManifest(out, testManifest(time.Now()))
	if err != nil {
		t.Fatalf("writeRunManifest: %v", err)
	}

	if st, err := loadMarkedState(out, id); err != nil || st != nil {
		t.Fatalf("unmarked load = %+v, %v; want nil, nil", st, err)
	}

	markedAt := time.Date(2026, 11, 28, 15, 4, 5, 0, digestLocation)
	if err := writeMarkedState(out, id, markedState{
		MarkedAt: markedAt,
		Entries:  3,
		Parts:    map[string]int{"0": 2, "1": 1},
	}); err != nil {
		t.Fatalf("writeMarkedState: %v", err)
	}
	st, err := loadMarkedState(out, id)
	if err != nil {
		t.Fatalf("loadMarkedState: %v", err)
	}
	if !st.MarkedAt.Equal(markedAt) || st.Entries != 3 || st.Parts["0"] != 2 || st.Parts["1"] != 1 {
		t.Errorf("marked state = %+v, want the written values", st)
	}

	if _, err := loadMarkedState(out, "../escape"); err == nil {
		t.Error("loadMarkedState accepted a traversal id")
	}
	if err := writeMarkedState(out, "../escape", markedState{}); err == nil {
		t.Error("writeMarkedState accepted a traversal id")
	}
}

func TestPruneManifestsDeletesMarkedSidecar(t *testing.T) {
	out := t.TempDir()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	oldID, err := writeRunManifest(out, testManifest(now.Add(-31*24*time.Hour)))
	if err != nil {
		t.Fatalf("old write: %v", err)
	}
	newID, err := writeRunManifest(out, testManifest(now.Add(-24*time.Hour)))
	if err != nil {
		t.Fatalf("new write: %v", err)
	}
	for _, id := range []string{oldID, newID} {
		if err := writeMarkedState(out, id, markedState{MarkedAt: now, Entries: 1, Parts: map[string]int{"0": 1}}); err != nil {
			t.Fatalf("sidecar %s: %v", id, err)
		}
	}

	removed, err := pruneManifests(out, now)
	if err != nil || removed != 1 {
		t.Fatalf("prune = %d, %v; want 1, nil", removed, err)
	}
	for _, name := range []string{oldID + ".json", oldID + ".marked.json"} {
		if _, err := os.Stat(filepath.Join(out, runsDirName, name)); !os.IsNotExist(err) {
			t.Errorf("old file %s still exists: %v", name, err)
		}
	}
	for _, name := range []string{newID + ".json", newID + ".marked.json"} {
		if _, err := os.Stat(filepath.Join(out, runsDirName, name)); err != nil {
			t.Errorf("recent file %s was removed: %v", name, err)
		}
	}
}

func TestRecentDigestsIgnoresSidecars(t *testing.T) {
	out := t.TempDir()
	id, err := writeRunManifest(out, testManifest(time.Now()))
	if err != nil {
		t.Fatalf("writeRunManifest: %v", err)
	}
	if err := writeMarkedState(out, id, markedState{MarkedAt: time.Now(), Entries: 1, Parts: map[string]int{"0": 1}}); err != nil {
		t.Fatalf("writeMarkedState: %v", err)
	}
	digests := recentDigests(out, maxRecentDigests)
	if len(digests) != 1 || digests[0].ID != id {
		t.Fatalf("digests = %+v, want only %q", digests, id)
	}
	if digests[0].Marked == nil || digests[0].Marked.Entries != 1 {
		t.Errorf("marked info = %+v, want one marked entry", digests[0].Marked)
	}
	if digests[0].Parts[0].Marked != 1 {
		t.Errorf("part marked = %d, want 1", digests[0].Parts[0].Marked)
	}
}
