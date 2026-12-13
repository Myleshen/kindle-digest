package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const testWebToken = "test-token"

func newTestWebApp(t *testing.T) (*webApp, *httptest.Server) {
	t.Helper()
	cfg := &Config{OutputDir: t.TempDir(), WebToken: testWebToken, MaxPartBytes: defaultMaxPartBytes}
	a := newWebApp(cfg, &logger{})
	a.feedsFn = func(_ context.Context) ([]apiFeed, error) {
		return []apiFeed{{ID: 13, Title: "Netflix"}, {ID: 42, Title: "Example Feed"}}, nil
	}
	srv := httptest.NewServer(a.Handler())
	t.Cleanup(srv.Close)
	return a, srv
}

func newWebClient(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookie jar: %v", err)
	}
	return &http.Client{Jar: jar, Timeout: 5 * time.Second}
}

func login(t *testing.T, client *http.Client, srv *httptest.Server) {
	t.Helper()
	resp, err := client.PostForm(srv.URL+"/login", url.Values{"token": {testWebToken}})
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login status = %d, want 200 after redirect", resp.StatusCode)
	}
}

func postRunJSON(t *testing.T, client *http.Client, srv *httptest.Server, form url.Values) (*http.Response, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/run", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatalf("building request: %v", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST /run: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	return resp, body
}

func waitIdle(t *testing.T, a *webApp) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		a.mu.Lock()
		idle := a.running == nil
		a.mu.Unlock()
		if idle {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("run did not finish")
}

func TestWebLogin(t *testing.T) {
	_, srv := newTestWebApp(t)
	client := newWebClient(t)

	resp, err := client.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "Access token") {
		t.Fatalf("unauthenticated home = %d, want login form:\n%s", resp.StatusCode, body)
	}

	wrong, err := client.PostForm(srv.URL+"/login", url.Values{"token": {"nope"}})
	if err != nil {
		t.Fatalf("wrong login: %v", err)
	}
	wrongBody := readBody(t, wrong)
	if wrong.StatusCode != http.StatusUnauthorized || !strings.Contains(wrongBody, "Invalid token.") {
		t.Fatalf("wrong token = %d %q, want 401 Invalid token.", wrong.StatusCode, wrongBody)
	}

	unauth, err := http.PostForm(srv.URL+"/run", url.Values{"mode": {"daily"}})
	if err != nil {
		t.Fatalf("unauth run: %v", err)
	}
	_ = unauth.Body.Close()
	if unauth.StatusCode != http.StatusUnauthorized {
		t.Errorf("unauthenticated POST /run = %d, want 401", unauth.StatusCode)
	}

	login(t, client, srv)
	home, err := client.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("home: %v", err)
	}
	homeBody := readBody(t, home)
	if !strings.Contains(homeBody, "Send today's digest now") || !strings.Contains(homeBody, "Custom run") {
		t.Fatalf("authenticated home is missing the dashboard:\n%s", homeBody)
	}
}

func TestWebFormValidation(t *testing.T) {
	a, srv := newTestWebApp(t)
	client := newWebClient(t)
	login(t, client, srv)

	cases := []url.Values{
		{"mode": {"custom"}, "since": {"2026-11-27"}, "until": {"2026-11-26"}, "limit": {"5"}},
		{"mode": {"custom"}, "since": {"not-a-date"}, "limit": {"5"}},
		{"mode": {"custom"}, "limit": {"0"}},
		{"mode": {"custom"}, "limit": {"501"}},
	}
	for _, form := range cases {
		resp, body := postRunJSON(t, client, srv, form)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("form %v status = %d, want 400", form, resp.StatusCode)
		}
		if msg, _ := body["error"].(string); msg == "" {
			t.Errorf("form %v returned no error message", form)
		}
	}

	// The no-JS path renders the inline field error.
	resp, err := client.PostForm(srv.URL+"/run", url.Values{
		"mode": {"custom"}, "since": {"2026-11-27"}, "until": {"2026-11-26"}, "limit": {"5"},
	})
	if err != nil {
		t.Fatalf("POST /run: %v", err)
	}
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "Until must be on or after since.") {
		t.Errorf("no-JS validation = %d, want inline until error:\n%s", resp.StatusCode, body)
	}
	a.mu.Lock()
	runs := len(a.runs)
	a.mu.Unlock()
	if runs != 0 {
		t.Errorf("validation started %d runs, want 0", runs)
	}
}

