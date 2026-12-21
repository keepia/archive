<h1>
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/public/archivum-lockup-dark.svg">
    <img src="docs/public/archivum-lockup-light.svg" alt="archivum" height="48">
  </picture>
</h1>

> [!WARNING]
> **This project is entirely vibe-coded.** All code, configuration and
> documentation were written by an AI (Claude) under human direction, without
> line-by-line human review. Review it yourself before trusting it with
> important data, and keep independent backups of your mail.

archivum copies messages from one or more IMAP mailboxes into a single,
deduplicated archive, with full-text search and a web UI. It is a **read-only
copy**: the servers are never modified.

**Documentation: [`docs/`](docs/index.md)** (the sources of the documentation site, readable on GitHub)

![The archivum web UI](docs/public/screenshots/mail-light.png)

## Features

- **Read-only.** Folders are opened with `EXAMINE` and messages are fetched with
  `BODY.PEEK[]`; not even the `\Seen` flag changes. Mail deleted on the server
  stays in the archive, and a daily reconcile marks it as **only in archive**.
- **Many mailboxes, one archive.** Identical messages are stored once per
  account, or once per customer group that deduplicates, with every folder
  and UID where they were found.
- **Plain files.** Raw messages are `.eml` files that any mail client opens;
  metadata lives in PostgreSQL.
- **Full-text search** over subject, sender, body and attachments (PDF, Word,
  Excel, PowerPoint, OpenDocument, text), with German and English stemming.
- **Web UI** with login to browse, search and read mail, manage accounts and start syncs.
  Syncs also run on a schedule. Light and dark mode, German and English.
- **Alerts** through ntfy, Gotify, Slack or any webhook when syncs of an
  account keep failing, and `/healthz/sync` for monitoring tools.
- **Complete archives** through SMTP journaling: Postfix sends a copy of every
  message, envelope and BCC recipients included.
- **Docker Compose** setup with images for amd64 and arm64 (Apple Silicon).
- Works with mail.de, GMX, WEB.DE, Gmail, iCloud and any standard IMAP server.

## Quick start

The image is private: you need a login to ghcr.io (a GitHub account). The
bundle downloads without an account:

```sh
curl -fsSLO https://github.com/pklnx/archivum/releases/latest/download/archivum.tar.gz
curl -fsSLO https://github.com/pklnx/archivum/releases/latest/download/SHA256SUMS
```

or, with [GitHub CLI](https://cli.github.com/) (`gh`, any GitHub login):

```sh
gh release download --repo pklnx/archivum --pattern archivum.tar.gz --pattern SHA256SUMS --clobber
```

Then check and extract it and start:

```sh
sha256sum -c --ignore-missing SHA256SUMS   # macOS: shasum -a 256 -c --ignore-missing SHA256SUMS
tar -xzf archivum.tar.gz
cd archivum
cp .env.example .env    # set POSTGRES_PASSWORD and ARCHIVUM_SECRET_KEY
docker login ghcr.io -u <github-user>   # once: the image is private
./archivum migrate
./archivum user add NAME --admin   # your login for the web UI
docker compose up -d web
```

Open <http://localhost:8080>, log in and add an account under **Manage
accounts**. The web UI is only reachable from your own computer; read
[Security](docs/reference/security.md) before
opening it to your network or a VPN.

`docker login` asks for a GitHub personal access token (classic) with only
the scope `read:packages` as the password; never put the token into `.env`
or another file. More in the
[getting started guide](docs/guide/getting-started.md).

## Development

See [Contributing](docs/development/index.md) for
the toolchain, tests, migrations and the documentation workflow. The
documentation sources are in [`docs/`](docs/).

## License

The [PolyForm Strict License 1.0.0](LICENSE); see [NOTICE](NOTICE). In short
(`LICENSE` is the binding text):

- Use for noncommercial purposes only.
- No changes to the software and no new works based on it.
- No redistribution of the software.

For other uses, [open an issue](https://github.com/pklnx/archivum/issues).
The archivum marks, lockups and app icons are not under that licence; they
are covered by [BRAND-ASSETS.md](BRAND-ASSETS.md).

Versions up to and including 1.7.1 were released under the MIT License, and
whoever received them under it keeps those rights. Versions after 1.7.1 are
licensed under the PolyForm Strict License 1.0.0.
