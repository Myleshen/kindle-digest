package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/html"
)

const (
	perEntryImageBudget = 2_500_000
	imageTimeout        = 10 * time.Second
	maxConcurrentImages = 8
	// maxConcurrentEntries bounds how many articles are prepared at once; the
	// image semaphore inside those goroutines bounds the network work.
	maxConcurrentEntries = 8
	maxImageBytes        = 8 << 20
	partOverhead         = 20_000
	truncationReserve    = 50_000
	minTruncatedHTML     = 10_000
	maxTableRows         = 50

	// Chrome desktop user agent; some image hosts reject unknown clients.
	chromeUserAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)

var dropElements = map[string]bool{
	"script":   true,
	"style":    true,
	"iframe":   true,
	"form":     true,
	"nav":      true,
	"button":   true,
	"svg":      true,
	"ins":      true,
	"video":    true,
	"audio":    true,
	"object":   true,
	"embed":    true,
	"canvas":   true,
	"frame":    true,
	"frameset": true,
	"applet":   true,
	"source":   true,
	// Obsolete or non-HTML elements that EPUB XHTML rejects; <math> would
	// also require an OPF property the EPUB writer does not set.
	"resource": true,
	"math":     true,
}

// dropAttrs are presentational or site-specific attributes that are invalid
// in EPUB XHTML. srcset/sizes are dropped because the referenced URLs would
// point outside the EPUB.
var dropAttrs = map[string]bool{
	"srcset":                 true,
	"sizes":                  true,
	"align":                  true,
	"valign":                 true,
	"bgcolor":                true,
	"cellpadding":            true,
	"cellspacing":            true,
	"border":                 true,
	"url-id":                 true,
	"fs-socialshare-element": true,
	"fs-readtime-element":    true,
	"trigger-id":             true,
	// Inline CSS from publisher markup can carry fixed-layout rules
	// (position, display:grid, custom properties) that Send-to-Kindle turns
	// into a fixed-layout PDF; the digest CSS handles typography itself.
	"style": true,
}

type preparedImage struct {
	Filename string
	Data     []byte
}

type preparedEntry struct {
	// ID is the Miniflux entry id, or a negative synthetic id for an email or
	// Linkwarden link.
	ID        int64
	Title     string
	FeedTitle string
	Author    string
	URL       string
	Summary   string
	Published time.Time
	// LinkwardenID is the source link's id when this article came from
	// Linkwarden; 0 otherwise.
	LinkwardenID int64

	dom      *html.Node
	htmlBody string
	images   []preparedImage
}

// HTML returns the sanitized content with image sources rewritten to the
// EPUB-internal image paths.
func (e *preparedEntry) HTML() string { return e.htmlBody }

// Estimate is the packing cost: text, images and per-entry overhead.
func (e *preparedEntry) Estimate() int {
	n := len(e.htmlBody) + partOverhead
	for _, img := range e.images {
		n += len(img.Data)
	}
	return n
}

// imageDownloader fetches images with a global in-flight cap.
type imageDownloader struct {
	hc    *http.Client
	sem   chan struct{}
	width int
}

func newImageDownloader() *imageDownloader {
	return newImageDownloaderWidth(maxImageWidth)
}

func newImageDownloaderWidth(width int) *imageDownloader {
	return &imageDownloader{
		hc:    &http.Client{Timeout: imageTimeout},
		sem:   make(chan struct{}, maxConcurrentImages),
		width: width,
	}
}

// get takes a worker slot for the whole fetch-and-normalize step so decode
// memory stays bounded along with the network requests.
func (d *imageDownloader) get(ctx context.Context, src, referer string) ([]byte, error) {
	select {
	case d.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-d.sem }()

	raw, err := d.fetch(ctx, src, referer)
	if err != nil {
		return nil, err
	}
	return processImageWidth(raw, d.width)
}

