package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	defaultLinkwardenTag          = "kindle"
	defaultLinkwardenSkippedTag   = "kindle-skipped"
	defaultLinkwardenCompletedTag = "kindle-completed"
	defaultLinkwardenMax          = 10
	maxLinkwardenMax              = 50

	linkwardenTimeout = 30 * time.Second
	// Linkwarden ids are positive; digest entries get negative synthetic ids so
	// manifests never mistake them for Miniflux entries.
	linkwardenFeedIDBase = -2_000_000
	linkwardenSection    = "Linkwarden"

	// Sweep politeness: at most two page fetches in flight, one retry each.
	sweepConcurrency = 2
	sweepSamples     = 10

	// Digest politeness: at most three article fetches in flight.
	extractConcurrency = 3
)

type lwTag struct {
	ID   int64  `json:"id,omitempty"`
	Name string `json:"name"`
}

type lwCollection struct {
	ID      int64 `json:"id"`
	OwnerID int64 `json:"ownerId"`
}

// lwLink is the subset of a Linkwarden link the digest needs.
type lwLink struct {
	ID          int64        `json:"id"`
	Name        string       `json:"name"`
	URL         string       `json:"url"`
	Description string       `json:"description"`
	Type        string       `json:"type"`
	CreatedAt   time.Time    `json:"createdAt"`
	Tags        []lwTag      `json:"tags"`
	Collection  lwCollection `json:"collection"`

	// Content is the extracted article HTML, filled in by the classifier.
	Content string `json:"-"`
}

type linkwardenClient struct {
	baseURL string
	token   string
	hc      *http.Client
}

func newLinkwardenClient(baseURL, token string) *linkwardenClient {
	return &linkwardenClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		hc:      &http.Client{Timeout: linkwardenTimeout},
	}
}

// listTags returns every tag, newest first is not guaranteed; the API pages in
// chunks of 50 with a nextCursor.
func (c *linkwardenClient) listTags(ctx context.Context) ([]lwTag, error) {
	var all []lwTag
	var cursor int64
	for {
		q := url.Values{}
		if cursor != 0 {
			q.Set("cursor", strconv.FormatInt(cursor, 10))
		}
		var page struct {
			Data struct {
				Tags       []lwTag `json:"tags"`
				NextCursor *int64  `json:"nextCursor"`
			} `json:"data"`
		}
		if err := c.get(ctx, "/api/v1/tags", q, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Data.Tags...)
		if page.Data.NextCursor == nil || *page.Data.NextCursor == 0 ||
			*page.Data.NextCursor == cursor {
			break
		}
		cursor = *page.Data.NextCursor
	}
	return all, nil
}

// ensureTag maps a tag name to its id, creating the tag when it is missing.
// When creation is unavailable the name is returned without an id: the first
// link update's connectOrCreate still creates it, but a caller that needs an
// id (the queue filter) must treat that as a failure.
func (c *linkwardenClient) ensureTag(ctx context.Context, name string) (lwTag, error) {
	tags, err := c.listTags(ctx)
	if err != nil {
		return lwTag{}, fmt.Errorf("listing tags: %w", err)
	}
	want := strings.TrimSpace(name)
	for _, tag := range tags {
		if strings.EqualFold(strings.TrimSpace(tag.Name), want) {
			return tag, nil
		}
	}
	var created struct {
		Response []lwTag `json:"response"`
	}
	body := map[string]any{"tags": []map[string]string{{"label": want}}}
	if err := c.do(ctx, http.MethodPost, "/api/v1/tags", body, &created); err != nil {
		return lwTag{Name: want}, nil
	}
	for _, tag := range created.Response {
		if strings.EqualFold(strings.TrimSpace(tag.Name), want) {
			return tag, nil
		}
	}
	return lwTag{Name: want}, nil
}

// searchLinks returns one page of links for tagID (0 means every link), plus
// the cursor for the next page. The server ignores sort and returns newest
// first; allLinks restores the digest's oldest-first order.
func (c *linkwardenClient) searchLinks(ctx context.Context, tagID, cursor int64) ([]lwLink, *int64, error) {
	q := url.Values{}
	if tagID != 0 {
		q.Set("tagId", strconv.FormatInt(tagID, 10))
	}
	if cursor != 0 {
		q.Set("cursor", strconv.FormatInt(cursor, 10))
	}
	var page struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		Data    struct {
			Links      []lwLink `json:"links"`
			NextCursor *int64   `json:"nextCursor"`
		} `json:"data"`
	}
	if err := c.get(ctx, "/api/v1/search", q, &page); err != nil {
		return nil, nil, err
	}
	if !page.Success {
		return nil, nil, fmt.Errorf("search failed: %s", page.Message)
	}
	return page.Data.Links, page.Data.NextCursor, nil
}

