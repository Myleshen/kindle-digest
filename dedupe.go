package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode"

	"golang.org/x/net/html"
)

const (
	decisionEndpoint       = "https://opencode.ai/inference/go/systemone/v1/systemone"
	decisionModel          = "jev-1.16"
	dedupeThreshold        = 0.85
	dedupeCandidateOverlap = 0.15
	dedupePairsPerRequest  = 40
	dedupeExcerptRunes     = 300
	dedupeLongerRatio      = 2
	dedupeLongerMinExtra   = 500
)

type decisionQuestion struct {
	Type         string `json:"type"`
	Instructions string `json:"instructions"`
}

type decisionRequest struct {
	Model     string                      `json:"model"`
	State     string                      `json:"state"`
	Questions map[string]decisionQuestion `json:"questions"`
}

type decisionAnswer struct {
	Type string  `json:"type"`
	Noul float64 `json:"noul"`
}

type decisionResponse struct {
	Answers map[string]decisionAnswer `json:"answers"`
}

type dedupePair struct {
	a, b    int
	sameURL bool
}

var titleStopwords = func() map[string]bool {
	words := strings.Fields(`a an the and or but of to in on for with at by from as is are was were be been being
this that these those it its into about after before over under new how why what when where who which will can
could should would may might do does did has have had not no you your we our they their he she his her i me my
than then also more most just out up down off via vs per`)
	m := make(map[string]bool, len(words))
	for _, w := range words {
		m[w] = true
	}
	return m
}()

