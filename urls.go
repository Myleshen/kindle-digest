package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/net/html"
)

const (
	// urlFeedID is the synthetic feed id shared by every URL entry; entries
	// below it get unique negative ids so manifests count them as non-Miniflux.
	urlFeedID     = -3_000_000
	urlFeedTitle  = "Web Articles"
	urlBookAuthor = "Myleshen"
	// urlImageWidth is wider than the digest's 800 so diagrams stay legible.
	urlImageWidth = 1400
	maxURLs       = 50
)

// urlGuard checks a URL before it is fetched. Tests replace it to allow an
// httptest server.
var urlGuard = validatePublicURL

// isPublicIP reports whether ip is routable on the public internet. The guard
// keeps the URL mode from being turned into an SSRF probe of the LAN.
func isPublicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		// CGNAT (100.64/10) and 0.0.0.0/8 are not covered by the stdlib.
		if v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 {
			return false
		}
		if v4[0] == 0 {
			return false
		}
	}
	return true
}

// validatePublicURL parses raw and rejects anything that is not an http(s)
// destination on a public address, including after DNS resolution.
func validatePublicURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("invalid URL %q: %w", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("%q must be http or https", raw)
	}
	host := u.Hostname()
	if host == "" {
		return nil, fmt.Errorf("%q has no host", raw)
	}
	if ip := net.ParseIP(host); ip != nil {
		if !isPublicIP(ip) {
			return nil, fmt.Errorf("%q resolves to a non-public address", raw)
		}
		return u, nil
	}
	ips, err := net.LookupIP(host)
	if err != nil {
		return nil, fmt.Errorf("resolving %s: %w", host, err)
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("%s did not resolve", host)
	}
	for _, ip := range ips {
		if !isPublicIP(ip) {
			return nil, fmt.Errorf("%s resolves to a non-public address", host)
		}
	}
	return u, nil
}

// runURLs builds one book from an explicit list of web pages. It sends only
// when opts.send is set.
func runURLs(cfg *Config, log *logger, started time.Time, opts options) (*runResult, error) {
	if opts.send && !cfg.sendMode() {
		return nil, fmt.Errorf("-send requires kindle_email and a complete SMTP block in the config")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	now := time.Now().In(digestLocation)
	date := now.Format("2006-01-02")

	urls := make([]string, 0, len(opts.urls))
	seen := make(map[string]bool, len(opts.urls))
	for _, raw := range opts.urls {
		raw = strings.TrimSpace(raw)
		if raw == "" || seen[raw] {
			continue
		}
		seen[raw] = true
		urls = append(urls, raw)
	}
	if len(urls) == 0 {
		return nil, fmt.Errorf("no URLs given; pass at least one -url")
	}
	if len(urls) > maxURLs {
		return nil, fmt.Errorf("at most %d URLs per book, got %d", maxURLs, len(urls))
	}

	hc := newArticleClient()
	hc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return fmt.Errorf("stopped after 10 redirects")
		}
		_, err := urlGuard(req.URL.String())
		return err
	}

	feed := apiFeed{ID: urlFeedID, Title: urlFeedTitle}
	feeds := map[int64]apiFeed{urlFeedID: feed}
	entries := make([]apiEntry, 0, len(urls))
	for i, raw := range urls {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, err := urlGuard(raw); err != nil {
			log.error("skipping %s: %v", raw, err)
			continue
		}
		content, pageTitle, chars, err := fetchArticleTitle(ctx, hc, raw)
		if err != nil {
			log.error("fetching %s: %v", raw, err)
			continue
		}
		if chars < minArticleChars {
			log.error("skipping %s: only %d characters of text", raw, chars)
			continue
		}
		title, body := articleContent(content, pageTitle, raw)
		entries = append(entries, apiEntry{
			ID:          urlFeedID - int64(i) - 1,
			FeedID:      urlFeedID,
			Title:       title,
			URL:         raw,
			Content:     body,
			PublishedAt: now.Add(time.Duration(i) * time.Second),
			Referer:     siteOrigin(raw),
		})
		log.info("fetched %s (%d chars): %s", raw, chars, title)
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("none of the %d URLs could be fetched", len(urls))
	}

	downloads := newImageDownloaderWidth(urlImageWidth)
	prepared, err := prepareAll(ctx, entries, feeds, cfg.MaxPartBytes, downloads, newSummarizer(cfg.SummaryAPIKey, log), log)
	if err != nil {
		return nil, err
	}

	title := strings.TrimSpace(opts.urlTitle)
	if title == "" {
		title = urlFeedTitle
	}
	name := asciiFilename(title)
	if name == "" {
		// The library title is pure ASCII; a title with no ASCII characters
		// would otherwise leave a nameless book.
		name = urlFeedTitle
	}
	base := fmt.Sprintf("%s - %s %s", name, now.Format("2 Jan 2006"), now.Format("1504"))
	outDir := filepath.Join(cfg.OutputDir, date)
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, fmt.Errorf("creating output directory %s: %w", outDir, err)
	}

	meta := bookMeta{
		Title:      base,
		CoverTitle: strings.ToUpper(name),
		Author:     urlBookAuthor,
		DateLabel:  now.Format("2 Jan 2006"),
	}
	p := &packer{
		maxPart:  cfg.MaxPartBytes,
		baseName: base,
		build: func(entries []*preparedEntry, dst string) (int64, error) {
			return buildBook(ctx, entries, meta, dst)
		},
		shrink: func(e *preparedEntry) bool {
			return e.shrinkToFit(cfg.MaxPartBytes)
		},
	}
	parts, err := p.pack(prepared, outDir)
	if err != nil {
		return nil, fmt.Errorf("packing URL collection: %w", err)
	}

	var totalBytes int64
	for i, pt := range parts {
		totalBytes += pt.size
		log.info("wrote part %d/%d: %s (%d bytes, %d entries)",
			i+1, len(parts), filepath.Base(pt.path), pt.size, len(pt.entries))
	}

	result := &runResult{
		Entries:    len(prepared),
		Parts:      parts,
		TotalBytes: totalBytes,
		Mode:       "generate-only",
		Duration:   time.Since(started).Round(time.Millisecond),
		Title:      base,
	}
	if opts.send && !opts.generateOnly {
		result.Mode = "send"
		m := &mailer{cfg: cfg, log: log, interval: sendInterval}
		if err := sendMailer(m, ctx, parts, base); err != nil {
			return result, err
		}
	} else {
		log.info("send skipped: URL collections are generate-only (pass -send to email)")
	}

	if err := recordRunManifest(cfg, base, kindURLs, result.Mode, time.Time{}, time.Time{}, parts); err != nil {
		return result, fmt.Errorf("writing run manifest: %w", err)
	}

	log.info("summary: urls=%d entries=%d parts=%d bytes=%d mode=%s duration=%s",
		len(urls), len(prepared), len(parts), totalBytes, result.Mode, result.Duration)
	return result, nil
}

