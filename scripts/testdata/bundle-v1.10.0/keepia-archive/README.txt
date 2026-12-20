keepia Archive 1.10.0

Image:   ghcr.io/keepia/archive:1.10.0 (linux/amd64, linux/arm64)
Docs:    https://github.com/keepia/archive/tree/main/docs
Release: https://github.com/keepia/archive/releases/tag/v1.10.0

The image is private. Log in to ghcr.io once on this machine, with a GitHub
personal access token (classic) with only the scope read:packages as the
password; never put the token into .env or another file here:
  docker login ghcr.io -u <github-user>

First start:
  cp .env.example .env     # set POSTGRES_PASSWORD and KEEPIA_ARCHIVE_SECRET_KEY
  ./ka migrate             # also makes data/ writable for the container
  ./ka user add NAME --admin
  docker compose up -d web # http://localhost:8080

Upgrade: back up first, then, in this directory, download the newer bundle
and extract it over these files; it keeps .env and data/. The download needs
no account:
  curl -fsSLO https://github.com/keepia/archive/releases/latest/download/keepia-archive.tar.gz
  curl -fsSLO https://github.com/keepia/archive/releases/latest/download/SHA256SUMS
or, with GitHub CLI (logged in with gh auth login):
  gh release download --repo keepia/archive --pattern keepia-archive.tar.gz --pattern SHA256SUMS --clobber
Then check and extract it (SHA256SUMS also lists mail-archive.tar.gz, the
same bundle under its old name, hence --ignore-missing):
  sha256sum -c --ignore-missing SHA256SUMS && tar -xzf keepia-archive.tar.gz --strip-components=1
  ./ka migrate
  docker compose up -d web          # web worker with COMPOSE_PROFILES=worker

Optional worker service for background jobs (attachment text) with its own
memory limit: COMPOSE_PROFILES=worker and WEB_JOB_WORKERS=0 in .env.

Journaling over SMTP with login (KEEPIA_ARCHIVE_SMTP_AUTH=required): the
certificate is mounted by docker-compose.smtp.yml; set
COMPOSE_FILE=docker-compose.yml:docker-compose.smtp.yml in .env.
Exchange Online journal reports (KEEPIA_ARCHIVE_SMTP_MICROSOFT_NETWORKS)
arrive on port 25, published by docker-compose.smtp25.yml.
