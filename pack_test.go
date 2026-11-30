package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fakeEntry(title string, htmlBytes int, imageBytes ...int) *preparedEntry {
	e := &preparedEntry{Title: title, htmlBody: strings.Repeat("x", htmlBytes)}
	for i, n := range imageBytes {
		e.images = append(e.images, preparedImage{
			Filename: title + "-" + string(rune('a'+i)) + ".jpg",
			Data:     make([]byte, n),
		})
	}
	return e
}

func exactBuild(scale int64) func([]*preparedEntry, string) (int64, error) {
	return func(entries []*preparedEntry, _ string) (int64, error) {
		return int64(partEstimate(entries)) * scale, nil
	}
}

func TestEstimateIncludesOverheadAndImages(t *testing.T) {
	e := fakeEntry("a", 1000, 500, 250)
	if got, want := e.Estimate(), 1000+750+partOverhead; got != want {
		t.Errorf("Estimate = %d, want %d", got, want)
	}
}

func TestPackGreedyGroupsByEstimate(t *testing.T) {
	var entries []*preparedEntry
	for i := 0; i < 5; i++ {
		entries = append(entries, fakeEntry(string(rune('a'+i)), 4000))
	}
	// Each estimate is 24000; a part holds three.
	p := &packer{
		maxPart:  72000,
		baseName: "Daily Digest - 27 Nov 2026",
		build:    exactBuild(1),
		shrink:   func(*preparedEntry) bool { return false },
	}
	parts, err := p.pack(entries, t.TempDir())
	if err != nil {
		t.Fatalf("pack: %v", err)
	}
	if len(parts) != 2 {
		t.Fatalf("parts = %d, want 2", len(parts))
	}
	if len(parts[0].entries) != 3 || len(parts[1].entries) != 2 {
		t.Errorf("group sizes = %d,%d, want 3,2", len(parts[0].entries), len(parts[1].entries))
	}
	if parts[0].size != 72000 || parts[1].size != 48000 {
		t.Errorf("sizes = %d,%d, want 72000,48000", parts[0].size, parts[1].size)
	}
	want := "Daily Digest - 27 Nov 2026, Part 1.epub"
	if parts[0].path != filepath.Join(filepath.Dir(parts[0].path), want) {
		t.Errorf("part 1 path = %q, want filename %q", parts[0].path, want)
	}
	if _, err := os.Stat(parts[0].path); err != nil {
		t.Errorf("part 1 file missing: %v", err)
	}
}

func TestPackRepairsOverflowBySplitting(t *testing.T) {
	entries := []*preparedEntry{fakeEntry("a", 0), fakeEntry("b", 0)}
	// Two entries estimate 40000; scale 1500 writes 60 MB, over the hard
	// limit. Splitting leaves two 30 MB parts.
	buildCalls := 0
	p := &packer{
		maxPart:  10_000_000,
		baseName: "Daily Digest - 27 Nov 2026",
		build: func(es []*preparedEntry, _ string) (int64, error) {
			buildCalls++
			return exactBuild(1500)(es, "")
		},
		shrink: func(*preparedEntry) bool {
			t.Error("shrink called for a multi-entry part")
			return false
		},
	}
	parts, err := p.pack(entries, t.TempDir())
	if err != nil {
		t.Fatalf("pack: %v", err)
	}
	if len(parts) != 2 {
		t.Fatalf("parts = %d, want 2 after split", len(parts))
	}
	if buildCalls != 3 {
		t.Errorf("build calls = %d, want 3 (oversized, rewritten first part, new part)", buildCalls)
	}
	for i, pt := range parts {
		if len(pt.entries) != 1 {
			t.Errorf("part %d has %d entries, want 1", i+1, len(pt.entries))
		}
		if pt.size != 30_000_000 {
			t.Errorf("part %d size = %d, want 30000000", i+1, pt.size)
		}
		if pt.size > hardMaxPartBytes {
			t.Errorf("part %d exceeds hard limit", i+1)
		}
	}
}

func TestPackShrinksSingleOversizedEntry(t *testing.T) {
	entry := fakeEntry("huge", 2_500_000, 3_000_000)
	shrinkCalls := 0
	p := &packer{
		maxPart:  defaultMaxPartBytes,
		baseName: "Daily Digest - 27 Nov 2026",
		build: func(entries []*preparedEntry, _ string) (int64, error) {
			if len(entries[0].images) > 0 {
				return hardMaxPartBytes + 1, nil
			}
			return int64(2_500_000 + partOverhead), nil
		},
		shrink: func(e *preparedEntry) bool {
			shrinkCalls++
			if len(e.images) == 0 {
				return false
			}
			e.images = nil
			return true
		},
	}
	parts, err := p.pack([]*preparedEntry{entry}, t.TempDir())
	if err != nil {
		t.Fatalf("pack: %v", err)
	}
	if len(parts) != 1 {
		t.Fatalf("parts = %d, want 1", len(parts))
	}
	if shrinkCalls != 1 {
		t.Errorf("shrink calls = %d, want 1", shrinkCalls)
	}
	if parts[0].size != int64(2_500_000+partOverhead) {
		t.Errorf("size = %d, want %d", parts[0].size, 2_500_000+partOverhead)
	}
	if parts[0].size > hardMaxPartBytes {
		t.Error("part still exceeds hard limit")
	}
}

