mail-archive 1.6.0

Image:   ghcr.io/pklnx/mail-archive:1.6.0 (linux/amd64, linux/arm64)
Docs:    https://pklnx.github.io/mail-archive/
Release: https://github.com/pklnx/mail-archive/releases/tag/v1.6.0

First start:
  cp .env.example .env     # set POSTGRES_PASSWORD and MAIL_ARCHIVE_SECRET_KEY
  ./ma migrate             # also makes data/ writable for the container
  ./ma user add NAME --admin
  docker compose up -d web # http://localhost:8080

Upgrade: back up first, then extract the newer mail-archive.tar.gz in the
directory above this one, so that it replaces these files and keeps .env
and data/:
  ./ma migrate
  docker compose up -d web          # web worker with COMPOSE_PROFILES=worker

Optional worker service for background jobs (attachment text) with its own
memory limit: COMPOSE_PROFILES=worker and WEB_JOB_WORKERS=0 in .env.

Journaling over SMTP with login (MAIL_ARCHIVE_SMTP_AUTH=required): the
certificate is mounted by docker-compose.smtp.yml; set
COMPOSE_FILE=docker-compose.yml:docker-compose.smtp.yml in .env.
