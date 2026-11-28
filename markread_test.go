package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

type markCall struct {
	Method string
	Path   string
	Token  string
	Status string
	IDs    []int64
}

type markRecorder struct {
	mu     sync.Mutex
	calls  []markCall
	status int
	body   string
}

func (rec *markRecorder) handler(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("reading mark body: %v", err)
			return
		}
		var payload struct {
			EntryIDs []int64 `json:"entry_ids"`
			Status   string  `json:"status"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			t.Errorf("mark body is not JSON: %v: %s", err, raw)
		}
		rec.mu.Lock()
		rec.calls = append(rec.calls, markCall{
			Method: r.Method,
			Path:   r.URL.Path,
			Token:  r.Header.Get("X-Auth-Token"),
			Status: payload.Status,
			IDs:    payload.EntryIDs,
		})
		status, body := rec.status, rec.body
		rec.mu.Unlock()

		if status == 0 {
			status = http.StatusNoContent
		}
		w.WriteHeader(status)
		if body != "" {
			_, _ = fmt.Fprint(w, body)
		}
	}
}

func (rec *markRecorder) snapshot() []markCall {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return append([]markCall(nil), rec.calls...)
}

func (rec *markRecorder) reset() {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	rec.calls = nil
}

func TestMarkReadChunksAt100(t *testing.T) {
	rec := &markRecorder{}
	srv := httptest.NewServer(rec.handler(t))
	defer srv.Close()

	ids := make([]int64, 250)
	for i := range ids {
		ids[i] = int64(i + 1)
	}
	if err := newMinifluxClient(srv.URL, "secret").markRead(context.Background(), ids); err != nil {
		t.Fatalf("markRead: %v", err)
	}

	calls := rec.snapshot()
	if len(calls) != 3 {
		t.Fatalf("requests = %d, want 3 (100+100+50)", len(calls))
	}
	sizes := []int{len(calls[0].IDs), len(calls[1].IDs), len(calls[2].IDs)}
	if fmt.Sprint(sizes) != "[100 100 50]" {
		t.Errorf("chunk sizes = %v, want [100 100 50]", sizes)
	}
	for i, call := range calls {
		if call.Method != http.MethodPut || call.Path != "/v1/entries" ||
			call.Token != "secret" || call.Status != "read" {
			t.Errorf("call %d = %+v, want PUT /v1/entries as read with token", i, call)
		}
	}
	var got []int64
	for _, call := range calls {
		got = append(got, call.IDs...)
	}
	if fmt.Sprint(got) != fmt.Sprint(ids) {
		t.Errorf("marked ids = %v, want the input ids in order", got)
	}
}

func TestMarkReadSurfacesNon2xx(t *testing.T) {
	rec := &markRecorder{status: http.StatusBadGateway, body: "miniflux exploded"}
	srv := httptest.NewServer(rec.handler(t))
	defer srv.Close()

	err := newMinifluxClient(srv.URL, "secret").markRead(context.Background(), []int64{1, 2})
	if err == nil {
		t.Fatal("markRead succeeded on 502, want an error")
	}
	for _, want := range []string{"502", "miniflux exploded"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
}

func writeTestManifest(t *testing.T, out string, parts []manifestPart) string {
	t.Helper()
	id, err := writeRunManifest(out, runManifest{
		CreatedAt: time.Now(),
		Title:     "Test digest",
		Mode:      "generate-only",
		Parts:     parts,
	})
	if err != nil {
		t.Fatalf("writeRunManifest: %v", err)
	}
	return id
}

func newMarkWebApp(t *testing.T) (*webApp, *httptest.Server, *markRecorder) {
	t.Helper()
	rec := &markRecorder{}
	markSrv := httptest.NewServer(rec.handler(t))
	t.Cleanup(markSrv.Close)
	a, srv := newTestWebApp(t)
	a.cfg.MinifluxURL = markSrv.URL
	a.cfg.MinifluxAPIKey = "secret"
	return a, srv, rec
}

// loginNoRedirect signs in and returns a client that exposes the 303 instead
// of following it, so the flash can be asserted.
func loginNoRedirect(t *testing.T, srv *httptest.Server) *http.Client {
	t.Helper()
	client := newWebClient(t)
	login(t, client, srv)
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return client
}

func postMark(t *testing.T, client *http.Client, srv *httptest.Server, form url.Values) (*http.Response, url.Values) {
	t.Helper()
	resp, err := client.PostForm(srv.URL+"/mark-read", form)
	if err != nil {
		t.Fatalf("POST /mark-read: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST /mark-read status = %d, want 303", resp.StatusCode)
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("parsing redirect: %v", err)
	}
	return resp, loc.Query()
}

func TestMarkReadEndpointRequiresAuth(t *testing.T) {
	_, srv, rec := newMarkWebApp(t)
	resp, err := http.PostForm(srv.URL+"/mark-read", url.Values{"manifest": {"x"}})
	if err != nil {
		t.Fatalf("unauth POST: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("unauthenticated POST /mark-read = %d, want 401", resp.StatusCode)
	}
	if calls := rec.snapshot(); len(calls) != 0 {
		t.Errorf("unauthenticated request made %d API calls", len(calls))
	}
}

func TestMarkReadEndpointPartAndWhole(t *testing.T) {
	a, srv, rec := newMarkWebApp(t)
	client := loginNoRedirect(t, srv)
	id := writeTestManifest(t, a.cfg.OutputDir, []manifestPart{
		{File: "p0.epub", Entries: []int64{101, 102}, Feeds: []string{"Alpha"}},
		{File: "p1.epub", Entries: []int64{103, 104}, Feeds: []string{"Beta"}},
	})

	_, q := postMark(t, client, srv, url.Values{"manifest": {id}, "part": {"1"}})
	if got := q.Get("flash"); got != "Marked 2 entries as read." {
		t.Errorf("part flash = %q, want Marked 2 entries as read.", got)
	}
	if q.Get("flash_err") != "" {
		t.Errorf("part flash_err = %q, want empty", q.Get("flash_err"))
	}
	calls := rec.snapshot()
	if len(calls) != 1 || fmt.Sprint(calls[0].IDs) != "[103 104]" {
		t.Fatalf("part 1 calls = %+v, want one call with [103 104]", calls)
	}
	if calls[0].Status != "read" || calls[0].Method != http.MethodPut {
		t.Errorf("part call = %+v, want PUT status read", calls[0])
	}

	rec.reset()
	_, q = postMark(t, client, srv, url.Values{"manifest": {id}})
	if got := q.Get("flash"); got != "Marked 4 entries as read." {
		t.Errorf("whole flash = %q, want Marked 4 entries as read.", got)
	}
	calls = rec.snapshot()
	if len(calls) != 1 || fmt.Sprint(calls[0].IDs) != "[101 102 103 104]" {
		t.Errorf("whole digest calls = %+v, want [101 102 103 104]", calls)
	}
}

func TestMarkReadEndpointTraversal(t *testing.T) {
	_, srv, rec := newMarkWebApp(t)
	client := loginNoRedirect(t, srv)

	for _, bad := range []string{"../config", "../../etc/passwd", "/etc/passwd", "", "sub/dir"} {
		_, q := postMark(t, client, srv, url.Values{"manifest": {bad}})
		if q.Get("flash_err") == "" {
			t.Errorf("manifest %q was not rejected", bad)
		}
	}
	if calls := rec.snapshot(); len(calls) != 0 {
		t.Errorf("traversal attempts made %d API calls", len(calls))
	}
}

func TestMarkReadEndpointSurfacesAPIError(t *testing.T) {
	a, srv, rec := newMarkWebApp(t)
	client := loginNoRedirect(t, srv)
	id := writeTestManifest(t, a.cfg.OutputDir, []manifestPart{
		{File: "p0.epub", Entries: []int64{7}},
	})
	rec.status = http.StatusInternalServerError
	rec.body = "db is down"

	_, q := postMark(t, client, srv, url.Values{"manifest": {id}})
	flash := q.Get("flash")
	if q.Get("flash_err") == "" {
		t.Error("API failure did not set flash_err")
	}
	for _, want := range []string{"500", "db is down"} {
		if !strings.Contains(flash, want) {
			t.Errorf("flash %q does not contain %q", flash, want)
		}
	}
	if strings.Contains(flash, "Marked") {
		t.Errorf("flash claims success on failure: %q", flash)
	}
}

func TestMarkReadEndpointEmailOnlyPart(t *testing.T) {
	a, srv, rec := newMarkWebApp(t)
	client := loginNoRedirect(t, srv)
	id := writeTestManifest(t, a.cfg.OutputDir, []manifestPart{
		{File: "emails.epub", Entries: []int64{}, EmailCount: 2},
	})

	_, q := postMark(t, client, srv, url.Values{"manifest": {id}})
	if q.Get("flash_err") == "" || !strings.Contains(q.Get("flash"), "No Miniflux entries") {
		t.Errorf("email-only flash = %q err=%q, want a no-entries error",
			q.Get("flash"), q.Get("flash_err"))
	}
	if calls := rec.snapshot(); len(calls) != 0 {
		t.Errorf("email-only digest made %d API calls", len(calls))
	}
}

func TestMarkReadEndpointBadPart(t *testing.T) {
	a, srv, rec := newMarkWebApp(t)
	client := loginNoRedirect(t, srv)
	id := writeTestManifest(t, a.cfg.OutputDir, []manifestPart{
		{File: "p0.epub", Entries: []int64{1}},
	})
	for _, part := range []string{"1", "-1", "nope"} {
		_, q := postMark(t, client, srv, url.Values{"manifest": {id}, "part": {part}})
		if q.Get("flash_err") == "" {
			t.Errorf("part %q was accepted, want an error", part)
		}
	}
	if calls := rec.snapshot(); len(calls) != 0 {
		t.Errorf("bad part attempts made %d API calls", len(calls))
	}
}

func TestMarkReadEndpointDoesNotNeedRunLock(t *testing.T) {
	a, srv, _ := newMarkWebApp(t)
	client := loginNoRedirect(t, srv)
	id := writeTestManifest(t, a.cfg.OutputDir, []manifestPart{
		{File: "p0.epub", Entries: []int64{5}},
	})

	// A digest run holds the flock; marking read must still complete.
	unlock, err := acquireRunLock(a.cfg.OutputDir)
	if err != nil {
		t.Fatalf("acquireRunLock: %v", err)
	}
	defer unlock()

	_, q := postMark(t, client, srv, url.Values{"manifest": {id}})
	if got := q.Get("flash"); got != "Marked 1 entry as read." {
		t.Errorf("flash while lock held = %q, want success", got)
	}
}
