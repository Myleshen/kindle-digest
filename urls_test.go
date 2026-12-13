package main

import (
	"bytes"
	"image"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func TestIsPublicIP(t *testing.T) {
	tests := []struct {
		ip   string
		want bool
	}{
		{"8.8.8.8", true},
		{"93.184.216.34", true},
		{"2606:4700:4700::1111", true},
		{"127.0.0.1", false},
		{"10.1.2.3", false},
		{"172.16.0.1", false},
		{"192.168.0.1", false},
		{"169.254.169.254", false},
		{"100.64.0.1", false},
		{"100.127.255.255", false},
		{"0.0.0.0", false},
		{"0.1.2.3", false},
		{"224.0.0.1", false},
		{"::1", false},
		{"fd00::1", false},
		{"fe80::1", false},
	}
	for _, tt := range tests {
		ip := net.ParseIP(tt.ip)
		if ip == nil {
			t.Fatalf("bad test ip %q", tt.ip)
		}
		if got := isPublicIP(ip); got != tt.want {
			t.Errorf("isPublicIP(%s) = %v, want %v", tt.ip, got, tt.want)
		}
	}
}

func TestValidatePublicURL(t *testing.T) {
	rejected := []string{
		"http://127.0.0.1/x",
		"http://10.0.0.1/",
		"http://192.168.1.1/",
		"http://169.254.169.254/latest/meta-data/",
		"http://100.64.0.1/",
		"http://0.0.0.0/",
		"http://[::1]/",
		"http://[fd00::1]/",
		"http://localhost/x",
		"file:///etc/passwd",
		"ftp://example.com/x",
		"/relative/path",
		"http:///nohost",
	}
	for _, raw := range rejected {
		if _, err := validatePublicURL(raw); err == nil {
			t.Errorf("validatePublicURL(%q) accepted a non-public URL", raw)
		}
	}

	if _, err := validatePublicURL("https://93.184.216.34/article"); err != nil {
		t.Errorf("validatePublicURL rejected a public IP: %v", err)
	}
}

func TestArticleContent(t *testing.T) {
	fragment := `<h1>  The Real Title  </h1><p>Body text.</p>`
	title, body := articleContent(fragment, "The Real Title", "https://example.com/post")
	if title != "The Real Title" {
		t.Fatalf("title = %q", title)
	}
	if strings.Contains(body, "The Real Title") {
		t.Fatalf("duplicate heading was not removed: %q", body)
	}
	if !strings.Contains(body, "Body text.") {
		t.Fatalf("body lost: %q", body)
	}

	// The page title wins over a section heading, which must stay in the body.
	title, body = articleContent(`<h1>What are agents?</h1><p>Body.</p>`,
		"Building effective agents", "https://example.com/post")
	if title != "Building effective agents" {
		t.Fatalf("page title lost: %q", title)
	}
	if !strings.Contains(body, "What are agents?") {
		t.Fatalf("section heading was removed: %q", body)
	}

	title, _ = articleContent(`<p>No heading.</p>`, "", "https://example.com/some-post-here/")
	if title != "some post here" {
		t.Fatalf("fallback title = %q", title)
	}

	title, _ = articleContent(`<p>Body.</p>`, "Your AI Product Needs Evals – Hamel’s Blog",
		"https://hamel.dev/blog/posts/evals/")
	if title != "Your AI Product Needs Evals" {
		t.Fatalf("site suffix kept: %q", title)
	}
}

func TestProcessImageWidth(t *testing.T) {
	out, err := processImageWidth(makeTestPNG(1600, 800, false), 1000)
	if err != nil {
		t.Fatalf("processImageWidth: %v", err)
	}
	img, _, err := image.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatalf("decoding output: %v", err)
	}
	if got := img.Bounds().Dx(); got != 1000 {
		t.Fatalf("width = %d, want 1000", got)
	}
}

func TestRunURLsBuildsEPUB(t *testing.T) {
	png := makeTestPNG(1600, 900, false)
	body := strings.Repeat("plenty of article words. ", 100)
	mux := http.NewServeMux()
	mux.HandleFunc("/post", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `<!doctype html><html><body><article>
<h1>Collected Article</h1>
<p>`+body+`</p>
<img src="/diagram.png" alt="diagram">
</article></body></html>`)
	})
	mux.HandleFunc("/diagram.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	oldGuard := urlGuard
	urlGuard = func(raw string) (*url.URL, error) { return url.Parse(raw) }
	defer func() { urlGuard = oldGuard }()

	cfg := &Config{OutputDir: t.TempDir(), MaxPartBytes: defaultMaxPartBytes}
	opts := options{urls: []string{srv.URL + "/post"}, urlTitle: "Test Book"}

	res, err := runURLs(cfg, &logger{buf: io.Discard}, time.Now(), opts)
	if err != nil {
		t.Fatalf("runURLs: %v", err)
	}
	if res.Entries != 1 || len(res.Parts) != 1 {
		t.Fatalf("entries=%d parts=%d, want 1 and 1", res.Entries, len(res.Parts))
	}
	if !strings.Contains(res.Parts[0].path, "Test Book") {
		t.Errorf("output path %q lost the book title", res.Parts[0].path)
	}
	info, err := os.Stat(res.Parts[0].path)
	if err != nil || info.Size() == 0 {
		t.Fatalf("EPUB not written: %v", err)
	}
}
