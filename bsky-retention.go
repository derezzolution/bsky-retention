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
	DryRun        bool
	Timeout       time.Duration
	Handle        string
	Pass          string
	Cutoff        time.Time
	QPS           float64
	DeleteReposts bool
}

type Cleaner struct {
	client  *xrpc.Client
	limiter *rate.Limiter
	config  *Config
	stats   Stats
}

type Stats struct {
	Deleted        int
	Skipped        int
	RepostsDeleted int
	RepostsSkipped int
}

const (
	postCollection   = "app.bsky.feed.post"
	repostCollection = "app.bsky.feed.repost"
)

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
	if cfg.DeleteReposts {
		fmt.Printf("Reposts deleted: %d, Reposts skipped: %d\n", cleaner.stats.RepostsDeleted, cleaner.stats.RepostsSkipped)
	}
}

func parseFlags() (*Config, error) {
	dryRun := flag.Bool("dry-run", false, "show what would be deleted without deleting")
	timeout := flag.Duration("timeout", 10*time.Minute, "overall operation timeout")
	cutoffDays := flag.Int("cutoff-days", 90, "delete posts older than this many days")
	qps := flag.Float64("qps", 10.0, "queries per second rate limit")
	deleteReposts := flag.Bool("delete-reposts", false, "also delete your reposts older than the cutoff (age = when you reposted)")
	flag.Parse()

	if flag.NArg() != 1 {
		return nil, fmt.Errorf("usage: %s [flags] <creds-file>\n  creds-file format: line 1=handle, line 2=app-password", os.Args[0])
	}

	handle, pass, err := readCredentials(flag.Arg(0))
	if err != nil {
		return nil, err
	}

	return &Config{
		DryRun:        *dryRun,
		Timeout:       *timeout,
		Handle:        handle,
		Pass:          pass,
		Cutoff:        time.Now().UTC().AddDate(0, 0, -*cutoffDays),
		QPS:           *qps,
		DeleteReposts: *deleteReposts,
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

	if c.config.DeleteReposts {
		return c.processReposts(ctx)
	}
	return nil
}

func (c *Cleaner) processFeed(ctx context.Context, items []*bsky.FeedDefs_FeedViewPost) error {
	for _, item := range items {
		// Repost entries carry the ORIGINAL post in item.Post (someone else's,
		// or your own when you reposted yourself) and the repost itself only in
		// item.Reason. They are never a post record to delete here: your own
		// originals also appear as their own entries, and repost records are
		// handled by processReposts when -delete-reposts is set.
		if item.Reason != nil {
			c.stats.Skipped++
			continue
		}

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

// processReposts lists the repost records in your own repo and deletes those
// created before the cutoff.
//
// WHY listRecords instead of the author feed: in getAuthorFeed a repost only
// shows up as item.Reason (FeedDefs_ReasonRepost), whose Uri field is optional
// (indigo api/bsky/feeddefs.go:202-208), and the feed's timestamps describe the
// original post, not the repost. The repost record (app.bsky.feed.repost) has
// its own createdAt (indigo api/bsky/feedrepost.go:16-21), so the repost's age
// is when you reposted. Inference (not verified against a live account):
// reposts whose subject was deleted or blocked are omitted from the feed but
// still exist in the repo, so listRecords also catches those.
func (c *Cleaner) processReposts(ctx context.Context) error {
	repo := c.client.Auth.Did
	cursor := ""
	for {
		out, err := atproto.RepoListRecords(ctx, c.client, repostCollection, cursor, 100, repo, false)
		if err != nil {
			return fmt.Errorf("list reposts: %w", err)
		}
		if len(out.Records) == 0 {
			break
		}

		for _, r := range out.Records {
			var rec *bsky.FeedRepost
			if r.Value != nil {
				rec, _ = r.Value.Val.(*bsky.FeedRepost)
			}
			if rec == nil {
				log.Printf("skip non-repost record: %s", r.Uri)
				c.stats.RepostsSkipped++
				continue
			}

			ts, err := time.Parse(time.RFC3339, rec.CreatedAt)
			if err != nil {
				log.Printf("parse timestamp failed for %s: %v", r.Uri, err)
				c.stats.RepostsSkipped++
				continue
			}

			if !ts.Before(c.config.Cutoff) {
				c.stats.RepostsSkipped++
				continue
			}

			subject := ""
			if rec.Subject != nil {
				subject = rec.Subject.Uri
			}
			if err := c.deleteRepost(ctx, r.Uri, ts, subject); err != nil {
				log.Printf("delete repost failed %s: %v", r.Uri, err)
				continue
			}
			c.stats.RepostsDeleted++
		}

		if out.Cursor == nil || *out.Cursor == "" {
			break
		}
		cursor = *out.Cursor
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

	return c.deleteRecord(ctx, uri, timestamp, postWebURL(uri), preview)
}

// deleteRepost deletes one of your repost records. The link shown is the
// reposted (subject) post, since a repost record has no page of its own.
func (c *Cleaner) deleteRepost(ctx context.Context, uri string, timestamp time.Time, subjectURI string) error {
	return c.deleteRecord(ctx, uri, timestamp, postWebURL(subjectURI), "(repost)")
}

// deleteRecord prints the record (or, in dry-run mode, only prints it) and
// deletes it with rate limiting and bounded retries.
func (c *Cleaner) deleteRecord(ctx context.Context, uri string, timestamp time.Time, webURL, preview string) error {
	dateStr := timestamp.Format("2006-01-02")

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

	repo, collection, rkey, err := parseATURI(uri)
	if err != nil {
		return err
	}

	if err := c.limiter.Wait(ctx); err != nil {
		return err
	}

	err = retry.Do(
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

// parseATURI splits at://<repo>/<collection>/<rkey>.
func parseATURI(uri string) (repo, collection, rkey string, err error) {
	parts := strings.Split(uri, "/")
	if len(parts) != 5 || parts[0] != "at:" || parts[1] != "" {
		return "", "", "", fmt.Errorf("invalid URI format: %s", uri)
	}
	return parts[2], parts[3], parts[4], nil
}

// postWebURL converts a post's at:// URI to its bsky.app page:
// at://did:plc:xyz/app.bsky.feed.post/rkey -> https://bsky.app/profile/did:plc:xyz/post/rkey
// It returns "" for anything that is not a post URI.
func postWebURL(uri string) string {
	repo, collection, rkey, err := parseATURI(uri)
	if err != nil || collection != postCollection {
		return ""
	}
	return fmt.Sprintf("https://bsky.app/profile/%s/post/%s", repo, rkey)
}