func (d *imageDownloader) fetch(ctx context.Context, src, referer string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, imageTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
	if err != nil {
		return nil, fmt.Errorf("building image request: %w", err)
	}
	req.Header.Set("User-Agent", chromeUserAgent)
	if referer != "" {
		req.Header.Set("Referer", referer)
	}

	resp, err := d.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("downloading image: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("downloading image: server returned %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxImageBytes))
	if err != nil {
		return nil, fmt.Errorf("reading image body: %w", err)
	}
	return data, nil
}

// prepareEntry sanitizes one entry's HTML, downloads and normalizes its
// images, enforces the per-entry image budget and truncates oversized text.
func prepareEntry(ctx context.Context, idx int, entry apiEntry, feed apiFeed, maxPart int, downloads *imageDownloader) (*preparedEntry, error) {
	doc, err := html.Parse(strings.NewReader(entry.Content))
	if err != nil {
		return nil, fmt.Errorf("parsing HTML: %w", err)
	}
	body := findElement(doc, "body")
	if body == nil {
		return nil, fmt.Errorf("parsing HTML: no body element")
	}

	stripElements(body)
	sanitizeNesting(body)
	cleanupXHTML(body)
	imgNodes := collectImages(body)
	referer := entry.Referer
	if referer == "" {
		referer = siteOrigin(feed.SiteURL)
	}

	type outcome struct {
		data   []byte
		err    error
		remove bool
	}
	outcomes := make([]outcome, len(imgNodes))

	var wg sync.WaitGroup
	for i, node := range imgNodes {
		src := strings.TrimSpace(elementAttr(node, "src"))
		switch {
		case src == "" || strings.HasPrefix(strings.ToLower(src), "data:"):
			outcomes[i] = outcome{remove: true}
		case !isHTTPURL(src):
			outcomes[i] = outcome{err: fmt.Errorf("unsupported image URL %q", src)}
		default:
			wg.Add(1)
			go func(i int, src string) {
				defer wg.Done()
				raw, err := downloads.get(ctx, src, referer)
				outcomes[i] = outcome{data: raw, err: err}
			}(i, src)
		}
	}
	wg.Wait()

	feedTitle := displayFeedTitle(feed)
	e := &preparedEntry{
		ID:           entry.ID,
		Title:        entry.Title,
		FeedTitle:    feedTitle,
		Author:       entry.Author,
		URL:          entry.URL,
		Published:    entry.PublishedAt,
		LinkwardenID: entry.LinkwardenID,
		dom:          body,
	}

	for i, node := range imgNodes {
		switch {
		case outcomes[i].remove:
			node.Parent.RemoveChild(node)
		case outcomes[i].err != nil:
			replaceNode(node, unavailableNode())
		default:
			name := fmt.Sprintf("e%d-i%d.jpg", idx+1, i+1)
			setElementAttr(node, "src", "../images/"+name)
			e.images = append(e.images, preparedImage{Filename: name, Data: outcomes[i].data})
		}
	}

	// Per-entry image budget: drop the largest images until under the cap.
	var dropped []string
	e.images, dropped = dropOversizedImages(e.images, perEntryImageBudget)
	for _, name := range dropped {
		dropImageNode(body, name)
	}

	if e.htmlBody, err = renderChildren(body); err != nil {
		return nil, fmt.Errorf("rendering HTML: %w", err)
	}

	if len(e.htmlBody) > maxPart {
		e.truncate(maxPart - truncationReserve)
	}
	return e, nil
}