// dedupeEntries removes articles from the same news event, asking Jev on
// OpenCode Go only about similar-title or same-URL candidate pairs. Any
// decision API failure keeps both sides of the affected pairs.
func (s *summarizer) dedupeEntries(ctx context.Context, entries []apiEntry, feeds map[int64]apiFeed, log *logger) []apiEntry {
	if s == nil || len(entries) < 2 {
		return entries
	}

	texts := make([]string, len(entries))
	textReady := make([]bool, len(entries))
	plain := func(i int) string {
		if !textReady[i] {
			texts[i] = rawEntryText(entries[i].Content)
			textReady[i] = true
		}
		return texts[i]
	}

	urls := make([]string, len(entries))
	tokens := make([]map[string]struct{}, len(entries))
	for i := range entries {
		urls[i] = normalizeArticleURL(entries[i].URL)
		tokens[i] = titleTokens(entries[i].Title)
	}

	var pairs, askPairs []dedupePair
	for i := 0; i < len(entries); i++ {
		for j := i + 1; j < len(entries); j++ {
			sameURL := urls[i] != "" && urls[i] == urls[j]
			if sameURL {
				pairs = append(pairs, dedupePair{a: i, b: j, sameURL: true})
			} else if titleJaccard(tokens[i], tokens[j]) >= dedupeCandidateOverlap {
				p := dedupePair{a: i, b: j}
				pairs = append(pairs, p)
				askPairs = append(askPairs, p)
			}
		}
	}
	if len(pairs) == 0 {
		if log != nil {
			log.info("dedupe: no duplicate candidates among %d entries", len(entries))
		}
		return entries
	}

	parent := make([]int, len(entries))
	size := make([]int, len(entries))
	for i := range parent {
		parent[i] = i
		size[i] = 1
	}
	find := func(x int) int {
		for parent[x] != x {
			parent[x] = parent[parent[x]]
			x = parent[x]
		}
		return x
	}
	union := func(a, b int) {
		ra, rb := find(a), find(b)
		if ra == rb {
			return
		}
		if size[ra] < size[rb] {
			ra, rb = rb, ra
		}
		parent[rb] = ra
		size[ra] += size[rb]
	}
	for _, p := range pairs {
		if p.sameURL {
			union(p.a, p.b)
		}
	}

	for start := 0; start < len(askPairs); start += dedupePairsPerRequest {
		end := min(start+dedupePairsPerRequest, len(askPairs))
		batch := askPairs[start:end]
		seen := make(map[int]bool, len(batch)*2)
		var involved []int
		for _, p := range batch {
			for _, idx := range []int{p.a, p.b} {
				if !seen[idx] {
					seen[idx] = true
					involved = append(involved, idx)
				}
			}
		}
		sort.Ints(involved)
		local := make(map[int]int, len(involved))
		var state strings.Builder
		state.WriteString("Articles (number, title, source, opening excerpt):\n\n")
		for k, idx := range involved {
			local[idx] = k + 1
			e := entries[idx]
			feedTitle := displayFeedTitle(feeds[e.FeedID])
			if feedTitle == "" {
				feedTitle = feeds[e.FeedID].Title
			}
			excerpt := truncateRunes(plain(idx), dedupeExcerptRunes)
			fmt.Fprintf(&state, "[%d] Title: %s\nSource: %s\nExcerpt: %s\n\n", k+1, e.Title, feedTitle, excerpt)
		}

		questions := make(map[string]decisionQuestion, len(batch))
		for k, p := range batch {
			questions[fmt.Sprintf("p%d", k)] = decisionQuestion{
				Type: "noul",
				Instructions: fmt.Sprintf("Do items [%d] and [%d] report the same concrete news event or release? "+
					"Ignore whether one source is an aggregator or the wording differs. "+
					"Answer yes only if reading both would repeat the same story, including when one is a short summary of the other's full article. "+
					"Answer no if they merely share a product, company or general topic; "+
					"if either item is a multi-topic roundup or newsletter where this event is only one of several topics; "+
					"or if they are distinct opinion pieces or analyses that do not report the same concrete facts.",
					local[p.a], local[p.b]),
			}
		}
		payload, err := json.Marshal(decisionRequest{
			Model:     decisionModel,
			State:     state.String(),
			Questions: questions,
		})
		if err != nil {
			if log != nil {
				log.error("dedupe: encoding decision request: %v", err)
			}
			continue
		}
		body, err := s.askDecision(ctx, payload)
		if err != nil {
			if log != nil {
				log.error("dedupe: decision request failed, keeping candidates: %v", err)
			}
			continue
		}
		var out decisionResponse
		if err := json.Unmarshal(body, &out); err != nil {
			if log != nil {
				log.error("dedupe: decoding decision response, keeping candidates: %v", err)
			}
			continue
		}
		missing := false
		for key := range questions {
			if _, ok := out.Answers[key]; !ok {
				missing = true
				break
			}
		}
		if missing {
			if log != nil {
				log.error("dedupe: decision response is missing answers, keeping candidates")
			}
			continue
		}
		for k, p := range batch {
			if out.Answers[fmt.Sprintf("p%d", k)].Noul >= dedupeThreshold {
				union(p.a, p.b)
			}
		}
	}

	groups := make(map[int][]int)
	var roots []int
	for i := range entries {
		root := find(i)
		if _, ok := groups[root]; !ok {
			roots = append(roots, root)
		}
		groups[root] = append(groups[root], i)
	}

	keep := make([]bool, len(entries))
	for i := range keep {
		keep[i] = true
	}
	dropped := 0
	for _, root := range roots {
		members := groups[root]
		if len(members) < 2 {
			continue
		}
		rep := members[0]
		for _, m := range members[1:] {
			if betterDedupeRep(entries[m], feeds[entries[m].FeedID], plain(m), entries[rep], feeds[entries[rep].FeedID], plain(rep)) {
				rep = m
			}
		}
		for _, m := range members {
			if m == rep {
				continue
			}
			keep[m] = false
			dropped++
			if log != nil {
				log.info("dedupe: dropped %q (%s) — duplicate of %q (%s)",
					entries[m].Title, displayFeedTitle(feeds[entries[m].FeedID]),
					entries[rep].Title, displayFeedTitle(feeds[entries[rep].FeedID]))
			}
		}
	}

	kept := make([]apiEntry, 0, len(entries))
	for i, e := range entries {
		if keep[i] {
			kept = append(kept, e)
		}
	}
	if log != nil {
		if dropped > 0 {
			log.info("dedupe: dropped %d duplicate(s), kept %d of %d entries", dropped, len(kept), len(entries))
		} else {
			log.info("dedupe: no duplicates among %d candidate pair(s); kept %d entries", len(pairs), len(entries))
		}
	}
	return kept
}

