package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// manifests live under <output_dir>/runs/<timestamp>.json
	runsDirName       = "runs"
	manifestRetention = 30 * 24 * time.Hour
	maxRecentDigests  = 10
)

// manifestKind is which flags selected a run. Only daily runs move the
// late-arrival anchor.
const (
	kindDaily      = "daily"
	kindCollection = "collection"
	kindWindowed   = "windowed"
	kindURLs       = "urls"
	kindBackfill   = "backfill"
)

// manifestPart is one EPUB of a run and the Miniflux entries it contains.
// Email newsletters have synthetic negative ids and are counted, not listed.
// Linkwarden links are recorded by their Linkwarden id in linkwarden_links.
type manifestPart struct {
	File            string   `json:"file"`
	Entries         []int64  `json:"entries"`
	Feeds           []string `json:"feeds"`
	EmailCount      int      `json:"email_count"`
	LinkwardenLinks []int64  `json:"linkwarden_links,omitempty"`
}

// runManifest records what a digest or collection run exported so the web UI
// can mark exactly those entries read later.
type runManifest struct {
	CreatedAt time.Time `json:"created_at"`
	Title     string    `json:"title"`
	Kind      string    `json:"kind"`
	Mode      string    `json:"mode"`
	Since     string    `json:"since"`
	Until     string    `json:"until"`
	// MaxEntryID anchors the next daily run's late-arrival sweep.
	MaxEntryID int64          `json:"max_entry_id"`
	Parts      []manifestPart `json:"parts"`
}

// manifestParts turns packed parts into manifest records. IDs above zero are
// Miniflux entries; synthetic email ids are counted as email_count.
func manifestParts(parts []*part) []manifestPart {
	out := make([]manifestPart, 0, len(parts))
	for _, pt := range parts {
		mp := manifestPart{File: filepath.Base(pt.path), Entries: []int64{}, Feeds: []string{}}
		seen := make(map[string]bool)
		for _, e := range pt.entries {
			switch {
			case e.LinkwardenID != 0:
				mp.LinkwardenLinks = append(mp.LinkwardenLinks, e.LinkwardenID)
			case e.ID > 0:
				mp.Entries = append(mp.Entries, e.ID)
			default:
				mp.EmailCount++
			}
			if e.FeedTitle != "" && !seen[e.FeedTitle] {
				seen[e.FeedTitle] = true
				mp.Feeds = append(mp.Feeds, e.FeedTitle)
			}
		}
		out = append(out, mp)
	}
	return out
}

func manifestTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(time.RFC3339)
}

// recordRunManifest writes the manifest for a finished run. It is called only
// after parts exist.
func recordRunManifest(cfg *Config, title, kind, mode string, since, until time.Time, parts []*part) error {
	_, err := writeRunManifest(cfg.OutputDir, runManifest{
		CreatedAt:  time.Now(),
		Title:      title,
		Kind:       kind,
		Mode:       mode,
		Since:      manifestTime(since),
		Until:      manifestTime(until),
		MaxEntryID: maxManifestEntryID(parts),
		Parts:      manifestParts(parts),
	})
	return err
}

// maxManifestEntryID is the highest Miniflux id actually written; email entries
// have synthetic negative ids and never count.
func maxManifestEntryID(parts []*part) int64 {
	var maxID int64
	for _, pt := range parts {
		for _, e := range pt.entries {
			if e.ID > maxID {
				maxID = e.ID
			}
		}
	}
	return maxID
}

// manifestBaseline returns the late-arrival anchor and every id the runs
// exported. Only daily manifests move the anchor: a collection or windowed
// run can export a high id without covering the entries around it, so
// anchoring on it could skip a late arrival for good. Every non-backfill
// manifest still counts as delivered, so the sweep never re-exports what a
// collection or windowed run already shipped. Backfill manifests count as
// neither: they are reconstructed from a published window after the fact, so
// they can claim entries their EPUB never contained. Manifests without
// max_entry_id (older ones) fall back to the ids of their parts.
func manifestBaseline(outputDir string) (int64, map[int64]bool) {
	var anchor int64
	seen := make(map[int64]bool)
	dir := filepath.Join(outputDir, runsDirName)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, seen
	}
	for _, de := range entries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".json") ||
			strings.HasSuffix(de.Name(), ".marked.json") {
			continue
		}
		id := strings.TrimSuffix(de.Name(), ".json")
		m, err := loadRunManifest(outputDir, id)
		if err != nil || !claimsExported(m) {
			continue
		}
		daily := manifestKind(m) == kindDaily
		if daily {
			anchor = max(anchor, m.MaxEntryID)
		}
		for _, p := range m.Parts {
			for _, entryID := range p.Entries {
				seen[entryID] = true
				if daily {
					anchor = max(anchor, entryID)
				}
			}
		}
	}
	return anchor, seen
}

