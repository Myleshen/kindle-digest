package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testManifest(created time.Time) runManifest {
	parts := []*part{
		{
			path: "/tmp/Daily Digest - 28 Nov 2026, Part 1.epub",
			entries: []*preparedEntry{
				{ID: 11, FeedTitle: "Alpha"},
				{ID: 12, FeedTitle: "Beta"},
				{ID: -1_000_000, FeedTitle: "TLDR"},
			},
		},
		{
			path:    "/tmp/Daily Digest - 28 Nov 2026, Part 2.epub",
			entries: []*preparedEntry{{ID: 13, FeedTitle: "Alpha"}},
		},
	}
	return runManifest{
		CreatedAt: created,
		Title:     "Daily Digest - 28 Nov 2026",
		Mode:      "generate-only",
		Since:     created.Add(-24 * time.Hour).Format(time.RFC3339),
		Until:     created.Format(time.RFC3339),
		Parts:     manifestParts(parts),
	}
}

func TestRunManifestRoundTrip(t *testing.T) {
	out := t.TempDir()
	created := time.Date(2026, 11, 28, 6, 45, 0, 0, digestLocation)
	m := testManifest(created)

	id, err := writeRunManifest(out, m)
	if err != nil {
		t.Fatalf("writeRunManifest: %v", err)
	}
	path := filepath.Join(out, runsDirName, id+".json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading written manifest: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("manifest is not valid JSON: %v", err)
	}
	for _, key := range []string{"created_at", "title", "mode", "since", "until", "parts"} {
		if _, ok := raw[key]; !ok {
			t.Errorf("manifest JSON is missing %q", key)
		}
	}

	got, err := loadRunManifest(out, id)
	if err != nil {
		t.Fatalf("loadRunManifest: %v", err)
	}
	if !got.CreatedAt.Equal(created) || got.Title != m.Title || got.Mode != m.Mode ||
		got.Since != m.Since || got.Until != m.Until {
		t.Errorf("round-trip header = %+v, want %+v", got, m)
	}
	if len(got.Parts) != 2 {
		t.Fatalf("parts = %d, want 2", len(got.Parts))
	}
	if fmt.Sprint(got.Parts[0].Entries) != "[11 12]" {
		t.Errorf("part 1 entries = %v, want [11 12]", got.Parts[0].Entries)
	}
	if got.Parts[0].EmailCount != 1 {
		t.Errorf("part 1 email_count = %d, want 1", got.Parts[0].EmailCount)
	}
	if strings.Join(got.Parts[0].Feeds, ",") != "Alpha,Beta,TLDR" {
		t.Errorf("part 1 feeds = %v, want Alpha,Beta,TLDR", got.Parts[0].Feeds)
	}
	if len(got.Parts[1].Entries) != 1 || got.Parts[1].Entries[0] != 13 {
		t.Errorf("part 2 entries = %v, want [13]", got.Parts[1].Entries)
	}
}

func TestWriteRunManifestUniqueIDs(t *testing.T) {
	out := t.TempDir()
	created := time.Date(2026, 11, 28, 6, 45, 0, 0, time.UTC)
	first, err := writeRunManifest(out, testManifest(created))
	if err != nil {
		t.Fatalf("first write: %v", err)
	}
	second, err := writeRunManifest(out, testManifest(created))
	if err != nil {
		t.Fatalf("second write: %v", err)
	}
	if first == second {
		t.Errorf("same-second manifests share id %q", first)
	}
}

func TestPruneManifests(t *testing.T) {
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
	oldPath := filepath.Join(out, runsDirName, oldID+".json")
	if err := os.Chtimes(oldPath, now.Add(-31*24*time.Hour), now.Add(-31*24*time.Hour)); err != nil {
		t.Fatalf("chtimes: %v", err)
	}

	removed, err := pruneManifests(out, now)
	if err != nil {
		t.Fatalf("pruneManifests: %v", err)
	}
	if removed != 1 {
		t.Errorf("removed = %d, want 1", removed)
	}
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Errorf("old manifest still exists: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, runsDirName, newID+".json")); err != nil {
		t.Errorf("recent manifest was removed: %v", err)
	}
}

func TestPruneManifestsMissingDir(t *testing.T) {
	removed, err := pruneManifests(t.TempDir(), time.Now())
	if err != nil || removed != 0 {
		t.Fatalf("prune on missing runs dir = %d, %v; want 0, nil", removed, err)
	}
}

func TestManifestPathTraversal(t *testing.T) {
	out := t.TempDir()
	id, err := writeRunManifest(out, testManifest(time.Now()))
	if err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	if _, err := loadRunManifest(out, id); err != nil {
		t.Errorf("valid manifest id failed: %v", err)
	}
	for _, bad := range []string{"", ".", "..", "../secret", "a/b", `a\b`, "/etc/passwd", id + ".json"} {
		if _, err := loadRunManifest(out, bad); err == nil {
			t.Errorf("loadRunManifest(%q) succeeded, want a traversal error", bad)
		}
	}

	outside := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(outside, []byte(`{}`), 0o600); err != nil {
		t.Fatalf("writing outside file: %v", err)
	}
	link := filepath.Join(out, runsDirName, "escape.json")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := loadRunManifest(out, "escape"); err == nil {
		t.Error("symlink escaping runs directory was followed")
	}
}

func TestDigestRunWritesManifest(t *testing.T) {
	feedID := int64(42)
	entries := []apiEntry{
		{ID: 501, FeedID: feedID, Title: "One", Content: "<p>one</p>", PublishedAt: time.Now().Add(-time.Hour)},
		{ID: 502, FeedID: feedID, Title: "Two", Content: "<p>two</p>", PublishedAt: time.Now().Add(-2 * time.Hour)},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/feeds":
			_ = json.NewEncoder(w).Encode([]apiFeed{{ID: feedID, Title: "Example Feed"}})
		case "/v1/entries":
			_ = json.NewEncoder(w).Encode(entriesPage{Total: len(entries), Entries: entries})
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}))
	defer srv.Close()

	cfg := &Config{MinifluxURL: srv.URL, MinifluxAPIKey: "secret", OutputDir: t.TempDir(), MaxPartBytes: defaultMaxPartBytes}
	if _, err := runDigest(cfg, &logger{}, time.Now(), options{}); err != nil {
		t.Fatalf("runDigest: %v", err)
	}

	digests := recentDigests(cfg.OutputDir, maxRecentDigests)
	if len(digests) != 1 {
		t.Fatalf("recent digests = %d, want 1", len(digests))
	}
	m, err := loadRunManifest(cfg.OutputDir, digests[0].ID)
	if err != nil {
		t.Fatalf("loadRunManifest: %v", err)
	}
	if len(m.Parts) != 1 {
		t.Fatalf("parts = %d, want 1", len(m.Parts))
	}
	if fmt.Sprint(m.Parts[0].Entries) != "[501 502]" &&
		fmt.Sprint(m.Parts[0].Entries) != "[502 501]" {
		t.Errorf("manifest entries = %v, want 501 and 502", m.Parts[0].Entries)
	}
	if m.Parts[0].EmailCount != 0 {
		t.Errorf("email_count = %d, want 0", m.Parts[0].EmailCount)
	}
	if m.Mode != "generate-only" || m.Since == "" || m.Until == "" {
		t.Errorf("manifest header = %+v, want generate-only with a window", m)
	}
}