func (s *summarizer) askDecision(ctx context.Context, payload []byte) ([]byte, error) {
	var lastErr error
	for attempt := 1; attempt <= summaryAttempts; attempt++ {
		body, retryAfter, retry, err := s.decisionRequest(ctx, payload)
		if err == nil {
			return body, nil
		}
		lastErr = err
		if !retry || attempt == summaryAttempts {
			break
		}
		wait := s.retryBase * time.Duration(attempt*2-1)
		if retryAfter > wait {
			wait = retryAfter
		} else {
			wait = jitterBackoff(wait)
		}
		wait = min(wait, summaryMaxBackoff)
		if err := s.sleep(ctx, wait); err != nil {
			return nil, err
		}
	}
	return nil, lastErr
}

func (s *summarizer) decisionRequest(ctx context.Context, payload []byte) ([]byte, time.Duration, bool, error) {
	reqCtx, cancel := context.WithTimeout(ctx, summaryTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, s.decisionEndpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, 0, false, fmt.Errorf("building request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+s.apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", summaryUserAgent)

	resp, err := s.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, 0, false, ctx.Err()
		}
		return nil, 0, true, fmt.Errorf("requesting decision: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if resp.StatusCode != http.StatusOK {
		retry := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		return nil, retryAfterDelay(resp), retry,
			fmt.Errorf("server returned %d: %s", resp.StatusCode, truncateRunes(strings.TrimSpace(string(body)), 200))
	}
	if readErr != nil {
		return nil, 0, true, fmt.Errorf("reading response: %w", readErr)
	}
	return body, 0, false, nil
}

func betterDedupeRep(a apiEntry, aFeed apiFeed, aText string, b apiEntry, bFeed apiFeed, bText string) bool {
	aOrig := isOriginalPublisher(a.URL, aFeed.SiteURL)
	bOrig := isOriginalPublisher(b.URL, bFeed.SiteURL)
	if aOrig != bOrig {
		// Keep the original publisher for comparable lengths, but don't drop a
		// full article for a short summary or aggregator snippet.
		aLen, bLen := len(aText), len(bText)
		aMuchLonger := aLen >= bLen*dedupeLongerRatio && aLen-bLen >= dedupeLongerMinExtra
		bMuchLonger := bLen >= aLen*dedupeLongerRatio && bLen-aLen >= dedupeLongerMinExtra
		if aMuchLonger || bMuchLonger {
			return aMuchLonger
		}
		return aOrig
	}
	if len(aText) != len(bText) {
		return len(aText) > len(bText)
	}
	if !a.PublishedAt.Equal(b.PublishedAt) {
		return a.PublishedAt.Before(b.PublishedAt)
	}
	aTitle, bTitle := displayFeedTitle(aFeed), displayFeedTitle(bFeed)
	if aTitle != bTitle {
		return aTitle < bTitle
	}
	return a.ID < b.ID
}

func isOriginalPublisher(articleURL, siteURL string) bool {
	ah := normalizedHost(articleURL)
	sh := normalizedHost(siteURL)
	return sh != "" && ah == sh
}

func normalizedHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
}

func normalizeArticleURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	u.Scheme = ""
	u.Fragment = ""
	u.Host = strings.TrimPrefix(strings.ToLower(u.Host), "www.")
	u.Path = strings.TrimSuffix(u.Path, "/")
	return u.String()
}

func titleTokens(s string) map[string]struct{} {
	tokens := make(map[string]struct{})
	var b strings.Builder
	flush := func() {
		if b.Len() == 0 {
			return
		}
		word := b.String()
		b.Reset()
		if len([]rune(word)) > 1 && !titleStopwords[word] {
			tokens[word] = struct{}{}
		}
	}
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return tokens
}

func titleJaccard(a, b map[string]struct{}) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	inter := 0
	for t := range a {
		if _, ok := b[t]; ok {
			inter++
		}
	}
	return float64(inter) / float64(len(a)+len(b)-inter)
}

func rawEntryText(content string) string {
	doc, err := html.Parse(strings.NewReader(content))
	if err != nil {
		return ""
	}
	body := findElement(doc, "body")
	if body == nil {
		return ""
	}
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && dropElements[n.Data] {
			return
		}
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
			b.WriteByte(' ')
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(body)
	return strings.Join(strings.Fields(b.String()), " ")
}
