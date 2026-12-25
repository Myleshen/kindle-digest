package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"
)

var digestLocation = func() *time.Location {
	loc, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		// Asia/Kolkata has no DST; this keeps the tool working if tzdata is
		// somehow unavailable.
		return time.FixedZone("IST", 5*60*60+30*60)
	}
	return loc
}()

// options holds the command-line flags that select a run mode.
type options struct {
	feed         string
	limit        int
	send         bool
	generateOnly bool
	listFeeds    bool
	backfill     bool
	serve        string
	since        string
	until        string
	sinceTime    time.Time
	untilTime    time.Time
	lwSweep      bool
	lwSweepApply bool
	urls         []string
	urlTitle     string
}

func main() {
	configPath := flag.String("config", "config.json", "path to the JSON config file")
	feed := flag.String("feed", "", "export one feed's latest entries: feed id or title substring")
	limit := flag.Int("limit", defaultCollectionLimit, "number of entries to export with -feed (1-500)")
	send := flag.Bool("send", false, "email an on-demand run; without it on-demand runs are generate-only")
	listFeeds := flag.Bool("list-feeds", false, "print feed ids and titles, then exit")
	backfill := flag.Bool("backfill-manifests", false, "write manifests for old YYYY-MM-DD output directories, then exit")
	serve := flag.String("serve", "", "serve the web UI on this address (e.g. 0.0.0.0:8090)")
	since := flag.String("since", "", "window start: RFC3339, 2006-01-02T15:04 or 2006-01-02 (Asia/Kolkata)")
	until := flag.String("until", "", "window end, exclusive; same formats as -since (default now)")
	lwSweep := flag.Bool("linkwarden-sweep", false, "classify every Linkwarden link (dry run, no tag changes), then exit")
	lwSweepApply := flag.Bool("linkwarden-sweep-apply", false, "apply the Linkwarden sweep classification as tags, then exit")
	var urls []string
	flag.Func("url", "add a web page to a URL collection (repeatable; requires -send to email)", func(s string) error {
		urls = append(urls, s)
		return nil
	})
	title := flag.String("title", "", "book title for a URL collection (default \"Web Articles\")")
	flag.Parse()

	opts := options{
		feed:         *feed,
		limit:        *limit,
		send:         *send,
		listFeeds:    *listFeeds,
		backfill:     *backfill,
		serve:        *serve,
		since:        *since,
		until:        *until,
		lwSweep:      *lwSweep,
		lwSweepApply: *lwSweepApply,
		urls:         urls,
		urlTitle:     *title,
	}
	if err := run(*configPath, opts); err != nil {
		fmt.Fprintf(os.Stderr, "kindle-digest: %v\n", err)
		os.Exit(1)
	}
}

func run(configPath string, opts options) error {
	if opts.until != "" && opts.since == "" {
		return fmt.Errorf("-until requires -since")
	}
	var err error
	if opts.since != "" {
		if opts.sinceTime, err = parseWindowTime(opts.since); err != nil {
			return err
		}
	}
	if opts.until != "" {
		if opts.untilTime, err = parseWindowTime(opts.until); err != nil {
			return err
		}
	}
	if !opts.untilTime.IsZero() && opts.untilTime.Before(opts.sinceTime) {
		return fmt.Errorf("-until %s is before -since %s", opts.until, opts.since)
	}
	if opts.send && opts.feed == "" && opts.since == "" && len(opts.urls) == 0 {
		return fmt.Errorf("-send requires -feed, -since or -url (daily mode sends automatically from the config)")
	}
	if opts.lwSweep && opts.lwSweepApply {
		return fmt.Errorf("-linkwarden-sweep and -linkwarden-sweep-apply are mutually exclusive; the apply flag runs the sweep too")
	}

	started := time.Now()

	cfg, err := loadConfig(configPath)
	if err != nil {
		return err
	}
	log, err := newLogger(cfg.LogFile)
	if err != nil {
		return err
	}
	defer log.close()

	if n, err := pruneManifests(cfg.OutputDir, time.Now()); err != nil {
		log.error("pruning run manifests: %v", err)
	} else if n > 0 {
		log.info("pruned %d run manifest(s) older than %s", n, manifestRetention)
	}

	switch {
	case opts.backfill:
		client := newMinifluxClient(cfg.MinifluxURL, cfg.MinifluxAPIKey)
		n, err := backfillManifests(context.Background(), cfg.OutputDir, client, log)
		if err != nil {
			return err
		}
		log.info("backfill: wrote %d manifest(s)", n)
		return nil
	case opts.listFeeds:
		return runListFeeds(cfg, os.Stdout)
	case opts.serve != "":
		if cfg.WebToken == "" {
			return fmt.Errorf("web_token is required in the config when -serve is set")
		}
		return serveWeb(cfg, log, opts.serve)
	}
	unlock, err := acquireRunLock(cfg.OutputDir)
	if err != nil {
		return err
	}
	defer unlock()

	var result *runResult
	switch {
	case opts.lwSweep || opts.lwSweepApply:
		if !cfg.linkwardenEnabled() {
			return fmt.Errorf("linkwarden_url and linkwarden_token are required for the Linkwarden sweep")
		}
		return runLinkwardenSweep(cfg, log, opts.lwSweepApply)
	case len(opts.urls) > 0:
		result, err = runURLs(cfg, log, started, opts)
	case opts.feed != "":
		result, err = runCollection(cfg, log, started, opts)
	default:
		result, err = runDigest(cfg, log, started, opts)
	}
	if err != nil {
		log.fileOnly("fatal: %v", err)
		notifyRun(cfg, log, result, err)
		return err
	}
	notifyRun(cfg, log, result, nil)
	return nil
}

