package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// backfillManifests writes a manifest for every <output_dir>/YYYY-MM-DD
// directory that holds EPUBs but has no manifest yet. It only reads from
// Miniflux; nothing is marked read.
func backfillManifests(ctx context.Context, outputDir string, client *minifluxClient, log *logger) (int, error) {
	existing := manifestDates(outputDir)
	dirs, err := os.ReadDir(outputDir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("reading output directory: %w", err)
	}

	written := 0
	for _, de := range dirs {
		if !de.IsDir() {
			continue
		}
		date, err := time.ParseInLocation("2006-01-02", de.Name(), digestLocation)
		if err != nil {
			continue
		}
		if existing[de.Name()] {
			continue
		}
		file := firstEPUB(filepath.Join(outputDir, de.Name()))
		if file == "" {
			continue
		}

		since := time.Date(date.Year(), date.Month(), date.Day(), 6, 45, 0, 0, digestLocation)
		until := since.AddDate(0, 0, 1)
		entries, err := client.fetchEntriesWindow(ctx, since, until)
		if err != nil {
			return written, fmt.Errorf("backfilling %s: %w", de.Name(), err)
		}
		ids := make([]int64, 0, len(entries))
		for _, e := range entries {
			ids = append(ids, e.ID)
		}

		_, err = writeRunManifest(outputDir, runManifest{
			CreatedAt: since,
			Title:     "Daily Digest - " + date.Format("2006-01-02"),
			Kind:      kindBackfill,
			Mode:      "backfill",
			Since:     manifestTime(since),
			Until:     manifestTime(until),
			Parts: []manifestPart{{
				File:       file,
				Entries:    ids,
				Feeds:      []string{},
				EmailCount: 0,
			}},
		})
		if err != nil {
			return written, fmt.Errorf("backfilling %s: %w", de.Name(), err)
		}
		log.info("backfilled %s: %d entries from %s", de.Name(), len(ids), file)
		written++
	}
	return written, nil
}

// manifestDates returns the dates (Asia/Kolkata) already covered by a
// manifest, keyed by YYYY-MM-DD.
func manifestDates(outputDir string) map[string]bool {
	dates := make(map[string]bool)
	dir := filepath.Join(outputDir, runsDirName)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return dates
	}
	for _, de := range entries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".json") ||
			strings.HasSuffix(de.Name(), ".marked.json") {
			continue
		}
		id := strings.TrimSuffix(de.Name(), ".json")
		m, err := loadRunManifest(outputDir, id)
		if err != nil || m.CreatedAt.IsZero() {
			continue
		}
		dates[m.CreatedAt.In(digestLocation).Format("2006-01-02")] = true
	}
	return dates
}

// firstEPUB returns the first .epub filename in dir (sorted), or "".
func firstEPUB(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, de := range entries {
		if !de.IsDir() && strings.EqualFold(filepath.Ext(de.Name()), ".epub") {
			return de.Name()
		}
	}
	return ""
}
