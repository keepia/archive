# Security Policy

## Reporting a vulnerability

Report security problems privately, with GitHub's private vulnerability
reporting: the repository's Security tab, "Report a vulnerability"
(<https://github.com/keepia/archive/security/advisories/new>). Never report
them in a public issue, discussion or pull request.

Include what you found, how to reproduce it and what an attacker could do with it.

What happens then: the maintainer reads the report privately. An accepted
report becomes a draft security advisory, which is not public. The fix is
prepared privately and published with the release that contains it; then the
maintainer publishes the advisory.

## Supported versions

Only the latest state of the `main` branch is supported. There are no
maintained older versions.

## What to expect

This is a hobby project maintained in spare time. Reports are handled on a
best-effort basis, without fixed response times. You will be credited in the
advisory and in the fix unless you prefer otherwise.

CI scans every pull request and every push to `main` for committed
credentials (gitleaks, check `secret-scan`).

This project is entirely AI-written (see the [README](README.md)).
Independent review is welcome.

## Scope

In scope, for example:

- Bypassing login, sessions, TOTP, passkeys or the failed-login limits
- Accessing another user's accounts or mail
- Recovering IMAP passwords or TOTP secrets without `KEEPIA_ARCHIVE_SECRET_KEY`
- Any write access to the IMAP servers (the archive must stay read-only)

Out of scope:

- Setups that go against the
  [security documentation](docs/reference/security.md),
  for example exposing the web UI to the internet or running it without HTTPS
- Unencrypted archive data on disk (documented: use an encrypted disk)
- Vulnerabilities in dependencies without a demonstrated impact on this project
