package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/bluesky-social/indigo/xrpc"
	"golang.org/x/time/rate"
)

const (
	me    = "did:plc:me"
	other = "did:plc:other"
)

// Fixed cutoff: everything dated before it is "old". No wall clock involved.
var cutoff = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

const (
	oldTS    = "2026-01-15T12:00:00Z"
	recentTS = "2026-11-01T12:00:00Z"
)

// fakePDS serves the three XRPC methods the cleaner calls and records deletes.
type fakePDS struct {
	t           *testing.T
	feed        []map[string]any
	repostPages [][]map[string]any // one slice per listRecords page
	listErr     bool

	mu         sync.Mutex
	deleted    []string // "collection/rkey"
	listCalls  int
	listCursor []string
}

func (f *fakePDS) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/xrpc/app.bsky.feed.getAuthorFeed", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(f.t, w, map[string]any{"feed": f.feed})
	})
	mux.HandleFunc("/xrpc/com.atproto.repo.listRecords", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		f.mu.Lock()
		f.listCalls++
		f.listCursor = append(f.listCursor, q.Get("cursor"))
		f.mu.Unlock()

		if q.Get("collection") != repostCollection || q.Get("repo") != me {
			f.t.Errorf("listRecords: unexpected params %v", q)
		}
		// 400, not 5xx: indigo's xrpc client retries 5xx with real backoff sleeps.
		if f.listErr {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(f.t, w, map[string]any{"error": "InvalidRequest", "message": "boom"})
			return
		}

		page := 0
		if c := q.Get("cursor"); c != "" {
			if _, err := fmt.Sscanf(c, "page%d", &page); err != nil {
				f.t.Errorf("bad cursor %q: %v", c, err)
			}
		}
		out := map[string]any{"records": []map[string]any{}}
		if page < len(f.repostPages) {
			out["records"] = f.repostPages[page]
			if page+1 < len(f.repostPages) {
				out["cursor"] = fmt.Sprintf("page%d", page+1)
			}
		}
		writeJSON(f.t, w, out)
	})
	mux.HandleFunc("/xrpc/com.atproto.repo.deleteRecord", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Repo, Collection, Rkey string }
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			f.t.Errorf("deleteRecord: decode body: %v", err)
		}
		if in.Repo != me {
			f.t.Errorf("deleteRecord: repo = %q, want %q", in.Repo, me)
		}
		f.mu.Lock()
		f.deleted = append(f.deleted, in.Collection+"/"+in.Rkey)
		f.mu.Unlock()
		writeJSON(f.t, w, map[string]any{})
	})
	return mux
}

func writeJSON(t *testing.T, w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Errorf("encode response: %v", err)
	}
}

func post(author, rkey, createdAt string) map[string]any {
	return map[string]any{
		"uri":       fmt.Sprintf("at://%s/app.bsky.feed.post/%s", author, rkey),
		"cid":       "bafy",
		"author":    map[string]any{"did": author, "handle": author},
		"indexedAt": createdAt,
		"record": map[string]any{
			"$type":     "app.bsky.feed.post",
			"text":      "text " + rkey,
			"createdAt": createdAt,
		},
	}
}

func feedItem(p map[string]any) map[string]any { return map[string]any{"post": p} }

func repostItem(p map[string]any) map[string]any {
	return map[string]any{
		"post": p,
		"reason": map[string]any{
			"$type":     "app.bsky.feed.defs#reasonRepost",
			"by":        map[string]any{"did": me, "handle": me},
			"indexedAt": recentTS,
		},
	}
}

func repostRecord(rkey, createdAt, subjectURI string) map[string]any {
	v := map[string]any{"$type": "app.bsky.feed.repost", "createdAt": createdAt}
	if subjectURI != "" {
		v["subject"] = map[string]any{"uri": subjectURI, "cid": "bafy"}
	}
	return map[string]any{
		"uri":   fmt.Sprintf("at://%s/app.bsky.feed.repost/%s", me, rkey),
		"cid":   "bafy",
		"value": v,
	}
}

