# Git Cache Proxy

A distributed Git and LFS caching proxy for improving clone/fetch speeds across geographically distributed teams.

## Architecture

```
[Remote Client EMEA/APAC]
      │
      ▼
[Regional Cache Proxy]
  ├── Git mirror (bare repo, read-only for fetch)
  └── LFS cache (local disk)
      │
      │ (cache miss / push)
      ▼
[Central GitLab NCSA]
```

- **Fetch operations** are served from local mirrors
- **Push operations** are proxied to origin GitLab
- **LFS downloads** are cached locally and served from cache on subsequent requests
- **LFS uploads** go directly to origin

## Building

```bash
cd git-cache-proxy
go build -o git-cache-proxy ./cmd/proxy
```

## Configuration

Copy `config.example.json` to `config.json` and edit:

```json
{
  "server": {
    "host": "0.0.0.0",
    "port": 8080,
    "read_timeout": "30s",
    "write_timeout": "5m"
  },
  "gitlab": {
    "url": "https://gitlab.company.com",
    "service_token": "${GITLAB_TOKEN}"
  },
  "cache": {
    "lfs_path": "/var/cache/git-cache-proxy/lfs",
    "max_size_gb": 50,
    "ttl": "24h"
  },
  "mirrors": {
    "base_path": "/var/cache/git-cache-proxy/mirrors",
    "sync_interval": "5m"
  }
}
```

Environment variables are expanded in the config (e.g., `${GITLAB_TOKEN}`).

## Running

```bash
# Set your GitLab service account token
export GITLAB_TOKEN="glpat-xxxxxxxxxxxx"

# Run the proxy
./git-cache-proxy \
  -config config.json \
  -self-url https://git-emea.company.com \
  -webhook-secret "your-webhook-secret" \
  -debug
```

## GitLab Webhook Setup

To keep mirrors in sync on push:

1. Go to your GitLab project → Settings → Webhooks
2. URL: `https://git-emea.company.com/webhook/gitlab`
3. Secret token: same as `-webhook-secret`
4. Trigger: Push events
5. SSL verification: Enable

## Client Configuration

### Option 1: Per-repo LFS config

Add `.lfsconfig` to repo root:

```ini
[lfs]
    url = https://git-emea.company.com/group/project.git/info/lfs
```

### Option 2: User git config

```bash
# For LFS
git config lfs.url https://git-emea.company.com/group/project.git/info/lfs

# For Git objects (fetch from cache, push to origin)
git config url."https://git-emea.company.com/".insteadOf "https://gitlab.company.com/"
git config url."https://gitlab.company.com/".pushInsteadOf "https://git-emea.company.com/"
```

### Option 3: Setup script for users

Create a script users can run:

```bash
#!/bin/bash
# setup-cache.sh <region>
REGION=${1:-emea}

case $REGION in
  emea) CACHE_URL="https://git-emea.company.com" ;;
  apac) CACHE_URL="https://git-apac.company.com" ;;
  *)    echo "Unknown region"; exit 1 ;;
esac

GITLAB_URL="https://gitlab.company.com"

git config url."${CACHE_URL}/".insteadOf "${GITLAB_URL}/"
git config url."${GITLAB_URL}/".pushInsteadOf "${CACHE_URL}/"
git config lfs.url "${CACHE_URL}/$(git remote get-url origin | sed "s|${GITLAB_URL}/||")/info/lfs"

echo "Configured to use ${REGION} cache"
```

## Endpoints

| Endpoint                                             | Purpose                             |
| ---------------------------------------------------- | ----------------------------------- |
| `GET /health`                                        | Health check                        |
| `POST /webhook/gitlab`                               | GitLab push webhook receiver        |
| `GET /{ns}/{repo}/info/refs?service=git-upload-pack` | Git fetch refs (served from mirror) |
| `POST /{ns}/{repo}/git-upload-pack`                  | Git fetch pack (served from mirror) |
| `POST /{ns}/{repo}/git-receive-pack`                 | Git push (proxied to origin)        |
| `POST /{ns}/{repo}/info/lfs/objects/batch`           | LFS batch API (cached downloads)    |
| `GET /{ns}/{repo}/info/lfs/objects/{oid}`            | LFS object download                 |

## Service Account Token

Create a GitLab personal access token or project/group access token with:

- `read_repository` scope (for cloning mirrors)
- `read_api` scope (for LFS batch API)

## Deployment Notes

### Required directories

```bash
mkdir -p /var/cache/git-cache-proxy/{lfs,mirrors}
chown -R <service-user> /var/cache/git-cache-proxy
```

### Systemd service

```ini
[Unit]
Description=Git Cache Proxy
After=network.target

[Service]
Type=simple
User=git-cache
Environment=GITLAB_TOKEN=glpat-xxxxxxxxxxxx
ExecStart=/usr/local/bin/git-cache-proxy \
  -config /etc/git-cache-proxy/config.json \
  -self-url https://git-emea.company.com \
  -webhook-secret your-secret
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
```

## TODO / Future Improvements

- [ ] LFS cache eviction (LRU based on max_size_gb)
- [ ] Cache TTL validation (re-check origin for stale objects)
- [ ] Tee-to-cache while streaming (currently streams without caching on first request)
- [ ] Metrics/Prometheus endpoint
- [ ] Authentication passthrough (validate user tokens against GitLab)
- [ ] Azure Blob storage backend for LFS cache
- [ ] Multiple origin support