// prepareAll prepares entries with a bounded worker pool, keeping the input
// order in the output (the constants name each article's images). When a
// summarizer is set, a separate small pool summarizes finished entries while
// the rest are still preparing their images.
func prepareAll(ctx context.Context, entries []apiEntry, feeds map[int64]apiFeed, maxPart int, downloads *imageDownloader, summaries *summarizer, log *logger) ([]*preparedEntry, error) {
	slots := make([]*preparedEntry, len(entries))
	sem := make(chan struct{}, maxConcurrentEntries)
	var prepWG sync.WaitGroup

	var jobs chan *preparedEntry
	var summaryWG sync.WaitGroup
	var summaryOK, summaryFailed, summarySkipped atomic.Int64
	var summaryStartOnce sync.Once
	var summaryStart time.Time
	if summaries != nil {
		jobs = make(chan *preparedEntry)
		for range summaryConcurrency {
			summaryWG.Add(1)
			go func() {
				defer summaryWG.Done()
				for e := range jobs {
					if ctx.Err() != nil {
						return
					}
					summaryStartOnce.Do(func() { summaryStart = time.Now() })
					text := plainText(e.dom)
					if text == "" {
						summarySkipped.Add(1)
						continue
					}
					summary := summaries.summarize(ctx, e.Title, text)
					if summary == "" {
						summaryFailed.Add(1)
						continue
					}
					e.Summary = summary
					summaryOK.Add(1)
				}
			}()
		}
	}

	for i, entry := range entries {
		prepWG.Add(1)
		go func(i int, entry apiEntry) {
			defer prepWG.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			e, err := prepareEntry(ctx, i, entry, feeds[entry.FeedID], maxPart, downloads)
			if err != nil {
				log.error("skipping entry %d (%q): %v", entry.ID, entry.Title, err)
				return
			}
			slots[i] = e
			if jobs != nil {
				select {
				case jobs <- e:
				case <-ctx.Done():
				}
			}
		}(i, entry)
	}
	prepWG.Wait()
	if jobs != nil {
		close(jobs)
		summaryWG.Wait()
		duration := time.Duration(0)
		if !summaryStart.IsZero() {
			duration = time.Since(summaryStart).Round(time.Millisecond)
		}
		log.info("summaries: ok=%d skipped=%d failed=%d duration=%s",
			summaryOK.Load(), summarySkipped.Load(), summaryFailed.Load(), duration)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	prepared := make([]*preparedEntry, 0, len(entries))
	for _, e := range slots {
		if e != nil {
			prepared = append(prepared, e)
		}
	}
	if len(prepared) == 0 {
		return nil, fmt.Errorf("no entries could be prepared")
	}
	return prepared, nil
}

// shrinkToFit removes bytes from a single entry that alone overflows a part.
// It returns false when nothing else can be removed.
func (e *preparedEntry) shrinkToFit(maxPart int) bool {
	if len(e.images) > 0 {
		largest := 0
		for i := range e.images {
			if len(e.images[i].Data) > len(e.images[largest].Data) {
				largest = i
			}
		}
		dropImageNode(e.dom, e.images[largest].Filename)
		e.images = append(e.images[:largest], e.images[largest+1:]...)
		e.rerender()
		return true
	}

	if len(e.htmlBody) > maxPart-truncationReserve {
		e.truncate(maxPart - truncationReserve)
		return true
	}
	if len(e.htmlBody) > minTruncatedHTML {
		limit := len(e.htmlBody) / 2
		if limit < minTruncatedHTML {
			limit = minTruncatedHTML
		}
		e.truncate(limit)
		return true
	}
	return false
}

func (e *preparedEntry) rerender() {
	if e.dom == nil {
		return
	}
	if rendered, err := renderChildren(e.dom); err == nil {
		e.htmlBody = rendered
	}
}

// truncate cuts the rendered HTML at limit bytes, rebalances the tags and
// appends a visible note. Images whose nodes were cut away are discarded.
func (e *preparedEntry) truncate(limit int) {
	e.htmlBody = truncateHTML(e.htmlBody, limit)
	// Rebuild the DOM so later image drops operate on the truncated document.
	if doc, err := html.Parse(strings.NewReader(e.htmlBody)); err == nil {
		if body := findElement(doc, "body"); body != nil {
			cleanupXHTML(body)
			e.dom = body
			if rendered, err := renderChildren(body); err == nil {
				e.htmlBody = rendered
			}
		}
	}
	kept := e.images[:0]
	for _, img := range e.images {
		if strings.Contains(e.htmlBody, "../images/"+img.Filename) {
			kept = append(kept, img)
		}
	}
	e.images = kept
}

func truncateHTML(s string, limit int) string {
	const note = "<p><em>[content truncated]</em></p>"
	if len(s) <= limit {
		return s
	}

	budget := limit - len(note)
	if budget < 0 {
		budget = 0
	}
	for {
		cut := s
		if len(cut) > budget {
			cut = cut[:budget]
		}
		if i := strings.LastIndex(cut, ">"); i >= 0 {
			cut = cut[:i+1]
		}
		balanced := balanceFragment(cut)
		if len(balanced) <= budget || budget < 100 {
			return balanced + note
		}
		// Closing tags pushed the result over budget; shave a little more.
		budget -= 100
	}
}

func balanceFragment(s string) string {
	doc, err := html.Parse(strings.NewReader(s))
	if err != nil {
		return s
	}
	body := findElement(doc, "body")
	if body == nil {
		return s
	}
	rendered, err := renderChildren(body)
	if err != nil {
		return s
	}
	return rendered
}

func stripElements(n *html.Node) {
	for c := n.FirstChild; c != nil; {
		next := c.NextSibling
		if c.Type == html.ElementNode && dropElements[c.Data] {
			n.RemoveChild(c)
		} else {
			if c.Type == html.ElementNode {
				sanitizeAttributes(c)
			}
			stripElements(c)
		}
		c = next
	}
}

// inlineParents are elements whose content model is phrasing-only, so a block
// element inside them would make the XHTML invalid.
var inlineParents = map[string]bool{
	"a": true, "abbr": true, "b": true, "bdi": true, "bdo": true, "cite": true,
	"code": true, "data": true, "dfn": true, "em": true, "h1": true, "h2": true,
	"h3": true, "h4": true, "h5": true, "h6": true, "i": true, "kbd": true,
	"label": true, "mark": true, "p": true, "pre": true, "q": true, "s": true,
	"samp": true, "small": true, "span": true, "strong": true, "sub": true,
	"summary": true, "sup": true, "time": true, "u": true, "var": true,
}

// blockElements are elements that cannot appear inside phrasing content.
var blockElements = map[string]bool{
	"address": true, "article": true, "aside": true, "blockquote": true,
	"details": true, "dialog": true, "dd": true, "div": true, "dl": true,
	"dt": true, "fieldset": true, "figcaption": true, "figure": true,
	"footer": true, "form": true, "h1": true, "h2": true, "h3": true,
	"h4": true, "h5": true, "h6": true, "header": true, "hgroup": true,
	"hr": true, "li": true, "main": true, "nav": true, "ol": true,
	"p": true, "pre": true, "section": true, "table": true, "ul": true,
}

// sanitizeNesting removes invalid block-in-inline nesting and unwraps the
// obsolete <center>. Unwrapping keeps the children instead of dropping them.
func sanitizeNesting(n *html.Node) {
	for c := n.FirstChild; c != nil; {
		next := c.NextSibling
		sanitizeNesting(c)
		if c.Type == html.ElementNode {
			switch {
			case c.Data == "center":
				unwrapNode(c)
			case blockElements[c.Data] && n.Type == html.ElementNode && inlineParents[n.Data]:
				unwrapNode(c)
			}
		}
		c = next
	}
}

// unwrapNode replaces n with its children.
func unwrapNode(n *html.Node) {
	parent := n.Parent
	if parent == nil {
		return
	}
	for c := n.FirstChild; c != nil; {
		next := c.NextSibling
		n.RemoveChild(c)
		parent.InsertBefore(c, n)
		c = next
	}
	parent.RemoveChild(n)
}

// sanitizeAttributes drops attributes that would make the XHTML invalid:
// event handlers, legacy table layout attributes and any name the HTML parser
// produced from malformed markup (for example the stray comma in
// freecodecamp's feature image).
func sanitizeAttributes(n *html.Node) {
	kept := n.Attr[:0]
	for _, a := range n.Attr {
		key := strings.ToLower(a.Key)
		if strings.HasPrefix(key, "on") || !validXMLName(a.Key) || dropAttrs[key] {
			continue
		}
		// Framework-only attributes (htmx, Alpine, Vue, data-*) are valid XML
		// names but not valid EPUB XHTML attributes.
		if hasAnyPrefix(key, "hx-", "data-", "aria-", "x-", "v-", ":") {
			continue
		}
		if key == "width" || key == "height" {
			switch n.Data {
			case "table", "thead", "tbody", "tfoot", "tr", "td", "th":
				continue
			}
			// Some publishers emit CSS lengths such as height="1.5em".
			if _, err := strconv.Atoi(strings.TrimSpace(a.Val)); err != nil {
				continue
			}
		}
		if key == "datetime" && n.Data == "time" && !validDatetime(a.Val) {
			continue
		}
		kept = append(kept, a)
	}
	n.Attr = kept
}

// hasAnyPrefix reports whether s starts with any of the given prefixes.
func hasAnyPrefix(s string, prefixes ...string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// cleanupXHTML repairs XHTML content-model and link problems that the HTML
// parser allows but EPUB validators reject.
func cleanupXHTML(root *html.Node) {
	ids := map[string]bool{}
	var collectIDs func(*html.Node)
	collectIDs = func(n *html.Node) {
		if n.Type == html.ElementNode {
			if id := elementAttr(n, "id"); id != "" {
				ids[id] = true
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			collectIDs(c)
		}
	}
	collectIDs(root)

	var walk func(*html.Node, bool)
	walk = func(n *html.Node, inPhrasing bool) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			childPhrasing := inPhrasing
			if c.Type == html.ElementNode {
				if c.Data == "figcaption" && (c.Parent == nil || c.Parent.Data != "figure") {
					c.Data = "p"
				}
				if inPhrasing && blockElements[c.Data] {
					c.Data = "span"
				}
				if c.Data == "a" {
					sanitizeAnchor(c, ids)
				}
				childPhrasing = inPhrasing || inlineParents[c.Data]
			}
			walk(c, childPhrasing)
		}
	}
	walk(root, false)
	splitLargeTables(root)
}

// splitLargeTables breaks tables with many rows into smaller tables so
// Send-to-Kindle does not fall back to a fixed-layout document (E016).
func splitLargeTables(n *html.Node) {
	for c := n.FirstChild; c != nil; {
		next := c.NextSibling
		splitLargeTables(c)
		c = next
	}
	if n.Type == html.ElementNode && n.Data == "table" {
		splitTable(n)
	}
}

func splitTable(table *html.Node) {
	var headerRows, dataRows, footerRows, other []*html.Node
	collectRows := func(parent *html.Node, rows *[]*html.Node) {
		for c := parent.FirstChild; c != nil; c = c.NextSibling {
			if c.Type == html.ElementNode && c.Data == "tr" {
				*rows = append(*rows, c)
			}
		}
	}
	for c := table.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != html.ElementNode {
			continue
		}
		switch c.Data {
		case "caption", "colgroup":
			other = append(other, c)
		case "thead":
			collectRows(c, &headerRows)
		case "tbody":
			collectRows(c, &dataRows)
		case "tfoot":
			collectRows(c, &footerRows)
		case "tr":
			dataRows = append(dataRows, c)
		}
	}
	if len(headerRows) == 0 && len(dataRows) > 0 && isHeaderRow(dataRows[0]) {
		headerRows = append(headerRows, dataRows[0])
		dataRows = dataRows[1:]
	}
	if len(headerRows)+len(dataRows)+len(footerRows) <= maxTableRows {
		return
	}
	chunkSize := maxTableRows - len(headerRows)
	if chunkSize < 1 {
		chunkSize = maxTableRows
	}
	parent := table.Parent
	if parent == nil {
		return
	}
	first := true
	for start := 0; start < len(dataRows); start += chunkSize {
		end := start + chunkSize
		if end > len(dataRows) {
			end = len(dataRows)
		}
		last := end == len(dataRows)
		chunk := &html.Node{Type: html.ElementNode, Data: "table", Attr: cloneAttrs(table.Attr, first)}
		if first {
			for _, c := range other {
				detach(c)
				chunk.AppendChild(c)
			}
		}
		if len(headerRows) > 0 {
			thead := &html.Node{Type: html.ElementNode, Data: "thead"}
			for _, row := range headerRows {
				if first {
					detach(row)
					thead.AppendChild(row)
				} else {
					clone := cloneNode(row)
					stripIDs(clone)
					thead.AppendChild(clone)
				}
			}
			chunk.AppendChild(thead)
		}
		tbody := &html.Node{Type: html.ElementNode, Data: "tbody"}
		for _, row := range dataRows[start:end] {
			detach(row)
			tbody.AppendChild(row)
		}
		chunk.AppendChild(tbody)
		if last && len(footerRows) > 0 {
			tfoot := &html.Node{Type: html.ElementNode, Data: "tfoot"}
			for _, row := range footerRows {
				detach(row)
				tfoot.AppendChild(row)
			}
			chunk.AppendChild(tfoot)
		}
		parent.InsertBefore(chunk, table)
		first = false
	}
	parent.RemoveChild(table)
}