func newCleaner(t *testing.T, f *fakePDS, cfg Config) *Cleaner {
	t.Helper()
	f.t = t
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	cfg.Cutoff = cutoff
	cfg.Handle = me
	return &Cleaner{
		client:  &xrpc.Client{Host: srv.URL, Auth: &xrpc.AuthInfo{Did: me}},
		limiter: rate.NewLimiter(rate.Inf, 1),
		config:  &cfg,
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Repost entries in the author feed must never delete anything: not the
// other author's post, and not your own original via a self-repost entry
// (the original is handled once, through its own feed entry).
func TestRun_FeedRepostEntriesIgnored_FlagOff(t *testing.T) {
	f := &fakePDS{
		feed: []map[string]any{
			feedItem(post(me, "oldmine", oldTS)),
			feedItem(post(me, "newmine", recentTS)),
			repostItem(post(other, "theirs", oldTS)),
			repostItem(post(me, "oldmine", oldTS)), // self-repost of the same post
		},
		repostPages: [][]map[string]any{{repostRecord("r1", oldTS, "")}},
	}
	c := newCleaner(t, f, Config{})

	if err := c.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if want := []string{"app.bsky.feed.post/oldmine"}; !equalStrings(f.deleted, want) {
		t.Errorf("deleted = %v, want %v", f.deleted, want)
	}
	if f.listCalls != 0 {
		t.Errorf("listRecords called %d times with -delete-reposts off, want 0", f.listCalls)
	}
	if c.stats.Deleted != 1 || c.stats.Skipped != 3 {
		t.Errorf("stats = %+v, want Deleted=1 Skipped=3", c.stats)
	}
}

func TestRun_DeleteReposts_Paginates(t *testing.T) {
	f := &fakePDS{
		repostPages: [][]map[string]any{
			{
				repostRecord("old1", oldTS, "at://"+other+"/app.bsky.feed.post/a"),
				repostRecord("new1", recentTS, "at://"+other+"/app.bsky.feed.post/b"),
			},
			{
				// Subject missing (e.g. malformed record): still deletable by age.
				repostRecord("old2", oldTS, ""),
			},
		},
	}
	c := newCleaner(t, f, Config{DeleteReposts: true})

	if err := c.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	want := []string{"app.bsky.feed.repost/old1", "app.bsky.feed.repost/old2"}
	if !equalStrings(f.deleted, want) {
		t.Errorf("deleted = %v, want %v", f.deleted, want)
	}
	if !equalStrings(f.listCursor, []string{"", "page1"}) {
		t.Errorf("listRecords cursors = %v, want [\"\" page1]", f.listCursor)
	}
	if c.stats.RepostsDeleted != 2 || c.stats.RepostsSkipped != 1 {
		t.Errorf("stats = %+v, want RepostsDeleted=2 RepostsSkipped=1", c.stats)
	}
}

// The repost's age is its own createdAt, not the original post's date.
func TestRun_DeleteReposts_AgeIsRepostTime(t *testing.T) {
	f := &fakePDS{
		repostPages: [][]map[string]any{{
			// Recent repost of an old post: keep.
			repostRecord("keep", recentTS, "at://"+other+"/app.bsky.feed.post/ancient"),
		}},
	}
	c := newCleaner(t, f, Config{DeleteReposts: true})

	if err := c.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.deleted) != 0 {
		t.Errorf("deleted = %v, want none", f.deleted)
	}
}

func TestRun_DeleteReposts_DryRunDeletesNothing(t *testing.T) {
	f := &fakePDS{
		feed:        []map[string]any{feedItem(post(me, "oldmine", oldTS))},
		repostPages: [][]map[string]any{{repostRecord("old1", oldTS, "")}},
	}
	c := newCleaner(t, f, Config{DeleteReposts: true, DryRun: true})

	if err := c.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.deleted) != 0 {
		t.Errorf("dry run deleted %v, want none", f.deleted)
	}
	if c.stats.Deleted != 1 || c.stats.RepostsDeleted != 1 {
		t.Errorf("stats = %+v, want Deleted=1 RepostsDeleted=1 (would-delete counts)", c.stats)
	}
}

func TestRun_DeleteReposts_ListErrorFails(t *testing.T) {
	f := &fakePDS{listErr: true}
	c := newCleaner(t, f, Config{DeleteReposts: true})

	if err := c.Run(context.Background()); err == nil {
		t.Fatal("Run: want error when listRecords fails, got nil")
	}
}

func TestParseATURI(t *testing.T) {
	tests := []struct {
		uri                    string
		repo, collection, rkey string
		wantErr                bool
	}{
		{uri: "at://did:plc:me/app.bsky.feed.repost/3abc", repo: "did:plc:me", collection: "app.bsky.feed.repost", rkey: "3abc"},
		{uri: "at://did:plc:me/app.bsky.feed.post", wantErr: true},
		{uri: "at://did:plc:me/app.bsky.feed.post/a/b", wantErr: true},
		{uri: "https://bsky.app/profile/x", wantErr: true},
		{uri: "", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.uri, func(t *testing.T) {
			repo, collection, rkey, err := parseATURI(tt.uri)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if repo != tt.repo || collection != tt.collection || rkey != tt.rkey {
				t.Errorf("got (%q, %q, %q), want (%q, %q, %q)", repo, collection, rkey, tt.repo, tt.collection, tt.rkey)
			}
		})
	}
}

func TestPostWebURL(t *testing.T) {
	if got, want := postWebURL("at://did:plc:me/app.bsky.feed.post/3abc"), "https://bsky.app/profile/did:plc:me/post/3abc"; got != want {
		t.Errorf("post: got %q, want %q", got, want)
	}
	if got := postWebURL("at://did:plc:me/app.bsky.feed.repost/3abc"); got != "" {
		t.Errorf("repost URI: got %q, want empty", got)
	}
}
