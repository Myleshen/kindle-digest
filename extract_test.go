package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestExtractArticlePicksMainContent(t *testing.T) {
	page := `<!doctype html><html><head><title>t</title><style>x{}</style></head>
<body>
<nav><a href="/">Home</a><a href="/about">About</a></nav>
<header>Site masthead</header>
<div class="ad">Sponsored! Buy things!</div>
<main>
  <article>
    <h1>Real article</h1>` +
		strings.Repeat("<p>Sentence with enough words to count as article text.</p>", 20) +
		`<p><img src="/images/photo.png" alt="p"></p>
    <p><a href="/more">Read more</a></p>
  </article>
</main>
<footer>Copyright noise here</footer>
</body></html>`

	fragment, chars, err := extractArticle([]byte(page), "https://example.org/posts/one")
	if err != nil {
		t.Fatalf("extractArticle: %v", err)
	}
	if chars < minArticleChars {
		t.Fatalf("chars = %d, want at least %d", chars, minArticleChars)
	}
	for _, want := range []string{"Real article", `src="https://example.org/images/photo.png"`,
		`href="https://example.org/more"`} {
		if !strings.Contains(fragment, want) {
			t.Errorf("fragment missing %q:\n%s", want, fragment)
		}
	}
	for _, unwanted := range []string{"Site masthead", "Copyright noise", "Sponsored", "Home"} {
		if strings.Contains(fragment, unwanted) {
			t.Errorf("fragment still holds boilerplate %q", unwanted)
		}
	}
}

func TestExtractArticleFallsBackToBody(t *testing.T) {
	page := `<html><body><div>` + strings.Repeat("<p>Body text without article tags.</p>", 30) + `</div></body></html>`
	fragment, chars, err := extractArticle([]byte(page), "https://example.org/x")
	if err != nil {
		t.Fatalf("extractArticle: %v", err)
	}
	if chars < minArticleChars || !strings.Contains(fragment, "Body text") {
		t.Fatalf("chars=%d fragment=%q, want the body content", chars, fragment)
	}
}

func TestFetchArticleClassifiesErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, "<html><body><article><p>"+
				strings.Repeat("plenty of words for the threshold ", 40)+"</p></article></body></html>")
		case "/plain":
			w.Header().Set("Content-Type", "text/plain; charset=iso-8859-1")
			_, _ = io.WriteString(w, strings.Repeat("plain text body ", 60))
		case "/gone":
			w.WriteHeader(http.StatusGone)
		case "/boom":
			w.WriteHeader(http.StatusBadGateway)
		case "/pdf":
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = io.WriteString(w, "%PDF-1.4")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	hc := newArticleClient()
	ctx := context.Background()

	content, chars, err := fetchArticle(ctx, hc, srv.URL+"/ok")
	if err != nil || chars < minArticleChars || !strings.Contains(content, "plenty of words") {
		t.Fatalf("ok: chars=%d err=%v", chars, err)
	}
	if _, chars, err := fetchArticle(ctx, hc, srv.URL+"/plain"); err != nil || chars < minArticleChars {
		t.Fatalf("plain: chars=%d err=%v", chars, err)
	}
	if _, _, err := fetchArticle(ctx, hc, srv.URL+"/gone"); err == nil || isTransient(err) {
		t.Fatalf("410 error = %v, want a permanent error", err)
	}
	if _, _, err := fetchArticle(ctx, hc, srv.URL+"/boom"); err == nil || !isTransient(err) {
		t.Fatalf("502 error = %v, want a transient error", err)
	}
	if _, _, err := fetchArticle(ctx, hc, srv.URL+"/pdf"); err == nil || isTransient(err) {
		t.Fatalf("pdf error = %v, want a permanent error", err)
	}
	if _, _, err := fetchArticle(ctx, hc, "http://127.0.0.1:1/nope"); err == nil || !isTransient(err) {
		t.Fatalf("connection error = %v, want a transient error", err)
	}
}

func TestNonArticleDomainBlocklist(t *testing.T) {
	blocked := []string{
		"https://www.youtube.com/watch?v=1", "https://youtu.be/abc",
		"https://m.twitter.com/x", "https://x.com/someone/status/1",
		"https://old.reddit.com/r/golang/comments/1", "https://github.com/org/repo",
		"https://stackoverflow.com/questions/1", "https://player.vimeo.com/video/1",
	}
	for _, raw := range blocked {
		if !isNonArticleURL(raw) {
			t.Errorf("%s should be blocked", raw)
		}
	}
	allowed := []string{"https://example.org/a", "https://notyoutube.com/a", "https://github.io/a"}
	for _, raw := range allowed {
		if isNonArticleURL(raw) {
			t.Errorf("%s should be allowed", raw)
		}
	}
}