func isHeaderRow(row *html.Node) bool {
	hasTH := false
	for c := row.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != html.ElementNode {
			continue
		}
		if c.Data == "td" {
			return false
		}
		if c.Data == "th" {
			hasTH = true
		}
	}
	return hasTH
}

func detach(n *html.Node) {
	if n.Parent != nil {
		n.Parent.RemoveChild(n)
	}
}

func cloneAttrs(attrs []html.Attribute, keepID bool) []html.Attribute {
	out := make([]html.Attribute, 0, len(attrs))
	for _, a := range attrs {
		if !keepID && strings.EqualFold(a.Key, "id") {
			continue
		}
		out = append(out, a)
	}
	return out
}

func cloneNode(n *html.Node) *html.Node {
	clone := &html.Node{
		Type:      n.Type,
		DataAtom:  n.DataAtom,
		Data:      n.Data,
		Namespace: n.Namespace,
		Attr:      append([]html.Attribute(nil), n.Attr...),
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		clone.AppendChild(cloneNode(c))
	}
	return clone
}

func stripIDs(n *html.Node) {
	if n.Type == html.ElementNode {
		removeElementAttr(n, "id")
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		stripIDs(c)
	}
}

func sanitizeAnchor(n *html.Node, ids map[string]bool) {
	href := strings.TrimSpace(elementAttr(n, "href"))
	if strings.HasPrefix(href, "#") {
		frag := strings.TrimPrefix(href, "#")
		decoded, err := url.PathUnescape(frag)
		if frag != "" && (ids[frag] || (err == nil && ids[decoded])) {
			setElementAttr(n, "href", "#"+strings.ReplaceAll(frag, " ", "%20"))
			return
		}
		anchorToSpan(n)
		return
	}
	if href == "" || strings.ContainsAny(href, "\r\n\t") {
		anchorToSpan(n)
		return
	}
	u, err := url.Parse(href)
	if err != nil || u.Scheme == "" {
		anchorToSpan(n)
		return
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		if u.Host == "" || strings.ContainsAny(u.Host, " \t") {
			anchorToSpan(n)
			return
		}
	case "mailto":
	default:
		anchorToSpan(n)
		return
	}
	u.RawQuery = strings.ReplaceAll(u.RawQuery, " ", "%20")
	setElementAttr(n, "href", strings.ReplaceAll(u.String(), " ", "%20"))
}

