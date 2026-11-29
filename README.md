# Bluesky Retention Policy

A command-line tool to automatically delete old posts from your Bluesky account based on a configurable retention policy.

## Features

- 🗑️ Delete posts older than a specified number of days (default: 90 days)
- 🔁 Optionally delete old reposts too (`-delete-reposts`, off by default)
- 🔍 Dry-run mode to preview what would be deleted
- 🔗 Clickable terminal links to review posts before deletion
- ⚡ Configurable rate limiting to respect API limits
- 🔄 Automatic retry with exponential backoff
- ⏱️ Configurable operation timeout
- 📊 Summary statistics of deleted and skipped posts

## Prerequisites

- Go 1.21 or later
- A Bluesky account
- A Bluesky app password (generated from Settings > App Passwords)

## Installation

### Building from source

```bash
# Clone or download the repository
cd bsky-retention

# Initialize Go modules
go mod init bsky-retention
go mod tidy

# Build for your platform
go build -o bsky-retention

# Build for Linux 64-bit
GOOS=linux GOARCH=amd64 go build -o bsky-retention-linux-amd64

# Build for ARM 64-bit
GOOS=linux GOARCH=arm64 go build -o bsky-retention-linux-arm64
```

## Setup

### 1. Create an app password

1. Go to [bsky.app/settings/app-passwords](https://bsky.app/settings/app-passwords)
2. Click "Add App Password"
3. Give it a name (e.g., "Retention Policy")
4. Copy the generated password

### 2. Create credentials file

Create a text file (e.g., `credentials.txt`) with two lines:

```
did:plc:your-did-here
your-app-password-here
```

To find your DID, visit:

```
https://bsky.social/xrpc/com.atproto.identity.resolveHandle?handle=yourusername.bsky.social
```

Or if you have a custom domain:

```
https://bsky.social/xrpc/com.atproto.identity.resolveHandle?handle=yourdomain.com
```

**Note:** You can also use your handle (e.g., `username.bsky.social`) instead of your DID, but using the DID is more reliable.

## Usage

### Dry run (preview what would be deleted)

```bash
./bsky-retention -dry-run ./credentials.txt
```

This shows what posts would be deleted without actually deleting them. Each line includes:

- A clickable link to the post (in supported terminals)
- The post date
- A preview of the post text

### Actually delete posts

```bash
./bsky-retention ./credentials.txt
```

You will **not** be prompted to confirm before deletion begins.

### Custom retention period

Delete posts older than 180 days:

```bash
./bsky-retention -cutoff-days 180 ./credentials.txt
```

Delete posts older than 30 days:

```bash
./bsky-retention -cutoff-days 30 ./credentials.txt
```

### Adjust rate limiting

```bash
# Slower (5 requests per second)
./bsky-retention -qps 5.0 ./credentials.txt

# Faster (20 requests per second) - use cautiously
./bsky-retention -qps 20.0 ./credentials.txt
```

### Set custom timeout

```bash
# 30 minute timeout for large deletions
./bsky-retention -timeout 30m ./credentials.txt
```

## Running with Podman/Docker

For isolated execution without installing the binary directly on your system:

```bash
podman run --rm \
  --userns=keep-id \
  -v /opt/bsky-retention:/opt/bsky-retention:ro \
  --entrypoint /opt/bsky-retention/bsky-retention \
  alpine:latest \
  /opt/bsky-retention/credentials.txt
```

This mounts your credentials and binary from `/opt/bsky-retention` as read-only and runs the tool in an ephemeral Alpine
container.

## Automated Daily Deletion with systemd

To run the retention policy automatically each day, create these systemd unit files:

**`/etc/systemd/system/bsky-retention.service`**

```ini
[Unit]
Description=Delete old Bluesky posts
After=network-online.target
Wants=network-online.target

[Service]
Type=oneshot
ExecStart=/usr/bin/podman run --rm \
  --userns=keep-id \
  -v /opt/bsky-retention:/opt/bsky-retention:ro \
  --entrypoint /opt/bsky-retention/bsky-retention \
  alpine:latest \
  /opt/bsky-retention/credentials.txt

[Install]
WantedBy=multi-user.target
```

**`/etc/systemd/system/bsky-retention.timer`**

```ini
[Unit]
Description=Delete old Bluesky posts daily

[Timer]
OnCalendar=*-*-* 00:03:00
RandomizedDelaySec=5m
Persistent=true

[Install]
WantedBy=timers.target
```

Enable and start the timer:

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now bsky-retention.timer
sudo systemctl status bsky-retention.timer
```

The timer will run daily at 00:03 (with up to 5 minutes of random delay). To customize the retention period or other
options, add flags before the credentials path in the service file (e.g., `-cutoff-days 180`).

## Command-line Options

| Flag | Default | Description |
|------|---------|-------------|
| `-dry-run` | `false` | Show what would be deleted without deleting |
| `-cutoff-days` | `90` | Delete posts older than this many days |
| `-qps` | `10.0` | Queries per second rate limit |
| `-timeout` | `10m` | Overall operation timeout (e.g., 10m, 1h, 30s) |
| `-delete-reposts` | `false` | Also delete your reposts older than the cutoff. A repost's age is when **you** reposted, not the original post's date |

## Examples

```bash
# Preview deletion of posts older than 1 year
./bsky-retention -dry-run -cutoff-days 365 ./credentials.txt

# Delete posts older than 6 months with slower rate limit
./bsky-retention -cutoff-days 180 -qps 5.0 ./credentials.txt

# Delete with extended timeout for large accounts
./bsky-retention -timeout 1h ./credentials.txt

# Preview deleting old posts AND old reposts
./bsky-retention -dry-run -delete-reposts ./credentials.txt
```

## How it works

1. Authenticates with Bluesky using your DID and app password
2. Fetches your author feed (your posts and replies)
3. Filters to only your own posts (skips others' posts in your feed)
4. Identifies posts older than the cutoff date
5. Deletes old posts with retry logic and rate limiting
6. With `-delete-reposts`: lists the repost records in your repo and deletes those you made before the cutoff
7. Provides summary of deleted and skipped posts (plus reposts, when enabled)

### What gets deleted

| Kind | Deleted? |
|------|----------|
| Your posts | ✅ When older than the cutoff |
| Your replies | ✅ When older than the cutoff |
| Your quote posts | ✅ When older than the cutoff (a quote post is an ordinary post that embeds another) |
| Your reposts | **Only with `-delete-reposts`**, aged by when you reposted |
| Likes, follows, blocks, lists | ❌ Never touched |

Reposts are read from your own repo (`com.atproto.repo.listRecords` on `app.bsky.feed.repost`), not from the author
feed: in the feed a repost carries the *original* post and its date, and reposts of deleted posts may not appear there at
all. Repost entries in the feed are always skipped, so reposting your own post never deletes the original early; the
original is judged by its own date.

## Supported Terminals with Clickable Links

The following terminals support clickable links in the output:

- ✅ iTerm2 (macOS)
- ✅ Terminal.app (macOS, recent versions)
- ✅ Alacritty
- ✅ kitty
- ✅ WezTerm
- ✅ Windows Terminal

If your terminal doesn't support clickable links, you'll just see plain text dates.

## Safety Features

- **Dry-run mode**: Preview deletions before committing
- **Only your posts**: Automatically filters out others' posts
- **Rate limiting**: Respects API limits to avoid throttling
- **Retry logic**: Handles transient errors gracefully
- **Timeout protection**: Prevents runaway operations

## Troubleshooting

### Authentication errors

- Make sure you're using an **app password**, not your account password
- Verify your DID is correct
- Check that the credentials file has no extra whitespace

### "Account not found" errors

These are expected for posts from other users that appear in your feed. The tool automatically skips these.

### Timeouts

If you have a very large account, increase the timeout:

```bash
./bsky-retention -timeout 30m ./credentials.txt
```

## Building for Different Platforms

```bash
# macOS (Intel)
GOOS=darwin GOARCH=amd64 go build -o bsky-retention-darwin-amd64

# macOS (Apple Silicon)
GOOS=darwin GOARCH=arm64 go build -o bsky-retention-darwin-arm64

# Linux 64-bit
GOOS=linux GOARCH=amd64 go build -o bsky-retention-linux-amd64

# Windows 64-bit
GOOS=windows GOARCH=amd64 go build -o bsky-retention-windows-amd64.exe
```

## License

This tool is provided as-is for personal use. Use at your own risk. MIT License.

## Credits

Built using the [indigo](https://github.com/bluesky-social/indigo) Bluesky client library.
