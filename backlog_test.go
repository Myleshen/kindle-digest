package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type backlogServer struct {
	mu    sync.Mutex
	gets  []url.Values
	puts  [][]int64
	total int
	ids   []int64
}

func (b *backlogServer) handler(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/entries" {
			t.Errorf("unexpected path %q", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet:
			q := r.URL.Query()
			b.mu.Lock()
			b.gets = append(b.gets, q)
			ids := append([]int64(nil), b.ids...)
			total := b.total
			if total == 0 {
				total = len(ids)
			}
			b.mu.Unlock()

			offset, _ := strconv.Atoi(q.Get("offset"))
			limit, _ := strconv.Atoi(q.Get("limit"))
			if limit <= 0 {
				limit = minifluxPageSize
			}
			entries := make([]apiEntry, 0, limit)
			for i := offset; i < len(ids) && i < offset+limit; i++ {
				entries = append(entries, apiEntry{ID: ids[i]})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(entriesPage{Total: total, Entries: entries})
		case http.MethodPut:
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
			if payload.Status != "read" {
				t.Errorf("mark status = %q, want read", payload.Status)
			}
			b.mu.Lock()
			b.puts = append(b.puts, payload.EntryIDs)
			b.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected method %q", r.Method)
		}
	}
}

func (b *backlogServer) snapshots() ([]url.Values, [][]int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]url.Values(nil), b.gets...), append([][]int64(nil), b.puts...)
}

func newBacklogWebApp(t *testing.T) (*webApp, *httptest.Server, *backlogServer) {
	t.Helper()
	rec := &backlogServer{}
	api := httptest.NewServer(rec.handler(t))
	t.Cleanup(api.Close)
	a, srv := newTestWebApp(t)
	a.cfg.MinifluxURL = api.URL
	a.cfg.MinifluxAPIKey = "secret"
	return a, srv, rec
}