// anchorToSpan replaces an anchor whose href was removed so the output stays
// valid XHTML (EPUBCheck requires href on non-empty anchors and rejects
// anchor-only attributes on spans).
func anchorToSpan(n *html.Node) {
	for _, key := range []string{"href", "target", "rel", "referrerpolicy", "download", "ping", "hreflang", "type", "name"} {
		removeElementAttr(n, key)
	}
	n.Data = "span"
}

func removeElementAttr(n *html.Node, key string) {
	kept := n.Attr[:0]
	for _, a := range n.Attr {
		if a.Key != key {
			kept = append(kept, a)
		}
	}
	n.Attr = kept
}

func validDatetime(s string) bool {
	if s == "" {
		return false
	}
	s = strings.Replace(s, " ", "T", 1)
	for _, layout := range []string{
		"2006", "2006-01", "2006-01-02",
		"15:04", "15:04:05", "15:04:05.999999999",
		"2006-01-02T15:04", "2006-01-02T15:04:05",
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04Z07:00", "2006-01-02T15:04:05Z07:00",
		"2006-01-02T15:04:05.999999999Z07:00",
	} {
		if _, err := time.Parse(layout, s); err == nil {
			return true
		}
	}
	return false
}

// validXMLName reports whether s is a legal XML attribute name. Source pages
// can contain malformed attributes such as `,=""` which x/net/html keeps as
// an attribute named ","; rendering that produces invalid XHTML.
func validXMLName(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if r >= 0x80 {
			continue
		}
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '_', r == ':':
		case i > 0 && (r >= '0' && r <= '9' || r == '-' || r == '.'):
		default:
			return false
		}
	}
	return true
}