// allLinks pages through every matching link by following nextCursor until it
// is null. The search endpoint ignores sort, so the queue is then ordered by
// creation time (id breaking ties) to keep the oldest saved links first.
func (c *linkwardenClient) allLinks(ctx context.Context, tagID int64) ([]lwLink, error) {
	var all []lwLink
	var cursor int64
	for {
		page, next, err := c.searchLinks(ctx, tagID, cursor)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if next == nil {
			break
		}
		if *next == cursor {
			return nil, fmt.Errorf("search cursor did not advance past %d", cursor)
		}
		cursor = *next
	}
	sort.SliceStable(all, func(i, j int) bool {
		if !all[i].CreatedAt.Equal(all[j].CreatedAt) {
			return all[i].CreatedAt.Before(all[j].CreatedAt)
		}
		return all[i].ID < all[j].ID
	})
	return all, nil
}

// setLinkTags replaces a link's tags. Linkwarden's single-link PUT replaces the
// whole set, so tags is the complete list to keep.
func (c *linkwardenClient) setLinkTags(ctx context.Context, link lwLink, tags []lwTag) error {
	body := map[string]any{
		"id":          link.ID,
		"name":        link.Name,
		"url":         link.URL,
		"description": link.Description,
		"collection": map[string]int64{
			"id":      link.Collection.ID,
			"ownerId": link.Collection.OwnerID,
		},
		"tags": tags,
	}
	path := fmt.Sprintf("/api/v1/links/%d", link.ID)
	return c.do(ctx, http.MethodPut, path, body, nil)
}

// get performs a GET with one retry on a network error or a 5xx response.
func (c *linkwardenClient) get(ctx context.Context, path string, query url.Values, out any) error {
	endpoint := c.baseURL + path
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			if err := sleepCtx(ctx, time.Second); err != nil {
				return err
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return fmt.Errorf("building request: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+c.token)
		req.Header.Set("Accept", "application/json")

		resp, err := c.hc.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("GET %s: %w", path, err)
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = fmt.Errorf("GET %s: reading response: %w", path, readErr)
			continue
		}
		if resp.StatusCode >= 500 {
			lastErr = fmt.Errorf("GET %s: server returned %d: %s", path, resp.StatusCode, snippet(body))
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("GET %s: server returned %d: %s", path, resp.StatusCode, snippet(body))
		}
		if out == nil {
			return nil
		}
		if err := json.Unmarshal(body, out); err != nil {
			return fmt.Errorf("GET %s: decoding response: %w", path, err)
		}
		return nil
	}
	return fmt.Errorf("%w (after 1 retry)", lastErr)
}

// do performs a JSON POST/PUT, retrying once on a network error or 5xx. The
// calls it makes are idempotent (tag upsert, full tag replacement).
func (c *linkwardenClient) do(ctx context.Context, method, path string, payload, out any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encoding %s %s: %w", method, path, err)
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			if err := sleepCtx(ctx, time.Second); err != nil {
				return err
			}
		}
		req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bytes.NewReader(data))
		if err != nil {
			return fmt.Errorf("building request: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+c.token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")

		resp, err := c.hc.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("%s %s: %w", method, path, err)
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = fmt.Errorf("%s %s: reading response: %w", method, path, readErr)
			continue
		}
		if resp.StatusCode >= 500 {
			lastErr = fmt.Errorf("%s %s: server returned %d: %s", method, path, resp.StatusCode, snippet(body))
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			return fmt.Errorf("%s %s: server returned %d: %s", method, path, resp.StatusCode, snippet(body))
		}
		if out == nil {
			return nil
		}
		if err := json.Unmarshal(body, out); err != nil {
			return fmt.Errorf("%s %s: decoding response: %w", method, path, err)
		}
		return nil
	}
	return fmt.Errorf("%w (after 1 retry)", lastErr)
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// linkwardenTags returns the three tag names, filling in the defaults so a
// Config built by hand (tests, other callers) behaves like a loaded one.
func (c *Config) linkwardenTags() (gate, skipped, completed string) {
	pick := func(value, fallback string) string {
		if v := strings.TrimSpace(value); v != "" {
			return v
		}
		return fallback
	}
	return pick(c.LinkwardenTag, defaultLinkwardenTag),
		pick(c.LinkwardenSkippedTag, defaultLinkwardenSkippedTag),
		pick(c.LinkwardenCompletedTag, defaultLinkwardenCompletedTag)
}

