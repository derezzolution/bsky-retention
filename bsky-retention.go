package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/avast/retry-go/v4"
	"github.com/bluesky-social/indigo/api/atproto"
	"github.com/bluesky-social/indigo/api/bsky"
	"github.com/bluesky-social/indigo/xrpc"
	"golang.org/x/term"
	"golang.org/x/time/rate"
)

type Config struct {
	DryRun  bool
	Timeout time.Duration
	Handle  string
	Pass    string
	Cutoff  time.Time
	QPS     float64
}

type Cleaner struct {
	client  *xrpc.Client
	limiter *rate.Limiter
	config  *Config
	stats   Stats
}

type Stats struct {
	Deleted int
	Skipped int
}

func main() {
	cfg, err := parseFlags()
	if err != nil {
		log.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), cfg.Timeout)
	defer cancel()

	client, err := createAuthenticatedClient(ctx, cfg)
	if err != nil {
		log.Fatal(err)
	}

	cleaner := &Cleaner{
		client:  client,
		limiter: rate.NewLimiter(rate.Limit(cfg.QPS), int(cfg.QPS*2)),
		config:  cfg,
	}

	if err := cleaner.Run(ctx); err != nil {
		log.Fatal(err)
	}

	fmt.Printf("\nDeleted: %d, Skipped: %d\n", cleaner.stats.Deleted, cleaner.stats.Skipped)
}

func parseFlags() (*Config, error) {
	dryRun := flag.Bool("dry-run", false, "show what would be deleted without deleting")
	timeout := flag.Duration("timeout", 10*time.Minute, "overall operation timeout")
	cutoffDays := flag.Int("cutoff-days", 90, "delete posts older than this many days")
	qps := flag.Float64("qps", 10.0, "queries per second rate limit")
	flag.Parse()

	if flag.NArg() != 1 {
		return nil, fmt.Errorf("usage: %s [flags] <creds-file>\n  creds-file format: line 1=handle, line 2=app-password", os.Args[0])
	}

	handle, pass, err := readCredentials(flag.Arg(0))
	if err != nil {
		return nil, err
	}

	return &Config{
		DryRun:  *dryRun,
		Timeout: *timeout,
		Handle:  handle,
		Pass:    pass,
		Cutoff:  time.Now().UTC().AddDate(0, 0, -*cutoffDays),
		QPS:     *qps,
	}, nil
}

func readCredentials(path string) (string, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", "", err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Scan()
	handle := strings.TrimSpace(sc.Text())
	sc.Scan()
	pass := strings.TrimSpace(sc.Text())

	if handle == "" || pass == "" {
		return "", "", fmt.Errorf("file must contain two non-empty lines: handle, then app-password")
	}

	return handle, pass, nil
}

func createAuthenticatedClient(ctx context.Context, cfg *Config) (*xrpc.Client, error) {
	xrp := &xrpc.Client{Host: "https://bsky.social"}

	// Use a shorter, separate timeout just for auth
	authCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	session, err := atproto.ServerCreateSession(authCtx, xrp,
		&atproto.ServerCreateSession_Input{
			Identifier: cfg.Handle,
			Password:   cfg.Pass,
		})
	if err != nil {
		return nil, fmt.Errorf("auth failed: %w", err)
	}

	// Set the auth token on the client for subsequent requests
	xrp.Auth = &xrpc.AuthInfo{
		AccessJwt:  session.AccessJwt,
		RefreshJwt: session.RefreshJwt,
		Handle:     session.Handle,
		Did:        session.Did,
	}

	return xrp, nil
}

func (c *Cleaner) Run(ctx context.Context) error {
	cursor := ""
	limit := int64(100)
	filter := "posts_with_replies"

	for {
		feed, err := bsky.FeedGetAuthorFeed(ctx, c.client, c.config.Handle, cursor, filter, false, limit)
		if err != nil {
			return err
		}
		if len(feed.Feed) == 0 {
			break
		}

		if err := c.processFeed(ctx, feed.Feed); err != nil {
			return err
		}

		if feed.Cursor == nil || *feed.Cursor == "" {
			break
		}
		cursor = *feed.Cursor
	}
	return nil
}

func (c *Cleaner) processFeed(ctx context.Context, items []*bsky.FeedDefs_FeedViewPost) error {
	for _, item := range items {
		// Extract createdAt from the record
		var createdAt string
		var text string
		if rec, ok := item.Post.Record.Val.(*bsky.FeedPost); ok {
			createdAt = rec.CreatedAt
			text = rec.Text
		} else {
			log.Printf("skip non-post record: %s", item.Post.Uri)
			continue
		}

		ts, err := time.Parse(time.RFC3339, createdAt)
		if err != nil {
			log.Printf("parse timestamp failed for %s: %v", item.Post.Uri, err)
			continue
		}

		// Only process posts from your own account
		if !strings.Contains(item.Post.Uri, c.client.Auth.Did) {
			c.stats.Skipped++
			continue
		}

		if ts.Before(c.config.Cutoff) {
			if err := c.deletePost(ctx, item.Post.Uri, ts, text); err != nil {
				log.Printf("delete failed %s: %v", item.Post.Uri, err)
				continue
			}
			c.stats.Deleted++
		} else {
			c.stats.Skipped++
		}
	}
	return nil
}

func (c *Cleaner) deletePost(ctx context.Context, uri string, timestamp time.Time, text string) error {
	// Truncate text to 80 chars for display
	preview := text
	if len(preview) > 80 {
		preview = preview[:77] + "..."
	}
	// Replace newlines with spaces for cleaner output
	preview = strings.ReplaceAll(preview, "\n", " ")

	dateStr := timestamp.Format("2006-01-02")

	// Convert at:// URI to https:// URL
	// at://did:plc:xyz/app.bsky.feed.post/rkey -> https://bsky.app/profile/did:plc:xyz/post/rkey
	parts := strings.Split(uri, "/")
	var webURL string
	if len(parts) == 5 {
		did := strings.TrimPrefix(parts[2], "")
		rkey := parts[4]
		webURL = fmt.Sprintf("https://bsky.app/profile/%s/post/%s", did, rkey)
	}

	// Use clickable OSC 8 links when running interactively, plain text otherwise
	// (journald and other non-TTY consumers can't render escape sequences)
	isTerminal := term.IsTerminal(int(os.Stdout.Fd()))
	var label string
	if isTerminal {
		label = fmt.Sprintf("\033]8;;%s\033\\[%s]\033]8;;\033\\", webURL, dateStr)
	} else {
		label = fmt.Sprintf("[%s] %s", dateStr, webURL)
	}

	if c.config.DryRun {
		fmt.Printf("would delete %s %s\n", label, preview)
		return nil
	}

	if err := c.limiter.Wait(ctx); err != nil {
		return err
	}

	// Parse URI: at://did:plc:xyz/app.bsky.feed.post/rkey
	if len(parts) != 5 {
		return fmt.Errorf("invalid URI format: %s", uri)
	}
	repo := strings.TrimPrefix(parts[2], "")
	collection := parts[3]
	rkey := parts[4]

	err := retry.Do(
		func() error {
			_, err := atproto.RepoDeleteRecord(ctx, c.client, &atproto.RepoDeleteRecord_Input{
				Repo:       repo,
				Collection: collection,
				Rkey:       rkey,
			})
			return err
		},
		retry.Attempts(3),
		retry.Delay(time.Second),
		retry.DelayType(retry.BackOffDelay),
		retry.Context(ctx),
	)

	if err == nil {
		fmt.Printf("deleted %s %s\n", label, preview)
	}

	return err
}