// deliveredLinkwardenIDs returns every Linkwarden link id a send-mode manifest
// shipped. Only sends count: a generate-only run mutated no tags, so its links
// are still queued and must not be filtered out tomorrow.
func deliveredLinkwardenIDs(outputDir string) map[int64]bool {
	seen := make(map[int64]bool)
	dir := filepath.Join(outputDir, runsDirName)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return seen
	}
	for _, de := range entries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".json") ||
			strings.HasSuffix(de.Name(), ".marked.json") {
			continue
		}
		id := strings.TrimSuffix(de.Name(), ".json")
		m, err := loadRunManifest(outputDir, id)
		if err != nil || m.Mode != "send" {
			continue
		}
		for _, p := range m.Parts {
			for _, linkID := range p.LinkwardenLinks {
				seen[linkID] = true
			}
		}
	}
	return seen
}

// manifestKind is the run kind. Manifests written before the field existed
// are daily; backfill mode stays excluded by claimsExported either way.
func manifestKind(m *runManifest) string {
	if m.Kind == "" {
		return kindDaily
	}
	return m.Kind
}

// claimsExported reports whether a manifest's entry ids describe articles the
// run actually shipped. Backfill manifests do not: they record a published
// window queried later, which includes entries the old EPUB never held.
func claimsExported(m *runManifest) bool {
	return m.Mode != "backfill" && m.Kind != kindBackfill
}

// writeRunManifest creates <output_dir>/runs if needed and writes the manifest
// with O_EXCL, adding a suffix if two runs finish in the same second.
func writeRunManifest(outputDir string, m runManifest) (string, error) {
	dir := filepath.Join(outputDir, runsDirName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("creating runs directory %s: %w", dir, err)
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return "", fmt.Errorf("encoding manifest: %w", err)
	}
	data = append(data, '\n')

	stamp := m.CreatedAt.UTC().Format("20060102T150405Z")
	for i := 0; i < 1000; i++ {
		id := stamp
		if i > 0 {
			id = fmt.Sprintf("%s-%d", stamp, i)
		}
		path := filepath.Join(dir, id+".json")
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("creating manifest %s: %w", path, err)
		}
		if _, err := f.Write(data); err != nil {
			_ = f.Close()
			_ = os.Remove(path)
			return "", fmt.Errorf("writing manifest %s: %w", path, err)
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(path)
			return "", fmt.Errorf("closing manifest %s: %w", path, err)
		}
		return id, nil
	}
	return "", fmt.Errorf("could not allocate a manifest filename")
}

// manifestPath validates an id from the web UI and resolves it inside
// output_dir/runs, rejecting traversal and absolute paths.
func manifestPath(outputDir, id string) (string, error) {
	return runFilePath(outputDir, id, ".json")
}

// markedPath is the marked-read sidecar for one manifest.
func markedPath(outputDir, id string) (string, error) {
	return runFilePath(outputDir, id, ".marked.json")
}

