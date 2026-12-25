package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSummarizeSuccess(t *testing.T) {
	var gotAuth, gotUA, gotSession string
	var gotReq summaryRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotUA = r.Header.Get("User-Agent")
		gotSession = r.Header.Get("x-opencode-session")
		if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
			t.Errorf("decoding request: %v", err)
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"  First sentence.\n\nSecond   sentence.  "}}]}`)
	}))
	defer srv.Close()

	log := &logger{buf: &bytes.Buffer{}}
	s := newSummarizer("test-key", log)
	s.endpoint = srv.URL
	s.retryBase = time.Millisecond
	var slept []time.Duration
	s.sleep = func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		return nil
	}

	longBody := strings.Repeat("word ", 2000) + "ENDMARK"
	got := s.summarize(context.Background(), "Clickbait headline", longBody)
	if got != "First sentence. Second sentence." {
		t.Errorf("summary = %q, want cleaned two sentences", got)
	}
	if gotAuth != "Bearer test-key" {
		t.Errorf("Authorization = %q", gotAuth)
	}
	if gotUA != "kindle-digest/1.0" {
		t.Errorf("User-Agent = %q", gotUA)
	}
	if !strings.HasPrefix(gotSession, "ses_") {
		t.Errorf("x-opencode-session = %q, want ses_ prefix", gotSession)
	}
	if gotReq.Model != "deepseek-v4.1-flash" {
		t.Errorf("model = %q", gotReq.Model)
	}
	if gotReq.MaxTokens <= 0 {
		t.Errorf("max_tokens = %d, want positive", gotReq.MaxTokens)
	}
	if len(gotReq.Messages) != 2 {
		t.Fatalf("messages = %d, want 2", len(gotReq.Messages))
	}
	user := gotReq.Messages[1].Content
	if !strings.Contains(user, "Title: Clickbait headline") {
		t.Error("user prompt is missing the title")
	}
	if strings.Contains(user, "ENDMARK") {
		t.Error("long article was not truncated before sending")
	}
	if len(slept) != 0 {
		t.Errorf("slept %v on success, want none", slept)
	}
	if log.buf.(*bytes.Buffer).Len() != 0 {
		t.Errorf("logged on success: %q", log.buf.(*bytes.Buffer).String())
	}
}

func TestSummarizeRetriesServerErrorThenSucceeds(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			http.Error(w, "busy", http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"Recovered summary."}}]}`)
	}))
	defer srv.Close()

	s := newSummarizer("test-key", &logger{buf: &bytes.Buffer{}})
	s.endpoint = srv.URL
	s.retryBase = time.Millisecond
	var slept []time.Duration
	s.sleep = func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		return nil
	}

	if got := s.summarize(context.Background(), "Title", "Body text."); got != "Recovered summary." {
		t.Errorf("summary = %q, want recovered summary", got)
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("attempts = %d, want 2", got)
	}
	if len(slept) != 1 || slept[0] != time.Millisecond {
		t.Errorf("sleeps = %v, want one 1ms wait", slept)
	}
}

func TestSummarizeGivesUpAfterThreeAttempts(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "down", http.StatusBadGateway)
	}))
	defer srv.Close()

	log := &logger{buf: &bytes.Buffer{}}
	s := newSummarizer("test-key", log)
	s.endpoint = srv.URL
	s.retryBase = time.Millisecond
	var slept []time.Duration
	s.sleep = func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		return nil
	}

	if got := s.summarize(context.Background(), "Title", "Body text."); got != "" {
		t.Errorf("summary = %q, want empty after failure", got)
	}
	if got := calls.Load(); got != summaryAttempts {
		t.Errorf("attempts = %d, want %d", got, summaryAttempts)
	}
	if len(slept) != summaryAttempts-1 {
		t.Errorf("sleeps = %d, want %d", len(slept), summaryAttempts-1)
	}
	if !strings.Contains(log.buf.(*bytes.Buffer).String(), "failed after 3 attempt(s)") {
		t.Errorf("log = %q, want failure warning", log.buf.(*bytes.Buffer).String())
	}
}

func TestSummarizeDoesNotRetryAuthFailure(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer srv.Close()

	log := &logger{buf: &bytes.Buffer{}}
	s := newSummarizer("bad-key", log)
	s.endpoint = srv.URL
	s.retryBase = time.Millisecond
	s.sleep = func(context.Context, time.Duration) error {
		t.Error("sleep called for non-retryable status")
		return nil
	}

	if got := s.summarize(context.Background(), "Title", "Body text."); got != "" {
		t.Errorf("summary = %q, want empty", got)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("attempts = %d, want 1", got)
	}
	if !strings.Contains(log.buf.(*bytes.Buffer).String(), "401") {
		t.Errorf("log = %q, want 401 warning", log.buf.(*bytes.Buffer).String())
	}
}