func TestMarkBacklogEndpointRequiresAuth(t *testing.T) {
	_, srv, rec := newBacklogWebApp(t)
	resp, err := http.PostForm(srv.URL+"/mark-backlog", url.Values{"cutoff": {time.Now().Format(time.RFC3339)}})
	if err != nil {
		t.Fatalf("unauth POST: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("unauthenticated POST /mark-backlog = %d, want 401", resp.StatusCode)
	}
	gets, puts := rec.snapshots()
	if calls := len(gets) + len(puts); calls != 0 {
		t.Errorf("unauthenticated request made %d API calls", calls)
	}
}

func TestMarkBacklogMarksUnreadBeforeCutoffInChunks(t *testing.T) {
	_, srv, rec := newBacklogWebApp(t)
	rec.total = 250
	for i := 1; i <= 250; i++ {
		rec.ids = append(rec.ids, int64(i))
	}
	client := loginNoRedirect(t, srv)
	cutoff := time.Date(2026, 11, 28, 6, 45, 0, 0, digestLocation)

	resp, err := client.PostForm(srv.URL+"/mark-backlog", url.Values{"cutoff": {cutoff.Format(time.RFC3339)}})
	if err != nil {
		t.Fatalf("POST /mark-backlog: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303", resp.StatusCode)
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("parsing redirect: %v", err)
	}
	if got := loc.Query().Get("flash"); got != "Marked 250 older entries as read." {
		t.Errorf("flash = %q, want Marked 250 older entries as read.", got)
	}
	if loc.Query().Get("flash_err") != "" {
		t.Error("successful backlog mark set flash_err")
	}

	gets, puts := rec.snapshots()
	if len(gets) != 3 {
		t.Fatalf("GETs = %d, want 3 pages", len(gets))
	}
	for i, q := range gets {
		if q.Get("status") != "unread" {
			t.Errorf("page %d status = %q, want unread", i, q.Get("status"))
		}
		if q.Get("published_before") != strconv.FormatInt(cutoff.Unix(), 10) {
			t.Errorf("page %d published_before = %q, want %d", i, q.Get("published_before"), cutoff.Unix())
		}
		if want := strconv.Itoa(i * 100); q.Get("offset") != want {
			t.Errorf("page %d offset = %q, want %s", i, q.Get("offset"), want)
		}
	}
	if len(puts) != 3 {
		t.Fatalf("PUTs = %d, want 3 chunks", len(puts))
	}
	sizes := []int{len(puts[0]), len(puts[1]), len(puts[2])}
	if fmt.Sprint(sizes) != "[100 100 50]" {
		t.Errorf("chunk sizes = %v, want [100 100 50]", sizes)
	}
	var got []int64
	for _, chunk := range puts {
		got = append(got, chunk...)
	}
	if len(got) != 250 || got[0] != 1 || got[249] != 250 {
		t.Errorf("marked ids = %v, want 1..250", got)
	}
}

func TestMarkBacklogZeroUnread(t *testing.T) {
	_, srv, rec := newBacklogWebApp(t)
	client := loginNoRedirect(t, srv)
	cutoff := time.Date(2026, 11, 28, 6, 45, 0, 0, digestLocation)

	resp, err := client.PostForm(srv.URL+"/mark-backlog", url.Values{"cutoff": {cutoff.Format(time.RFC3339)}})
	if err != nil {
		t.Fatalf("POST /mark-backlog: %v", err)
	}
	_ = resp.Body.Close()
	loc, _ := url.Parse(resp.Header.Get("Location"))
	if got := loc.Query().Get("flash"); got != "Marked 0 older entries as read." {
		t.Errorf("flash = %q, want Marked 0 older entries as read.", got)
	}
	if _, puts := rec.snapshots(); len(puts) != 0 {
		t.Errorf("PUTs = %d, want none", len(puts))
	}
}

func TestMarkBacklogRejectsBadCutoff(t *testing.T) {
	_, srv, rec := newBacklogWebApp(t)
	client := loginNoRedirect(t, srv)
	resp, err := client.PostForm(srv.URL+"/mark-backlog", url.Values{"cutoff": {"yesterday"}})
	if err != nil {
		t.Fatalf("POST /mark-backlog: %v", err)
	}
	_ = resp.Body.Close()
	loc, _ := url.Parse(resp.Header.Get("Location"))
	if q := loc.Query(); q.Get("flash_err") == "" || q.Get("flash") == "" {
		t.Errorf("bad cutoff flash = %q, want an error", q.Get("flash"))
	}
	gets, puts := rec.snapshots()
	if len(gets)+len(puts) != 0 {
		t.Error("bad cutoff reached the API")
	}
}

func TestCountUnreadBeforeUsesPublishedBefore(t *testing.T) {
	rec := &backlogServer{total: 512}
	srv := httptest.NewServer(rec.handler(t))
	defer srv.Close()
	cutoff := time.Date(2026, 11, 28, 6, 45, 0, 0, digestLocation)

	n, err := newMinifluxClient(srv.URL, "secret").countUnreadBefore(context.Background(), cutoff)
	if err != nil {
		t.Fatalf("countUnreadBefore: %v", err)
	}
	if n != 512 {
		t.Errorf("count = %d, want 512", n)
	}
	gets, _ := rec.snapshots()
	if len(gets) != 1 {
		t.Fatalf("GETs = %d, want 1", len(gets))
	}
	q := gets[0]
	if q.Get("status") != "unread" || q.Get("published_before") != strconv.FormatInt(cutoff.Unix(), 10) {
		t.Errorf("count query = %v, want status=unread and published_before=%d", q, cutoff.Unix())
	}
}

func writeDatedManifest(t *testing.T, out string, since time.Time) string {
	t.Helper()
	id, err := writeRunManifest(out, runManifest{
		CreatedAt: since.Add(24 * time.Hour),
		Title:     "Daily Digest - today",
		Mode:      "send",
		Since:     manifestTime(since),
		Until:     manifestTime(since.Add(24 * time.Hour)),
		Parts:     []manifestPart{{File: "today.epub", Entries: []int64{9}}},
	})
	if err != nil {
		t.Fatalf("writeRunManifest: %v", err)
	}
	return id
}

func TestBacklogCardShowsCountAndCutoff(t *testing.T) {
	a, srv := newTestWebApp(t)
	client := newWebClient(t)
	login(t, client, srv)
	cutoff := time.Date(2026, 11, 28, 6, 45, 0, 0, digestLocation)
	writeDatedManifest(t, a.cfg.OutputDir, cutoff)

	var gotCutoff time.Time
	a.backlogFn = func(_ context.Context, c time.Time) (int, error) {
		gotCutoff = c
		return 42, nil
	}

	resp, err := client.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	body := readBody(t, resp)
	if !gotCutoff.Equal(cutoff) {
		t.Errorf("backlog cutoff = %s, want the newest manifest's since %s", gotCutoff, cutoff)
	}
	cutoffValue := strings.ReplaceAll(cutoff.Format(time.RFC3339), "+", "&#43;")
	for _, want := range []string{
		"Older unread",
		"42 unread entries",
		"Mark 42 older entries as read",
		`action="/mark-backlog"`,
		`name="cutoff" value="` + cutoffValue + `"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard is missing %q", want)
		}
	}
}

func TestBacklogCardHiddenWithoutManifests(t *testing.T) {
	_, srv := newTestWebApp(t)
	client := newWebClient(t)
	login(t, client, srv)
	resp, err := client.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	if body := readBody(t, resp); strings.Contains(body, "Older unread") {
		t.Error("backlog card rendered without any manifest")
	}
}

func TestBacklogCardSurfacesCountError(t *testing.T) {
	a, srv := newTestWebApp(t)
	client := newWebClient(t)
	login(t, client, srv)
	writeDatedManifest(t, a.cfg.OutputDir, time.Now().Add(-24*time.Hour))
	a.backlogFn = func(context.Context, time.Time) (int, error) {
		return 0, fmt.Errorf("miniflux is down")
	}
	resp, err := client.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	body := readBody(t, resp)
	if !strings.Contains(body, "Could not count older unread entries") || !strings.Contains(body, "miniflux is down") {
		t.Error("dashboard did not surface the backlog count error")
	}
}

func TestDashboardShowsMarkedBadge(t *testing.T) {
	a, srv := newTestWebApp(t)
	client := newWebClient(t)
	login(t, client, srv)
	id := writeTestManifest(t, a.cfg.OutputDir, []manifestPart{
		{File: "p0.epub", Entries: []int64{1, 2}},
		{File: "p1.epub", Entries: []int64{3, 4}},
	})
	markedAt := time.Date(2026, 11, 28, 15, 4, 0, 0, digestLocation)
	if err := writeMarkedState(a.cfg.OutputDir, id, markedState{
		MarkedAt: markedAt,
		Entries:  4,
		Parts:    map[string]int{"0": 2, "1": 2},
	}); err != nil {
		t.Fatalf("writeMarkedState: %v", err)
	}

	resp, err := client.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	body := readBody(t, resp)
	for _, want := range []string{"✓ 4 of 4 marked read", "✓ 2", markedAt.In(digestLocation).Format("2 Jan 15:04")} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard is missing marked badge text %q", want)
		}
	}
	if strings.Contains(body, "Older unread") {
		t.Error("marked badge test manifest has no since, but the backlog card rendered")
	}
}

func TestMarkReadWritesMarkedState(t *testing.T) {
	a, srv, _ := newMarkWebApp(t)
	client := loginNoRedirect(t, srv)
	id := writeTestManifest(t, a.cfg.OutputDir, []manifestPart{
		{File: "p0.epub", Entries: []int64{101, 102}},
		{File: "p1.epub", Entries: []int64{103, 104}},
	})

	postMark(t, client, srv, url.Values{"manifest": {id}, "part": {"1"}})
	st, err := loadMarkedState(a.cfg.OutputDir, id)
	if err != nil || st == nil {
		t.Fatalf("marked state after part = %+v, %v; want a sidecar", st, err)
	}
	if st.Entries != 2 || st.Parts["1"] != 2 || st.Parts["0"] != 0 {
		t.Errorf("part sidecar = %+v, want entries 2 only in part 1", st)
	}
	if st.MarkedAt.IsZero() {
		t.Error("part sidecar has no marked_at")
	}

	postMark(t, client, srv, url.Values{"manifest": {id}})
	st, err = loadMarkedState(a.cfg.OutputDir, id)
	if err != nil || st == nil {
		t.Fatalf("marked state after whole = %+v, %v", st, err)
	}
	if st.Entries != 4 || st.Parts["0"] != 2 || st.Parts["1"] != 2 {
		t.Errorf("whole sidecar = %+v, want 4 entries across both parts", st)
	}
}