func collectImages(n *html.Node) []*html.Node {
	var imgs []*html.Node
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if node.Type == html.ElementNode && node.Data == "img" {
			imgs = append(imgs, node)
		}
		for c := node.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return imgs
}

func findElement(n *html.Node, name string) *html.Node {
	if n.Type == html.ElementNode && n.Data == name {
		return n
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if found := findElement(c, name); found != nil {
			return found
		}
	}
	return nil
}

func elementAttr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func setElementAttr(n *html.Node, key, value string) {
	for i := range n.Attr {
		if n.Attr[i].Key == key {
			n.Attr[i].Val = value
			return
		}
	}
	n.Attr = append(n.Attr, html.Attribute{Key: key, Val: value})
}

func renderChildren(n *html.Node) (string, error) {
	var b strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if err := html.Render(&b, c); err != nil {
			return "", err
		}
	}
	return b.String(), nil
}

func replaceNode(old, replacement *html.Node) {
	if old.Parent == nil {
		return
	}
	old.Parent.InsertBefore(replacement, old)
	old.Parent.RemoveChild(old)
}

func unavailableNode() *html.Node {
	em := &html.Node{Type: html.ElementNode, Data: "em"}
	em.AppendChild(&html.Node{Type: html.TextNode, Data: "[image unavailable]"})
	return em
}

func dropImageNode(root *html.Node, filename string) {
	if root == nil {
		return
	}
	src := "../images/" + filename
	var walk func(*html.Node) bool
	walk = func(n *html.Node) bool {
		if n.Type == html.ElementNode && n.Data == "img" && elementAttr(n, "src") == src {
			if n.Parent != nil {
				n.Parent.RemoveChild(n)
			}
			return true
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if walk(c) {
				return true
			}
		}
		return false
	}
	walk(root)
}

func isHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

func siteOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// dropOversizedImages removes the largest images until the total fits the
// budget. It returns the kept images and the filenames of the dropped ones.
func dropOversizedImages(images []preparedImage, budget int) ([]preparedImage, []string) {
	total := 0
	for _, img := range images {
		total += len(img.Data)
	}
	var dropped []string
	for total > budget && len(images) > 0 {
		largest := 0
		for i := range images {
			if len(images[i].Data) > len(images[largest].Data) {
				largest = i
			}
		}
		total -= len(images[largest].Data)
		dropped = append(dropped, images[largest].Filename)
		images = append(images[:largest], images[largest+1:]...)
	}
	return images, dropped
}