func (c *Config) linkwardenLimit() int {
	if c.LinkwardenMax < 1 {
		return defaultLinkwardenMax
	}
	return min(c.LinkwardenMax, maxLinkwardenMax)
}

// linkTitle is the digest article title: the link name, or the URL hostname
// when the name is empty.
func linkTitle(link lwLink) string {
	if name := strings.TrimSpace(link.Name); name != "" {
		return name
	}
	if u, err := url.Parse(link.URL); err == nil && u.Host != "" {
		return u.Host
	}
	if link.URL != "" {
		return link.URL
	}
	return fmt.Sprintf("Link %d", link.ID)
}

// linkTagSet computes the complete tag list for an update: every existing tag
// except the kindle bookkeeping tags, then the targets. Linkwarden's PUT
// replaces tags, so this must never drop an unrelated tag.
func linkTagSet(link lwLink, add, remove []string) []lwTag {
	removed := make(map[string]bool, len(remove))
	for _, name := range remove {
		removed[strings.ToLower(strings.TrimSpace(name))] = true
	}
	seen := make(map[string]bool, len(link.Tags)+len(add))
	var out []lwTag
	for _, tag := range link.Tags {
		key := strings.ToLower(strings.TrimSpace(tag.Name))
		if key == "" || removed[key] || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, tag)
	}
	for _, name := range add {
		name = strings.TrimSpace(name)
		key := strings.ToLower(name)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, lwTag{Name: name})
	}
	return out
}

func hasAnyTag(link lwLink, names []string) bool {
	want := make(map[string]bool, len(names))
	for _, name := range names {
		want[strings.ToLower(strings.TrimSpace(name))] = true
	}
	for _, tag := range link.Tags {
		if want[strings.ToLower(strings.TrimSpace(tag.Name))] {
			return true
		}
	}
	return false
}

// Classification labels.
const (
	linkReadable  = "readable"
	linkSkipped   = "skipped"
	linkTransient = "transient"
)

// linkwardenCheck is one link's classification plus its extracted content.
type linkwardenCheck struct {
	class   string
	content string
	chars   int
	reason  string
}

// checkLink classifies a URL link: readable when extraction yields enough
// text, skipped when it never will, transient when tomorrow might work.
func checkLink(ctx context.Context, hc *http.Client, link lwLink) linkwardenCheck {
	if isNonArticleURL(link.URL) {
		return linkwardenCheck{class: linkSkipped, reason: "non-article domain"}
	}
	content, chars, err := fetchArticle(ctx, hc, link.URL)
	switch {
	case err != nil && isTransient(err):
		return linkwardenCheck{class: linkTransient, reason: err.Error()}
	case err != nil:
		return linkwardenCheck{class: linkSkipped, reason: err.Error()}
	case chars < minArticleChars:
		return linkwardenCheck{class: linkSkipped, reason: fmt.Sprintf("only %d chars of text", chars)}
	}
	return linkwardenCheck{class: linkReadable, content: content, chars: chars}
}

// linkwardenPending is what a collect pass decided: links to deliver and links
// to tag as skipped. Both are applied only after a successful send.
type linkwardenPending struct {
	Included []lwLink
	Skipped  []lwLink
}