func TestPackMergesPartsThatFit(t *testing.T) {
	var entries []*preparedEntry
	for i := 0; i < 4; i++ {
		entries = append(entries, fakeEntry(string(rune('a'+i)), 10_000))
	}
	// Estimates (30000 each) split this into 2+2, but the real build is 0.3x,
	// so both parts together are only 36000 of the 70000 cap.
	p := &packer{
		maxPart:  70_000,
		baseName: "Daily Digest - 27 Nov 2026",
		build: func(es []*preparedEntry, _ string) (int64, error) {
			return int64(partEstimate(es)) * 3 / 10, nil
		},
		shrink: func(*preparedEntry) bool { return false },
	}
	parts, err := p.pack(entries, t.TempDir())
	if err != nil {
		t.Fatalf("pack: %v", err)
	}
	if len(parts) != 1 {
		t.Fatalf("parts = %d, want 1 after merge", len(parts))
	}
	if len(parts[0].entries) != 4 {
		t.Errorf("entries = %d, want 4", len(parts[0].entries))
	}
	if parts[0].size != 36_000 {
		t.Errorf("size = %d, want 36000", parts[0].size)
	}
	if want := "Daily Digest - 27 Nov 2026, Part 1.epub"; filepath.Base(parts[0].path) != want {
		t.Errorf("path = %q, want %q", parts[0].path, want)
	}
	if _, err := os.Stat(parts[0].path); err != nil {
		t.Errorf("merged file missing: %v", err)
	}
}

func TestPackKeepsPartsWhenMergeExceedsCap(t *testing.T) {
	var entries []*preparedEntry
	for i := 0; i < 4; i++ {
		entries = append(entries, fakeEntry(string(rune('a'+i)), 10_000))
	}
	// Two 36000-byte parts sum to 72000, over the 70000 cap.
	p := &packer{
		maxPart:  70_000,
		baseName: "Daily Digest - 27 Nov 2026",
		build: func(es []*preparedEntry, _ string) (int64, error) {
			return int64(partEstimate(es)) * 6 / 10, nil
		},
		shrink: func(*preparedEntry) bool { return false },
	}
	parts, err := p.pack(entries, t.TempDir())
	if err != nil {
		t.Fatalf("pack: %v", err)
	}
	if len(parts) != 2 {
		t.Fatalf("parts = %d, want 2", len(parts))
	}
	for i, pt := range parts {
		if len(pt.entries) != 2 {
			t.Errorf("part %d entries = %d, want 2", i+1, len(pt.entries))
		}
		if pt.size != 36_000 {
			t.Errorf("part %d size = %d, want 36000", i+1, pt.size)
		}
	}
}

func TestPackMergesThreePartsIntoOne(t *testing.T) {
	entries := []*preparedEntry{fakeEntry("a", 20_000), fakeEntry("b", 20_000), fakeEntry("c", 20_000)}
	// Estimates (40000 each) exceed half the 70000 cap, so greedy makes three
	// parts; the 0.3x real build lets all three merge back into one.
	buildCalls := 0
	p := &packer{
		maxPart:  70_000,
		baseName: "Daily Digest - 27 Nov 2026",
		build: func(es []*preparedEntry, _ string) (int64, error) {
			buildCalls++
			return int64(partEstimate(es)) * 3 / 10, nil
		},
		shrink: func(*preparedEntry) bool { return false },
	}
	parts, err := p.pack(entries, t.TempDir())
	if err != nil {
		t.Fatalf("pack: %v", err)
	}
	if len(parts) != 1 {
		t.Fatalf("parts = %d, want 1", len(parts))
	}
	if len(parts[0].entries) != 3 {
		t.Errorf("entries = %d, want 3", len(parts[0].entries))
	}
	if parts[0].size != 36_000 {
		t.Errorf("size = %d, want 36000", parts[0].size)
	}
	if buildCalls != 5 {
		t.Errorf("build calls = %d, want 5 (3 parts + 2 merges)", buildCalls)
	}
}