func TestWebGenerateOnlyRun(t *testing.T) {
	a, srv := newTestWebApp(t)
	client := newWebClient(t)
	login(t, client, srv)

	var got options
	a.runFn = func(opts options) (*runResult, error) {
		got = opts
		return &runResult{Entries: 5, Mode: "generate-only", Parts: []*part{{path: filepath.Join(a.cfg.OutputDir, "x.epub"), size: 1234}}, TotalBytes: 1234, Duration: 1500 * time.Millisecond}, nil
	}

	resp, body := postRunJSON(t, client, srv, url.Values{
		"mode": {"custom"}, "feed": {"13"}, "limit": {"5"},
	})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("start status = %d, want 202: %v", resp.StatusCode, body)
	}
	waitIdle(t, a)
	if !got.generateOnly || got.send {
		t.Errorf("opts send=%v generateOnly=%v, want generate-only", got.send, got.generateOnly)
	}
	if got.feed != "13" || got.limit != 5 {
		t.Errorf("opts feed=%q limit=%d, want 13, 5", got.feed, got.limit)
	}

	status := getStatus(t, client, srv)
	if !strings.Contains(status, "Success") || !strings.Contains(status, "Generated only") {
		t.Errorf("status does not show success/generated:\n%s", status)
	}
	if !strings.Contains(status, "x.epub") || !strings.Contains(status, "1.2 KB") {
		t.Errorf("status does not show part details:\n%s", status)
	}
}

func TestWebSingleFlight(t *testing.T) {
	a, srv := newTestWebApp(t)
	client := newWebClient(t)
	login(t, client, srv)

	release := make(chan struct{})
	var once sync.Once
	a.runFn = func(options) (*runResult, error) {
		<-release
		return &runResult{Entries: 1, Mode: "generate-only"}, nil
	}

	resp, body := postRunJSON(t, client, srv, url.Values{"mode": {"daily"}})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("first run status = %d, want 202: %v", resp.StatusCode, body)
	}
	resp2, body2 := postRunJSON(t, client, srv, url.Values{"mode": {"daily"}})
	if resp2.StatusCode != http.StatusConflict {
		t.Errorf("second run status = %d, want 409", resp2.StatusCode)
	}
	if msg, _ := body2["error"].(string); !strings.Contains(msg, "already in progress") {
		t.Errorf("second run error = %q, want in-progress message", msg)
	}
	once.Do(func() { close(release) })
	waitIdle(t, a)
}

func TestWebFailureRendering(t *testing.T) {
	a, srv := newTestWebApp(t)
	client := newWebClient(t)
	login(t, client, srv)

	a.runFn = func(options) (*runResult, error) {
		return nil, errors.New("miniflux said boom")
	}
	resp, _ := postRunJSON(t, client, srv, url.Values{"mode": {"daily"}})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("start status = %d, want 202", resp.StatusCode)
	}
	waitIdle(t, a)

	status := getStatus(t, client, srv)
	if !strings.Contains(status, "Failed") || !strings.Contains(status, "miniflux said boom") {
		t.Errorf("failure status does not show the error:\n%s", status)
	}
	if !strings.Contains(status, "miniflux said boom") {
		t.Error("failed run missing from recent runs")
	}
}

func TestWebRunsCappedAtFive(t *testing.T) {
	a, srv := newTestWebApp(t)
	client := newWebClient(t)
	login(t, client, srv)

	a.runFn = func(options) (*runResult, error) {
		return &runResult{Entries: 1, Mode: "generate-only"}, nil
	}
	for i := 0; i < 6; i++ {
		resp, _ := postRunJSON(t, client, srv, url.Values{"mode": {"daily"}})
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("run %d status = %d, want 202", i+1, resp.StatusCode)
		}
		waitIdle(t, a)
	}
	a.mu.Lock()
	runs := len(a.runs)
	a.mu.Unlock()
	if runs != maxWebRuns {
		t.Errorf("remembered runs = %d, want %d", runs, maxWebRuns)
	}
}

func TestWebURLRun(t *testing.T) {
	a, srv := newTestWebApp(t)
	client := newWebClient(t)
	login(t, client, srv)

	var got options
	a.runFn = func(o options) (*runResult, error) {
		got = o
		return &runResult{Entries: 2, Mode: "generate-only"}, nil
	}
	resp, _ := postRunJSON(t, client, srv, url.Values{
		"mode":      {"urls"},
		"urls":      {"https://a.example/one\nhttps://b.example/two\n"},
		"url_title": {"Reading"},
	})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("URL run status = %d, want 202", resp.StatusCode)
	}
	waitIdle(t, a)
	if len(got.urls) != 2 || got.urls[0] != "https://a.example/one" || got.urls[1] != "https://b.example/two" {
		t.Errorf("urls = %v", got.urls)
	}
	if got.urlTitle != "Reading" {
		t.Errorf("urlTitle = %q, want Reading", got.urlTitle)
	}
	if got.send {
		t.Error("send should be off when the checkbox is unchecked")
	}
}