func TestSummarizeHonorsRetryAfter(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "4")
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"After wait."}}]}`)
	}))
	defer srv.Close()

	s := newSummarizer("test-key", &logger{buf: &bytes.Buffer{}})
	s.endpoint = srv.URL
	s.retryBase = time.Millisecond
	var slept []time.Duration
	s.sleep = func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		return nil
	}

	if got := s.summarize(context.Background(), "Title", "Body text."); got != "After wait." {
		t.Errorf("summary = %q", got)
	}
	if len(slept) != 1 || slept[0] != 4*time.Second {
		t.Errorf("sleeps = %v, want one 4s Retry-After wait", slept)
	}
}

func TestSummarizeRetriesNetworkError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	srv.Close()

	log := &logger{buf: &bytes.Buffer{}}
	s := newSummarizer("test-key", log)
	s.endpoint = srv.URL
	s.retryBase = time.Millisecond
	s.sleep = func(context.Context, time.Duration) error { return nil }

	if got := s.summarize(context.Background(), "Title", "Body text."); got != "" {
		t.Errorf("summary = %q, want empty", got)
	}
	if !strings.Contains(log.buf.(*bytes.Buffer).String(), "failed after 3 attempt(s)") {
		t.Errorf("log = %q, want failure warning", log.buf.(*bytes.Buffer).String())
	}
}

func TestSummarizeSpacesRequestStarts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"Summary."}}]}`)
	}))
	defer srv.Close()

	s := newSummarizer("test-key", &logger{buf: &bytes.Buffer{}})
	s.endpoint = srv.URL
	s.retryBase = time.Millisecond
	s.startGap = time.Hour
	var slept []time.Duration
	s.sleep = func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		return nil
	}

	if got := s.summarize(context.Background(), "Title", "Body text."); got != "Summary." {
		t.Fatalf("first summary = %q", got)
	}
	if len(slept) != 0 {
		t.Fatalf("first request slept %v, want none", slept)
	}
	if got := s.summarize(context.Background(), "Title", "Body text."); got != "Summary." {
		t.Fatalf("second summary = %q", got)
	}
	if len(slept) != 1 || slept[0] <= 50*time.Minute || slept[0] > time.Hour {
		t.Errorf("spacing sleep = %v, want one wait near an hour", slept)
	}
}

func TestSummarizeSharesCooldownAcrossWorkers(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "4")
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"Recovered."}}]}`)
	}))
	defer srv.Close()

	s := newSummarizer("test-key", &logger{buf: &bytes.Buffer{}})
	s.endpoint = srv.URL
	s.retryBase = time.Millisecond
	s.startGap = 0
	var mu sync.Mutex
	var slept []time.Duration
	firstSleep := make(chan struct{})
	var signalOnce sync.Once
	s.sleep = func(_ context.Context, d time.Duration) error {
		mu.Lock()
		slept = append(slept, d)
		mu.Unlock()
		if d == 4*time.Second {
			signalOnce.Do(func() { close(firstSleep) })
		}
		return nil
	}

	first := make(chan string, 1)
	go func() {
		first <- s.summarize(context.Background(), "Title", "Body text.")
	}()
	select {
	case <-firstSleep:
	case <-time.After(2 * time.Second):
		t.Fatal("first worker never hit the Retry-After sleep")
	}

	second := make(chan string, 1)
	go func() {
		second <- s.summarize(context.Background(), "Title", "Body text.")
	}()
	for _, ch := range []chan string{first, second} {
		select {
		case got := <-ch:
			if got != "Recovered." {
				t.Errorf("summary = %q, want recovered", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("worker did not finish")
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(slept) != 2 {
		t.Fatalf("sleeps = %v, want first Retry-After plus shared cooldown for second worker", slept)
	}
	if slept[0] != 4*time.Second {
		t.Errorf("first sleep = %v, want 4s", slept[0])
	}
	if slept[1] <= 3*time.Second || slept[1] > 4*time.Second {
		t.Errorf("second worker cooldown sleep = %v, want just under 4s", slept[1])
	}
}

func TestNewSummarizerDisabledWhenKeyEmpty(t *testing.T) {
	for _, key := range []string{"", "   "} {
		if s := newSummarizer(key, &logger{buf: &bytes.Buffer{}}); s != nil {
			t.Errorf("newSummarizer(%q) = %v, want nil", key, s)
		}
	}
	var s *summarizer
	if got := s.summarize(context.Background(), "Title", "Body text."); got != "" {
		t.Errorf("nil summarizer returned %q, want empty", got)
	}
}

func TestIndexHTMLSummaries(t *testing.T) {
	base := time.Now()
	got := indexHTML([]articleRef{
		{filename: "a.xhtml", entry: &preparedEntry{
			Title: "Alpha", FeedTitle: "Feed", Published: base,
			Summary: `Two <b>facts</b> & "more"`,
		}},
		{filename: "b.xhtml", entry: &preparedEntry{
			Title: "Beta", FeedTitle: "Feed", Published: base,
		}},
	})
	const want = `<div class="index-summary">Two &lt;b&gt;facts&lt;/b&gt; &amp; &#34;more&#34;</div>`
	if !strings.Contains(got, want) {
		t.Errorf("index missing escaped summary %q:\n%s", want, got)
	}
	if strings.Contains(got, "<b>facts</b>") {
		t.Error("summary HTML was not escaped")
	}
	if n := strings.Count(got, `class="index-summary"`); n != 1 {
		t.Errorf("index-summary divs = %d, want 1 (empty summaries omitted)", n)
	}
	if !strings.Contains(digestCSS, ".index-summary") {
		t.Error("digest CSS does not style .index-summary")
	}
}