// articleContent returns the entry title and body. The page title wins because
// a fragment's first heading is often a section heading; a heading that merely
// repeats the title is dropped, since the section page prints it as its H1.
func articleContent(fragment, docTitle, rawURL string) (title, body string) {
	doc, err := html.Parse(strings.NewReader(fragment))
	if err != nil {
		return titleOrURL(docTitle, rawURL), fragment
	}
	bodyNode := findElement(doc, "body")
	if bodyNode == nil {
		return titleOrURL(docTitle, rawURL), fragment
	}

	title = cleanPageTitle(strings.Join(strings.Fields(docTitle), " "), rawURL)
	if heading := firstHeading(bodyNode); heading != nil {
		text := strings.Join(strings.Fields(nodeText(heading)), " ")
		if title == "" {
			title = text
		}
		if text != "" && strings.EqualFold(text, title) && heading.Parent != nil {
			heading.Parent.RemoveChild(heading)
		}
	}
	if title == "" {
		title = titleFromURL(rawURL)
	}
	rendered, err := renderChildren(bodyNode)
	if err != nil {
		return title, fragment
	}
	return title, rendered
}

func titleOrURL(title, rawURL string) string {
	if t := strings.Join(strings.Fields(title), " "); t != "" {
		return t
	}
	return titleFromURL(rawURL)
}

// cleanPageTitle drops a trailing site name ("… – Hamel's Blog") when the
// suffix contains the URL's host label, which keeps Kindle TOC entries short.
func cleanPageTitle(title, rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return title
	}
	host := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	label := strings.SplitN(host, ".", 2)[0]
	if label == "" {
		return title
	}
	for _, sep := range []string{" – ", " — ", " | ", " - "} {
		i := strings.LastIndex(title, sep)
		if i <= 0 {
			continue
		}
		suffix := title[i+len(sep):]
		if len(strings.Fields(suffix)) <= 5 && strings.Contains(strings.ToLower(suffix), label) {
			return strings.TrimSpace(title[:i])
		}
	}
	return title
}

func firstHeading(n *html.Node) *html.Node {
	for _, tag := range []string{"h1", "h2", "h3"} {
		if heading := findElement(n, tag); heading != nil {
			return heading
		}
	}
	return nil
}

func nodeText(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if node.Type == html.TextNode {
			b.WriteString(node.Data)
		}
		for c := node.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return b.String()
}

// titleFromURL is the last-resort title: the last path segment, prettified,
// then the host.
func titleFromURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if path := strings.Trim(u.Path, "/"); path != "" {
		if i := strings.LastIndex(path, "/"); i >= 0 {
			path = path[i+1:]
		}
		path = strings.NewReplacer("-", " ", "_", " ").Replace(path)
		if t := strings.TrimSpace(path); t != "" {
			return t
		}
	}
	if u.Host != "" {
		return u.Host
	}
	return raw
}