func TestWebURLRunNeedsURLs(t *testing.T) {
	_, srv := newTestWebApp(t)
	client := newWebClient(t)
	login(t, client, srv)

	resp, body := postRunJSON(t, client, srv, url.Values{"mode": {"urls"}, "urls": {"  \n "}})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty URL run status = %d, want 400", resp.StatusCode)
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "URL") {
		t.Errorf("error = %q", msg)
	}
}

func TestWebDownloadFile(t *testing.T) {
	a, srv := newTestWebApp(t)
	dir := filepath.Join(a.cfg.OutputDir, "2026-12-13")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	name := "Book - 13 Dec 2026 1455, Part 1.epub"
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("epub-bytes"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	client := newWebClient(t)
	login(t, client, srv)
	resp, err := client.Get(srv.URL + "/files/" + url.PathEscape(name))
	if err != nil {
		t.Fatalf("GET file: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "epub-bytes" {
		t.Errorf("download = %d %q", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/epub+zip" {
		t.Errorf("content type = %q", ct)
	}

	missing, err := client.Get(srv.URL + "/files/not-here.epub")
	if err != nil {
		t.Fatalf("GET missing: %v", err)
	}
	_ = missing.Body.Close()
	if missing.StatusCode != http.StatusNotFound {
		t.Errorf("missing file = %d, want 404", missing.StatusCode)
	}

	anon := &http.Client{Timeout: 5 * time.Second}
	unauth, err := anon.Get(srv.URL + "/files/" + url.PathEscape(name))
	if err != nil {
		t.Fatalf("anonymous GET: %v", err)
	}
	loginBody, _ := io.ReadAll(unauth.Body)
	_ = unauth.Body.Close()
	if !strings.Contains(string(loginBody), "Sign in") {
		t.Error("anonymous GET did not serve the login page")
	}
}

func TestWebSendFile(t *testing.T) {
	a, srv := newTestWebApp(t)
	a.cfg.KindleEmail = "kindle@example.com"
	a.cfg.SMTPHost, a.cfg.SMTPPort = "smtp.example.com", 587
	a.cfg.SMTPUsername, a.cfg.SMTPPassword, a.cfg.SMTPFrom = "u", "p", "from@example.com"

	dir := filepath.Join(a.cfg.OutputDir, "2026-12-13")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	name := "Book - 13 Dec 2026 1455, Part 1.epub"
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("epub-bytes"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	old := sendMailer
	defer func() { sendMailer = old }()
	var sentPath, sentSubject string
	sendMailer = func(_ *mailer, _ context.Context, parts []*part, subject string) error {
		sentPath, sentSubject = parts[0].path, subject
		return nil
	}

	client := newWebClient(t)
	login(t, client, srv)
	resp, err := client.PostForm(srv.URL+"/send-file", url.Values{"file": {name}})
	if err != nil {
		t.Fatalf("POST /send-file: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "Sent") {
		t.Errorf("send file response = %d", resp.StatusCode)
	}
	if sentPath != path {
		t.Errorf("sent path = %q, want %q", sentPath, path)
	}
	if sentSubject != "Book - 13 Dec 2026 1455" {
		t.Errorf("subject = %q", sentSubject)
	}
}

func TestFindOutputFileRejectsTraversal(t *testing.T) {
	dir := t.TempDir()
	if _, ok := findOutputFile(dir, "../secret.epub"); ok {
		t.Error("accepted a traversal name")
	}
	if _, ok := findOutputFile(dir, "notes.txt"); ok {
		t.Error("accepted a non-EPUB name")
	}
}

func TestServeRequiresWebToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	cfg := `{"miniflux_url":"https://example.org","miniflux_api_key":"k","output_dir":"` + t.TempDir() + `"}`
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatalf("writing config: %v", err)
	}
	err := run(path, options{serve: "127.0.0.1:0"})
	if err == nil || !strings.Contains(err.Error(), "web_token is required") {
		t.Errorf("run error = %v, want web_token requirement", err)
	}
}

func getStatus(t *testing.T, client *http.Client, srv *httptest.Server) string {
	t.Helper()
	resp, err := client.Get(srv.URL + "/api/status")
	if err != nil {
		t.Fatalf("GET /api/status: %v", err)
	}
	var body struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		_ = resp.Body.Close()
		t.Fatalf("decoding status: %v", err)
	}
	_ = resp.Body.Close()
	return body.Status
}

func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading body: %v", err)
	}
	return string(b)
}