// collectLinkwarden reads the gate tag's queue, oldest first, and classifies
// links until the cap is reached. It never writes: mutations happen after a
// successful send. The returned int counts API failures.
func collectLinkwarden(ctx context.Context, cfg *Config, log *logger, delivered map[int64]bool) (*linkwardenPending, int) {
	gateName, _, _ := cfg.linkwardenTags()
	pending := &linkwardenPending{}
	client := newLinkwardenClient(cfg.LinkwardenURL, cfg.LinkwardenToken)

	gate, err := client.ensureTag(ctx, gateName)
	if err != nil {
		log.error("linkwarden: resolving tag %q: %v", gateName, err)
		return pending, 1
	}
	if gate.ID == 0 {
		log.error("linkwarden: tag %q is missing and could not be created", gateName)
		return pending, 1
	}
	queued, err := client.allLinks(ctx, gate.ID)
	if err != nil {
		log.error("linkwarden: listing links with tag %q: %v", gate.Name, err)
		return pending, 1
	}
	if len(queued) == 0 {
		log.info("linkwarden: queue is empty (tag %q)", gate.Name)
		return pending, 0
	}
	log.info("linkwarden: %d link(s) queued under %q", len(queued), gate.Name)

	limit := cfg.linkwardenLimit()
	hc := newArticleClient()

	// Cheap skips first, in queue order; the rest need a page fetch.
	var queue []lwLink
	for _, link := range queued {
		if delivered[link.ID] {
			log.info("linkwarden: link %d already delivered in an earlier manifest, leaving it queued", link.ID)
			continue
		}
		if link.Type != "" && link.Type != "url" {
			log.info("linkwarden: link %d is type %q, leaving it queued", link.ID, link.Type)
			continue
		}
		queue = append(queue, link)
	}

	// Fetch small batches concurrently, then apply the cap in queue order so
	// the same oldest-first links are selected as a sequential pass (it may
	// fetch up to extractConcurrency-1 links past the cap).
	capReached := false
	for start := 0; start < len(queue) && !capReached; start += extractConcurrency {
		if err := ctx.Err(); err != nil {
			break
		}
		end := min(start+extractConcurrency, len(queue))
		checks := make([]linkwardenCheck, end-start)
		var wg sync.WaitGroup
		for i := start; i < end; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				checks[i-start] = checkLink(ctx, hc, queue[i])
			}(i)
		}
		wg.Wait()

		for i := start; i < end; i++ {
			if len(pending.Included) >= limit {
				capReached = true
				break
			}
			link := queue[i]
			check := checks[i-start]
			switch check.class {
			case linkReadable:
				link.Content = check.content
				pending.Included = append(pending.Included, link)
				log.info("linkwarden: accepted %d %q (%d chars)", link.ID, linkTitle(link), check.chars)
			case linkSkipped:
				pending.Skipped = append(pending.Skipped, link)
				log.info("linkwarden: skipped %d %q: %s", link.ID, linkTitle(link), check.reason)
			default:
				log.info("linkwarden: link %d %q left queued for tomorrow: %s",
					link.ID, linkTitle(link), check.reason)
			}
		}
	}
	if capReached {
		log.info("linkwarden: cap %d reached; remaining links stay queued for the next run", limit)
	}
	log.info("linkwarden: accepted=%d skipped=%d queued=%d", len(pending.Included), len(pending.Skipped), len(queued))
	return pending, 0
}

// linkwardenEntries turns accepted links into digest entries under one
// synthetic "Linkwarden" feed, so they merge into the existing sections.
func linkwardenEntries(pending *linkwardenPending, feeds map[int64]apiFeed) []apiEntry {
	if pending == nil || len(pending.Included) == 0 {
		return nil
	}
	feedID := int64(linkwardenFeedIDBase)
	feeds[feedID] = apiFeed{ID: feedID, Title: linkwardenSection}
	entries := make([]apiEntry, 0, len(pending.Included))
	for i, link := range pending.Included {
		entries = append(entries, apiEntry{
			ID:           feedID - int64(i),
			FeedID:       feedID,
			Title:        linkTitle(link),
			Author:       link.Description,
			URL:          link.URL,
			Referer:      siteOrigin(link.URL),
			Content:      link.Content,
			PublishedAt:  link.CreatedAt,
			LinkwardenID: link.ID,
		})
	}
	return entries
}

// applyLinkwardenMutations moves delivered links to the completed tag and
// classified ones to the skipped tag. Call it only after the digest was sent.
func applyLinkwardenMutations(ctx context.Context, cfg *Config, log *logger, pending *linkwardenPending, parts []*part) int {
	if pending == nil || (len(pending.Included) == 0 && len(pending.Skipped) == 0) {
		return 0
	}
	gateName, skippedName, completedName := cfg.linkwardenTags()
	bookkeeping := []string{gateName, skippedName, completedName}
	delivered := make(map[int64]bool)
	for _, pt := range parts {
		for _, e := range pt.entries {
			if e.LinkwardenID != 0 {
				delivered[e.LinkwardenID] = true
			}
		}
	}

	client := newLinkwardenClient(cfg.LinkwardenURL, cfg.LinkwardenToken)
	failures, completed, skipped := 0, 0, 0
	for _, link := range pending.Included {
		if !delivered[link.ID] {
			continue
		}
		tags := linkTagSet(link, []string{completedName}, bookkeeping)
		if err := client.setLinkTags(ctx, link, tags); err != nil {
			log.error("linkwarden: tagging link %d completed: %v", link.ID, err)
			failures++
			continue
		}
		completed++
	}
	for _, link := range pending.Skipped {
		tags := linkTagSet(link, []string{skippedName}, bookkeeping)
		if err := client.setLinkTags(ctx, link, tags); err != nil {
			log.error("linkwarden: tagging link %d skipped: %v", link.ID, err)
			failures++
			continue
		}
		skipped++
	}
	log.info("linkwarden: tagged %d completed, %d skipped", completed, skipped)
	return failures
}