func TestPackMergeFailureLeavesPartsIntact(t *testing.T) {
	entries := []*preparedEntry{
		fakeEntry("a", 10_000), fakeEntry("b", 10_000), fakeEntry("c", 10_000), fakeEntry("d", 10_000),
	}
	// Greedy makes 3+1 parts, both under the cap, so a merge is attempted.
	// The merged rebuild then fails or comes back oversized.
	run := func(t *testing.T, fail func(int) (int64, error)) {
		t.Helper()
		dir := t.TempDir()
		p := &packer{
			maxPart:  100_000,
			baseName: "Daily Digest - 27 Nov 2026",
			build: func(es []*preparedEntry, _ string) (int64, error) {
				if len(es) > 3 {
					return fail(len(es))
				}
				return int64(partEstimate(es)) * 3 / 10, nil
			},
			shrink: func(*preparedEntry) bool { return false },
		}
		parts, err := p.pack(entries, dir)
		if err != nil {
			t.Fatalf("pack: %v", err)
		}
		if len(parts) != 2 {
			t.Fatalf("parts = %d, want 2 originals kept", len(parts))
		}
		if len(parts[0].entries) != 3 || len(parts[1].entries) != 1 {
			t.Errorf("entry counts = %d,%d, want 3,1", len(parts[0].entries), len(parts[1].entries))
		}
		if parts[0].size != 27_000 || parts[1].size != 9_000 {
			t.Errorf("sizes = %d,%d, want 27000,9000", parts[0].size, parts[1].size)
		}
		for i, pt := range parts {
			if _, err := os.Stat(pt.path); err != nil {
				t.Errorf("part %d missing: %v", i+1, err)
			}
		}
		if leftovers, _ := filepath.Glob(filepath.Join(dir, ".part-*.epub")); len(leftovers) != 0 {
			t.Errorf("temp files left behind: %v", leftovers)
		}
	}

	t.Run("rebuild error", func(t *testing.T) {
		run(t, func(int) (int64, error) { return 0, errors.New("boom") })
	})
	t.Run("rebuild oversized", func(t *testing.T) {
		run(t, func(int) (int64, error) { return 100_001, nil })
	})
}

func TestPackMergesWithRealBuild(t *testing.T) {
	entries := []*preparedEntry{
		fakeEntry("a", 1_100_000), fakeEntry("b", 1_100_000),
		fakeEntry("c", 1_100_000), fakeEntry("d", 1_100_000),
	}
	// Each estimate (~1.12 MB) nearly fills the 2 MB cap, so greedy writes one
	// part per entry; compressed text lets all four recombine under the cap.
	p := &packer{
		maxPart:  2_000_000,
		baseName: "Daily Digest - 27 Nov 2026",
		build: func(es []*preparedEntry, dst string) (int64, error) {
			return buildDigestEPUB(context.Background(), es, "Daily Digest - 27 Nov 2026", "27 Nov 2026", dst)
		},
		shrink: func(*preparedEntry) bool { return false },
	}
	parts, err := p.pack(entries, t.TempDir())
	if err != nil {
		t.Fatalf("pack: %v", err)
	}
	if len(parts) != 1 {
		t.Fatalf("parts = %d, want 1 after merge", len(parts))
	}
	if len(parts[0].entries) != 4 {
		t.Errorf("entries = %d, want 4", len(parts[0].entries))
	}
	if parts[0].size > 2_000_000 {
		t.Errorf("size = %d, want <= 2000000", parts[0].size)
	}
	files := zipEntries(t, parts[0].path)
	contents, ok := files["EPUB/xhtml/contents.xhtml"]
	if !ok {
		t.Fatal("merged EPUB is missing the Contents page")
	}
	if got := strings.Count(readZipFile(t, contents), "<li>"); got != 1 {
		t.Errorf("Contents lists %d feeds, want 1", got)
	}
	index, ok := files["EPUB/xhtml/index.xhtml"]
	if !ok {
		t.Fatal("merged EPUB is missing the A-Z index")
	}
	if got := strings.Count(readZipFile(t, index), "<li>"); got != 4 {
		t.Errorf("index lists %d articles, want 4", got)
	}
	for i := 1; i <= 4; i++ {
		if _, ok := files[fmt.Sprintf("EPUB/xhtml/art%04d.xhtml", i)]; !ok {
			t.Errorf("article %d missing from merged EPUB", i)
		}
	}
}

func TestPackFailsWhenEntryCannotShrink(t *testing.T) {
	entry := fakeEntry("huge", 0)
	p := &packer{
		maxPart:  defaultMaxPartBytes,
		baseName: "Daily Digest - 27 Nov 2026",
		build: func([]*preparedEntry, string) (int64, error) {
			return hardMaxPartBytes + 1, nil
		},
		shrink: func(*preparedEntry) bool { return false },
	}
	if _, err := p.pack([]*preparedEntry{entry}, t.TempDir()); err == nil {
		t.Fatal("pack succeeded for an unshrinkable oversized entry")
	}
}