func runFilePath(outputDir, id, suffix string) (string, error) {
	if id == "" || id == "." || id == ".." || filepath.Base(id) != id ||
		strings.ContainsAny(id, `/\`) || strings.ContainsRune(id, 0) {
		return "", fmt.Errorf("invalid manifest id")
	}
	dir := filepath.Join(outputDir, runsDirName)
	path := filepath.Join(dir, id+suffix)
	rel, err := filepath.Rel(dir, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("invalid manifest id")
	}
	// A symlink inside runs must not resolve outside it either.
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return path, nil // the runs directory does not exist yet
	}
	if realPath, err := filepath.EvalSymlinks(path); err == nil {
		rel, relErr := filepath.Rel(realDir, realPath)
		if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("invalid manifest id")
		}
	}
	return path, nil
}

// loadRunManifest reads one manifest by id (the filename without .json).
func loadRunManifest(outputDir, id string) (*runManifest, error) {
	path, err := manifestPath(outputDir, id)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("digest not found")
		}
		return nil, fmt.Errorf("reading digest manifest: %w", err)
	}
	var m runManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("parsing digest manifest: %w", err)
	}
	return &m, nil
}

// markedState is the sidecar written after a successful mark-read. The parts
// map holds the entries marked so far per part index and accumulates across
// calls, so a fully marked part stays fully marked. A sidecar that does not
// exist means the manifest was never marked.
type markedState struct {
	MarkedAt time.Time      `json:"marked_at"`
	Entries  int            `json:"entries"`
	Parts    map[string]int `json:"parts"`
}

// writeMarkedState atomically replaces the sidecar for one manifest.
func writeMarkedState(outputDir, id string, st markedState) error {
	path, err := markedPath(outputDir, id)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding marked state: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(filepath.Dir(path), ".marked-*.tmp")
	if err != nil {
		return fmt.Errorf("creating marked state: %w", err)
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return fmt.Errorf("writing marked state: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("closing marked state: %w", err)
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("saving marked state: %w", err)
	}
	return nil
}

// loadMarkedState returns nil, nil when the manifest has no sidecar.
func loadMarkedState(outputDir, id string) (*markedState, error) {
	path, err := markedPath(outputDir, id)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading marked state: %w", err)
	}
	var st markedState
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("parsing marked state: %w", err)
	}
	return &st, nil
}

// digestPartInfo is the template view of one manifest part.
type digestPartInfo struct {
	Index      int
	File       string
	Entries    int
	EmailCount int
	Marked     int
	// Full reports that every Miniflux entry in the part is recorded as marked.
	Full bool
}

// digestMarkedInfo is the template view of a marked-read sidecar.
type digestMarkedInfo struct {
	At      time.Time
	Entries int
}

// digestInfo is one manifest as shown in the dashboard's Recent digests card.
type digestInfo struct {
	ID        string
	CreatedAt time.Time
	Title     string
	Mode      string
	Since     time.Time
	Parts     []digestPartInfo
	Total     int
	Marked    *digestMarkedInfo
	// AllMarked reports that every part holding Miniflux entries is full.
	AllMarked bool
}

// recentDigests returns the newest manifests, newest first.
func recentDigests(outputDir string, limit int) []digestInfo {
	dir := filepath.Join(outputDir, runsDirName)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var list []digestInfo
	for _, de := range entries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".json") ||
			strings.HasSuffix(de.Name(), ".marked.json") {
			continue
		}
		id := strings.TrimSuffix(de.Name(), ".json")
		m, err := loadRunManifest(outputDir, id)
		if err != nil {
			continue
		}
		info := digestInfo{ID: id, CreatedAt: m.CreatedAt, Title: m.Title, Mode: m.Mode}
		if m.Since != "" {
			if t, err := time.Parse(time.RFC3339, m.Since); err == nil {
				info.Since = t
			}
		}
		st, err := loadMarkedState(outputDir, id)
		if err != nil {
			st = nil
		}
		for i, p := range m.Parts {
			part := digestPartInfo{
				Index:      i,
				File:       p.File,
				Entries:    len(p.Entries),
				EmailCount: p.EmailCount,
			}
			if st != nil {
				part.Marked = st.Parts[strconv.Itoa(i)]
			}
			part.Full = part.Entries > 0 && part.Marked >= part.Entries
			info.Parts = append(info.Parts, part)
			info.Total += len(p.Entries)
		}
		info.AllMarked = info.Total > 0
		for _, p := range info.Parts {
			if p.Entries > 0 && !p.Full {
				info.AllMarked = false
			}
		}
		if st != nil {
			info.Marked = &digestMarkedInfo{At: st.MarkedAt, Entries: st.Entries}
		}
		list = append(list, info)
	}
	sort.Slice(list, func(i, j int) bool {
		if !list[i].CreatedAt.Equal(list[j].CreatedAt) {
			return list[i].CreatedAt.After(list[j].CreatedAt)
		}
		return list[i].ID > list[j].ID
	})
	if len(list) > limit {
		list = list[:limit]
	}
	return list
}

// pruneManifests deletes manifests older than manifestRetention. The created_at
// field is authoritative; unreadable manifests fall back to file mtime.
func pruneManifests(outputDir string, now time.Time) (int, error) {
	dir := filepath.Join(outputDir, runsDirName)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("reading runs directory: %w", err)
	}
	removed := 0
	for _, de := range entries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".json") ||
			strings.HasSuffix(de.Name(), ".marked.json") {
			continue
		}
		created := time.Time{}
		if info, err := de.Info(); err == nil {
			created = info.ModTime()
		}
		id := strings.TrimSuffix(de.Name(), ".json")
		if m, err := loadRunManifest(outputDir, id); err == nil && !m.CreatedAt.IsZero() {
			created = m.CreatedAt
		}
		if created.IsZero() || now.Sub(created) <= manifestRetention {
			continue
		}
		if err := os.Remove(filepath.Join(dir, de.Name())); err != nil {
			return removed, fmt.Errorf("removing old manifest %s: %w", de.Name(), err)
		}
		if err := os.Remove(filepath.Join(dir, id+".marked.json")); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return removed, fmt.Errorf("removing marked state for %s: %w", de.Name(), err)
		}
		removed++
	}
	return removed, nil
}