// sortEntriesByFeed orders a digest by feed title, case-insensitively, then
// newest first within each feed.
func sortEntriesByFeed(entries []apiEntry, feeds map[int64]apiFeed) {
	title := func(e apiEntry) string { return displayFeedTitle(feeds[e.FeedID]) }
	sort.SliceStable(entries, func(i, j int) bool {
		ai, aj := title(entries[i]), title(entries[j])
		li, lj := strings.ToLower(ai), strings.ToLower(aj)
		if li != lj {
			return li < lj
		}
		if ai != aj {
			return ai < aj
		}
		return entries[i].PublishedAt.After(entries[j].PublishedAt)
	})
}

// displayFeedTitle is the feed name used in sections and separators.
func displayFeedTitle(feed apiFeed) string {
	if feed.Title == "" {
		return "Unknown feed"
	}
	return feed.Title
}

// runResult is what a digest or collection run produced, for logging and the
// web UI's status page.
type runResult struct {
	Entries    int
	Parts      []*part
	TotalBytes int64
	Mode       string
	Duration   time.Duration
	Windowed   bool
	// Title is the notification title: the run's base, or "Daily Digest
	// ready" for a plain daily run.
	Title string
	// Emails is how many email newsletters made it into the digest.
	Emails int
}

func runDigest(cfg *Config, log *logger, started time.Time, opts options) (*runResult, error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	now := time.Now().In(digestLocation)
	dateLabel := now.Format("2 Jan 2006")
	windowed := !opts.sinceTime.IsZero()
	kind := kindDaily
	if windowed {
		kind = kindWindowed
	}
	since, until := now.Add(-24*time.Hour), now
	if windowed {
		since = opts.sinceTime
		until = opts.untilTime
		if until.IsZero() {
			until = now
		}
	}

	client := newMinifluxClient(cfg.MinifluxURL, cfg.MinifluxAPIKey)
	fetchStart := time.Now()
	feeds, err := client.fetchFeeds(ctx)
	if err != nil {
		return nil, err
	}
	entries, err := client.fetchEntriesWindow(ctx, since, until)
	if err != nil {
		return nil, err
	}
	filtered := entries[:0]
	for _, e := range entries {
		if withinWindow(e.PublishedAt, since, until) {
			filtered = append(filtered, e)
		}
	}
	entries = filtered

	if !windowed {
		merged, baseline, added, sweepErr := mergeLateArrivals(ctx, client, cfg.OutputDir, since, entries)
		entries = merged
		if sweepErr != nil {
			log.error("late arrivals: %v", sweepErr)
		} else if added > 0 {
			log.info("late arrivals: %d added (baseline=%d, grace=%dh)", added, baseline, int64(lateGrace/time.Hour))
		}
	}

	var emailFailures, emailCount int
	if len(cfg.EmailSources) > 0 {
		emails, failures := collectEmails(func() (mailboxConn, error) {
			return newMailbox(cfg)
		}, cfg.EmailSources, since, until, cfg.MaxEmailsTotal, log)
		emailFailures = failures
		emailCount = len(emails)
		entries = append(entries, emailEntries(emails, feeds)...)
	}

	fetchDur := time.Since(fetchStart)

	var linkwarden *linkwardenPending
	var linkwardenFailures int
	var linkwardenDur time.Duration
	if cfg.linkwardenEnabled() {
		lwStart := time.Now()
		linkwarden, linkwardenFailures = collectLinkwarden(ctx, cfg, log, deliveredLinkwardenIDs(cfg.OutputDir))
		linkwardenDur = time.Since(lwStart)
		entries = append(entries, linkwardenEntries(linkwarden, feeds)...)
	}
	sourceFailure := func() error {
		return errors.Join(emailFailureError(emailFailures), linkwardenFailureError(linkwardenFailures))
	}

	if len(entries) == 0 {
		log.info("no entries in window (published in [%s, %s))",
			since.Format(time.RFC3339), until.Format(time.RFC3339))
		return &runResult{Windowed: windowed}, sourceFailure()
	}

	log.info("fetched %d entries from %d feeds (published in [%s, %s))",
		len(entries), len(feeds), since.Format(time.RFC3339), until.Format(time.RFC3339))

	summaries := newSummarizer(cfg.SummaryAPIKey, log)
	var dedupeDur time.Duration
	if summaries != nil {
		dedupeStart := time.Now()
		entries = summaries.dedupeEntries(ctx, entries, feeds, log)
		dedupeDur = time.Since(dedupeStart)
	}
	sortEntriesByFeed(entries, feeds)

	downloads := newImageDownloader()
	prepareStart := time.Now()
	prepared, err := prepareAll(ctx, entries, feeds, cfg.MaxPartBytes, downloads, summaries, log)
	if err != nil {
		return nil, err
	}
	prepareDur := time.Since(prepareStart)

	outDir := filepath.Join(cfg.OutputDir, now.Format("2006-01-02"))
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, fmt.Errorf("creating output directory %s: %w", outDir, err)
	}

	base := "Daily Digest - " + dateLabel
	subject := "Daily Digest — " + dateLabel
	if windowed {
		base = windowedDigestBase(since, until)
		subject = base
	}

	p := &packer{
		maxPart:  cfg.MaxPartBytes,
		baseName: base,
		build: func(entries []*preparedEntry, dst string) (int64, error) {
			return buildDigestEPUB(ctx, entries, base, dateLabel, dst)
		},
		shrink: func(e *preparedEntry) bool {
			return e.shrinkToFit(cfg.MaxPartBytes)
		},
	}
	packStart := time.Now()
	parts, err := p.pack(prepared, outDir)
	if err != nil {
		return nil, fmt.Errorf("packing digest: %w", err)
	}
	buildDur := time.Since(packStart)

	var totalBytes int64
	for i, pt := range parts {
		totalBytes += pt.size
		log.info("wrote part %d/%d: %s (%d bytes, %d entries)",
			i+1, len(parts), filepath.Base(pt.path), pt.size, len(pt.entries))
	}

	notifyTitle := base
	if !windowed {
		notifyTitle = "Daily Digest ready"
	}
	result := &runResult{
		Entries:    len(prepared),
		Parts:      parts,
		TotalBytes: totalBytes,
		Mode:       "generate-only",
		Duration:   time.Since(started).Round(time.Millisecond),
		Windowed:   windowed,
		Title:      notifyTitle,
		Emails:     emailCount,
	}
	if !opts.generateOnly && digestSendEnabled(cfg, windowed, opts.send) {
		result.Mode = "send"
		m := &mailer{cfg: cfg, log: log, interval: sendInterval}
		if err := sendMailer(m, ctx, parts, subject); err != nil {
			return result, err
		}
		// Only a sent digest moves Linkwarden tags. Generate-only runs and
		// failed sends leave every link exactly where the user put it.
		linkwardenFailures += applyLinkwardenMutations(ctx, cfg, log, linkwarden, parts)
	} else if windowed && cfg.sendMode() {
		log.info("send skipped: on-demand runs are generate-only without -send")
	} else if cfg.KindleEmail == "" {
		log.info("send skipped: kindle_email is empty (generate-only mode)")
	} else {
		log.info("send skipped: SMTP settings are incomplete (generate-only mode)")
	}

	if err := recordRunManifest(cfg, base, kind, result.Mode, since, until, parts); err != nil {
		return result, fmt.Errorf("writing run manifest: %w", err)
	}

	log.info("summary: entries=%d parts=%d bytes=%d mode=%s duration=%s",
		len(prepared), len(parts), totalBytes, result.Mode, result.Duration)
	log.info("timings: fetch=%.1fs linkwarden=%.1fs dedupe=%.1fs prepare=%.1fs build=%.1fs total=%.1fs",
		fetchDur.Seconds(), linkwardenDur.Seconds(), dedupeDur.Seconds(), prepareDur.Seconds(),
		buildDur.Seconds(), time.Since(started).Seconds())
	if err := sourceFailure(); err != nil {
		log.error("sources: the digest above was built without the failed source(s): %v", err)
		return result, err
	}
	return result, nil
}

// emailFailureError makes IMAP trouble exit non-zero without blocking the RSS
// digest or the send.
func emailFailureError(failures int) error {
	if failures == 0 {
		return nil
	}
	return fmt.Errorf("email collection had %d error(s); see the log", failures)
}

// linkwardenFailureError is the same policy for the Linkwarden source: the
// digest still builds and sends, and the run exits non-zero.
func linkwardenFailureError(failures int) error {
	if failures == 0 {
		return nil
	}
	return fmt.Errorf("linkwarden had %d error(s); see the log", failures)
}
