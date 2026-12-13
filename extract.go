package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"
)

const (
	// minArticleChars is the amount of extracted text that makes a page an
	// article worth putting on the Kindle.
	minArticleChars = 800
	articleTimeout  = 20 * time.Second
	maxArticleBytes = 8 << 20
)

// transientError marks a fetch failure worth one retry: DNS, timeouts, 5xx and
// 408/429 responses. In a digest run a transient link stays queued.
type transientError struct{ err error }

func (e *transientError) Error() string { return e.err.Error() }
func (e *transientError) Unwrap() error { return e.err }

func isTransient(err error) bool {
	var t *transientError
	return errors.As(err, &t)
}

func newArticleClient() *http.Client { return &http.Client{Timeout: articleTimeout} }

// fetchArticle downloads one page and returns its main content as an HTML
// fragment plus the number of characters of text it holds. A transient failure
// is retried once; a permanent one is returned immediately.
func fetchArticle(ctx context.Context, hc *http.Client, rawURL string) (string, int, error) {
	content, _, chars, err := fetchArticleTitle(ctx, hc, rawURL)
	return content, chars, err
}

// fetchArticleTitle is fetchArticle plus the page's own title, which URL
// collections use because a fragment's first heading is often a section.
func fetchArticleTitle(ctx context.Context, hc *http.Client, rawURL string) (string, string, int, error) {
	var last error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return "", "", 0, ctx.Err()
			case <-time.After(time.Second):
			}
		}
		content, title, chars, err := getArticle(ctx, hc, rawURL)
		if err == nil {
			return content, title, chars, nil
		}
		last = err
		if !isTransient(err) {
			break
		}
	}
	return "", "", 0, last
}

func getArticle(ctx context.Context, hc *http.Client, rawURL string) (string, string, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", "", 0, fmt.Errorf("fetching %s: %w", rawURL, err)
	}
	req.Header.Set("User-Agent", chromeUserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	req.Header.Set("Accept-Language", "en")

	resp, err := hc.Do(req)
	if err != nil {
		return "", "", 0, &transientError{fmt.Errorf("fetching %s: %w", rawURL, err)}
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		err := fmt.Errorf("fetching %s: server returned %d", rawURL, resp.StatusCode)
		if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests ||
			resp.StatusCode == http.StatusRequestTimeout {
			return "", "", 0, &transientError{err}
		}
		return "", "", 0, err
	}

	contentType := resp.Header.Get("Content-Type")
	mediaType, _, _ := mime.ParseMediaType(contentType)
	if mediaType != "" && mediaType != "text/html" && mediaType != "application/xhtml+xml" &&
		mediaType != "text/plain" {
		return "", "", 0, fmt.Errorf("fetching %s: unsupported content type %q", rawURL, mediaType)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxArticleBytes))
	if err != nil {
		return "", "", 0, &transientError{fmt.Errorf("reading %s: %w", rawURL, err)}
	}
	if !isUTF8MediaType(contentType) {
		if decoded, err := charset.NewReader(bytes.NewReader(raw), contentType); err == nil {
			if b, err := io.ReadAll(decoded); err == nil {
				raw = b
			}
		}
	}
	if mediaType == "text/plain" {
		text := string(raw)
		return plainEmailHTML(text), "", utf8.RuneCountInString(strings.TrimSpace(text)), nil
	}
	return extractArticleTitle(raw, rawURL)
}

func isUTF8MediaType(contentType string) bool {
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil || params["charset"] == "" {
		return false // let the sniffer look for a meta tag
	}
	label := strings.ToLower(params["charset"])
	return label == "utf-8" || label == "utf8" || label == "us-ascii"
}

// extractArticle picks the page's main content and returns it as a fragment.
func extractArticle(raw []byte, pageURL string) (string, int, error) {
	fragment, _, chars, err := extractArticleTitle(raw, pageURL)
	return fragment, chars, err
}

// extractArticleTitle also returns the page's <title>/og:title, captured before
// the boilerplate (and the head) are dropped.
func extractArticleTitle(raw []byte, pageURL string) (string, string, int, error) {
	doc, err := html.Parse(bytes.NewReader(raw))
	if err != nil {
		return "", "", 0, fmt.Errorf("parsing %s: %w", pageURL, err)
	}
	title := pageTitle(doc)
	body := findElement(doc, "body")
	if body == nil {
		body = doc
	}
	dropArticleBoilerplate(body)

	node := mainContentNode(body)
	absolutizeURLs(node, pageURL)
	fragment, err := renderChildren(node)
	if err != nil {
		return "", "", 0, fmt.Errorf("rendering %s: %w", pageURL, err)
	}
	return fragment, title, textChars(node), nil
}

// pageTitle prefers og:title because <title> often carries a site suffix.
func pageTitle(doc *html.Node) string {
	og := ""
	var title string
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && og == "" && n.Data == "meta" {
			prop := strings.ToLower(strings.TrimSpace(elementAttr(n, "property")))
			name := strings.ToLower(strings.TrimSpace(elementAttr(n, "name")))
			if prop == "og:title" || name == "twitter:title" {
				og = strings.TrimSpace(elementAttr(n, "content"))
			}
		}
		if n.Type == html.ElementNode && title == "" && n.Data == "title" {
			title = strings.Join(strings.Fields(nodeText(n)), " ")
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	if og != "" {
		return og
	}
	return title
}

var articleBoilerplate = map[string]bool{
	"script": true, "style": true, "noscript": true, "template": true,
	"svg": true, "iframe": true, "object": true, "embed": true,
	"form": true, "button": true, "input": true, "select": true,
	"textarea": true, "header": true, "footer": true, "nav": true,
	"aside": true, "dialog": true, "link": true, "meta": true,
}

func dropArticleBoilerplate(n *html.Node) {
	for c := n.FirstChild; c != nil; {
		next := c.NextSibling
		if c.Type == html.CommentNode || (c.Type == html.ElementNode && articleBoilerplate[c.Data]) {
			n.RemoveChild(c)
		} else {
			dropArticleBoilerplate(c)
		}
		c = next
	}
}

// mainContentNode is the richest <article>/<main> on the page, falling back to
// the whole body when the page has neither.
func mainContentNode(body *html.Node) *html.Node {
	var best *html.Node
	bestChars := 0
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && (n.Data == "article" || n.Data == "main") {
			if chars := textChars(n); chars > bestChars {
				best, bestChars = n, chars
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(body)
	if best == nil {
		return body
	}
	return best
}

func textChars(n *html.Node) int {
	count := 0
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.TextNode {
			count += utf8.RuneCountInString(n.Data)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return count
}

// absolutizeURLs resolves relative src/href values against the page URL.
func absolutizeURLs(n *html.Node, pageURL string) {
	base, err := url.Parse(pageURL)
	if err != nil || base.Host == "" {
		return
	}
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if node.Type == html.ElementNode {
			for _, key := range []string{"src", "href"} {
				value := elementAttr(node, key)
				if value == "" {
					continue
				}
				u, err := base.Parse(value)
				if err == nil && (u.Scheme == "http" || u.Scheme == "https") {
					setElementAttr(node, key, u.String())
				}
			}
		}
		for c := node.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
}

// nonArticleDomains are sites that never extract as an article: video, social
// posts, code and Q&A.
var nonArticleDomains = []string{
	"youtube.com", "youtu.be", "vimeo.com", "twitter.com", "x.com",
	"reddit.com", "github.com", "stackoverflow.com",
}

func isNonArticleURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	for _, domain := range nonArticleDomains {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}