// sweepResult is one candidate's classification for the report.
type sweepResult struct {
	link  lwLink
	check linkwardenCheck
}

// runLinkwardenSweep classifies the whole library once. Without apply it is a
// read-only report; with apply it writes the per-link tag for each readable or
// thin link, preserving every other tag.
func runLinkwardenSweep(cfg *Config, log *logger, apply bool) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	started := time.Now()

	gateName, skippedName, completedName := cfg.linkwardenTags()
	bookkeeping := []string{gateName, skippedName, completedName}
	client := newLinkwardenClient(cfg.LinkwardenURL, cfg.LinkwardenToken)

	links, err := client.allLinks(ctx, 0)
	if err != nil {
		return fmt.Errorf("listing links: %w", err)
	}
	var candidates []lwLink
	for _, link := range links {
		if hasAnyTag(link, bookkeeping) || (link.Type != "" && link.Type != "url") {
			continue
		}
		candidates = append(candidates, link)
	}
	log.info("linkwarden sweep: scanned=%d candidates=%d (dry run=%t)", len(links), len(candidates), !apply)

	hc := newArticleClient()
	results := make([]sweepResult, len(candidates))
	sem := make(chan struct{}, sweepConcurrency)
	var wg sync.WaitGroup
	var done atomic.Int64
	for i, link := range candidates {
		wg.Add(1)
		go func(i int, link lwLink) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[i] = sweepResult{link: link, check: checkLink(ctx, hc, link)}
			if n := done.Add(1); n%25 == 0 {
				log.info("linkwarden sweep: %d/%d checked", n, len(candidates))
			}
		}(i, link)
	}
	wg.Wait()

	byClass := map[string][]sweepResult{}
	for _, r := range results {
		byClass[r.check.class] = append(byClass[r.check.class], r)
	}
	elapsed := time.Since(started).Round(time.Second)
	log.info("linkwarden sweep: scanned=%d candidates=%d readable=%d skipped=%d transient=%d elapsed=%s",
		len(links), len(candidates), len(byClass[linkReadable]), len(byClass[linkSkipped]),
		len(byClass[linkTransient]), elapsed)
	for _, class := range []string{linkReadable, linkSkipped, linkTransient} {
		items := byClass[class]
		if len(items) == 0 {
			continue
		}
		log.info("%s samples:", class)
		for i, r := range items {
			if i >= sweepSamples {
				break
			}
			line := fmt.Sprintf("  %d. %s", r.link.ID, linkTitle(r.link))
			if r.check.reason != "" {
				line += " — " + r.check.reason
			}
			log.info("%s", line)
		}
	}

	if !apply {
		log.info("linkwarden sweep: no tags changed (dry run); pass -linkwarden-sweep-apply to write them")
		return nil
	}

	failures, readable, skipped := 0, 0, 0
	for _, r := range results {
		var target string
		switch r.check.class {
		case linkReadable:
			target = gateName
		case linkSkipped:
			target = skippedName
		default:
			continue
		}
		if err := client.setLinkTags(ctx, r.link, linkTagSet(r.link, []string{target}, bookkeeping)); err != nil {
			log.error("linkwarden sweep: tagging link %d: %v", r.link.ID, err)
			failures++
			continue
		}
		if r.check.class == linkReadable {
			readable++
		} else {
			skipped++
		}
	}
	log.info("linkwarden sweep: applied gate=%d skipped=%d failed=%d elapsed=%s",
		readable, skipped, failures, time.Since(started).Round(time.Second))
	if failures > 0 {
		return fmt.Errorf("linkwarden sweep had %d tag update failure(s); see the log", failures)
	}
	return nil
}
