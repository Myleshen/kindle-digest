package main

import (
	"context"
	"time"
)

// lateGrace is how far before the digest window an article may have been
// published and still be swept in when Miniflux crawls it late.
const lateGrace = 24 * time.Hour

// mergeLateArrivals adds entries Miniflux inserted after the highest id any
// manifest recorded, keeping those published on/after since-lateGrace. An
// arrival already exported or already in the window is skipped, so it appears
// at most once. It returns the merged entries, the baseline and the count.
func mergeLateArrivals(ctx context.Context, client *minifluxClient, outputDir string, since time.Time, entries []apiEntry) ([]apiEntry, int64, int, error) {
	baseline, exported := manifestBaseline(outputDir)
	if baseline == 0 {
		// No manifest yet: nothing anchors the arrival clock.
		return entries, 0, 0, nil
	}
	arrivals, err := client.fetchEntriesAfterID(ctx, baseline)
	if err != nil {
		return entries, baseline, 0, err
	}
	cutoff := since.Add(-lateGrace)
	have := make(map[int64]bool, len(entries)+len(arrivals))
	for _, e := range entries {
		have[e.ID] = true
	}
	added := 0
	for _, e := range arrivals {
		if e.PublishedAt.Before(cutoff) || exported[e.ID] || have[e.ID] {
			continue
		}
		entries = append(entries, e)
		have[e.ID] = true
		added++
	}
	return entries, baseline, added, nil
}
