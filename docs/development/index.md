# Contributing

## Setup

You need Go (version in `go.mod`), Docker, Node.js 26 with corepack for the
web UI and the docs, and optionally [golangci-lint](https://golangci-lint.run/)
v2. Node.js 26 no longer ships corepack; install it once with
`npm install -g corepack`.

The web UI and the docs depend on `@pklnx/design-system`, a public package on
GitHub Packages (`npm.pkg.github.com`, set for the `@pklnx` scope in
`web/.npmrc` and `docs/.npmrc`). GitHub Packages needs a token for every
install, also of a public package, so `pnpm install` and the image builds
need a classic personal access token with the `read:packages` scope,
exported as `NODE_AUTH_TOKEN`. Never write it into a file in the repository; keep it in
your password manager or in `~/.npmrc` outside the repository, as you prefer:

```sh
export NODE_AUTH_TOKEN=…   # classic token, read:packages
```

pnpm reads no credentials from a project `.npmrc`, so the token reaches it in
one of two ways: the `make` targets pass it as `pnpm_config__auth` (scoped to
`@pklnx`), and for `pnpm install` by hand add this line to `~/.npmrc` once
(pnpm expands the variable there):

```ini
//npm.pkg.github.com/:_authToken=${NODE_AUTH_TOKEN}
```

`make docker`, `make docker-multiarch`, `./archivum` and
`scripts/compose-smoke-test.sh` build the image with `NODE_AUTH_TOKEN` as the
build secret `node_auth_token`; it is in no image layer. The `make` targets
stop with a message when it is unset; `./archivum` stops with one when the image has
to be built (an image that is already built runs without it, so a cron job
keeps working until the source changes). In CI the jobs use their own
short-lived `GITHUB_TOKEN` with `packages: read`; the package grants this
repository read access (package settings, "Manage Actions access"), which
also covers Dependabot.

`make web`, `make web-e2e` and `make docs` use a pnpm that is already on
`PATH` and run `corepack enable` only when there is none. To use your own
pnpm (for example in a sandbox where corepack must not be enabled), put a
wrapper on `PATH`, or skip the step with `make PNPM_SETUP=true web`. pnpm
switches to the version pinned in `packageManager` by itself.

```sh
make build              # bin/archivum (with the web UI if built)
make test-unit          # unit tests, no database needed
docker compose up -d postgres  # database and role archivum (keepia_archive with a .env of 1.7 to 1.10, mailarchive with one from before 1.7)
make test TEST_DATABASE_URL='postgres://archivum:<password>@localhost:5432/archivum?sslmode=disable'
make lint
make vuln               # govulncheck
make web                # build the web UI
make docker-multiarch   # build amd64 + arm64 images
scripts/compose-smoke-test.sh   # end-to-end test of Compose and ./archivum (also in CI)
```

`./archivum` in the repository's root is the Compose wrapper, a tracked
shell script. A plain `go build ./cmd/archivum` there would write its binary
to the same name; Go refuses (`build output "archivum" already exists and is
not an object file`) and leaves the wrapper alone. Build with `make build`,
or with `go build -o bin/archivum ./cmd/archivum`.

Integration tests start an in-memory IMAP server (`internal/imaptest`) and
create a throwaway database per test; the user in `TEST_DATABASE_URL` needs
`CREATEDB`.

Tests run in random order (`go test -shuffle=on`, in CI and `make test`) and
must not depend on each other's state. A failure that shows only in some
orders prints the seed in the failing package's log as `-test.shuffle N`;
rerun it with `go test -shuffle=N -run … ./internal/<pkg>`.

### Development in Linux containers

The product targets Debian Linux, so development and tests run in Linux
containers; this is the documented environment. On macOS (for example with
OrbStack) use the commands below instead of the host `make test`. The names
(`dev-net`, `dev-pg`, `gomod`, `gobuild`, `pnpmstore`) are examples; use
others if you like.

A network and a PostgreSQL container, with the user, password and database
the `Makefile` expects:

```sh
docker network create dev-net
docker run -d --name dev-pg --network dev-net -p 127.0.0.1:5432:5432 \
  -e POSTGRES_USER=mailarchive -e POSTGRES_PASSWORD=mailarchive \
  -e POSTGRES_DB=mailarchive postgres:18
```

Other containers reach it by name, so `TEST_DATABASE_URL` must name the
container: the `Makefile` default uses `localhost`, which is the container
itself from inside. The Go tests run in the Go toolchain's image (it has
`make`) with volumes for the module and build caches:

```sh
docker run --rm --network dev-net -v "$PWD":/src -w /src \
  -v gomod:/go/pkg/mod -v gobuild:/root/.cache/go-build \
  -e TEST_DATABASE_URL='postgres://mailarchive:mailarchive@dev-pg:5432/mailarchive?sslmode=disable' \
  golang:1.27.5-trixie make test
```

`make lint` needs `golangci-lint` on `PATH`; on macOS run it with
`GOOS=linux golangci-lint run`, otherwise it reports `raceEnabled` as unused.

The end-to-end tests and the docs screenshots need Chromium and Go in one
image: the Playwright image plus Go, `make` and the pinned pnpm
(`packageManager` in `web/package.json`). The image's tag must equal the
`@playwright/test` version in `web/package.json`: with another tag,
`make web-e2e` in the container misses the browser builds it needs, so a bump
of `@playwright/test` changes the tag here in the same pull request.
`make docs-screenshots` in the image uses `playwright-core` from
`docs/package.json`, which is kept at the same version (a bump of one bumps
the other). Build it once (`Dockerfile.dev` is a scratch file, do not commit
it):

```sh
cat > Dockerfile.dev <<'EOF'
FROM golang:1.27.5-trixie AS go
FROM mcr.microsoft.com/playwright:v1.65.2-noble
COPY --from=go /usr/local/go /usr/local/go
ENV PATH=/usr/local/go/bin:$PATH
RUN apt-get update -qq && apt-get install -y -qq make && npm install -g pnpm@12.29.0
RUN pnpm config set --global store-dir /root/.local/share/pnpm/store
EOF
docker build -t dev-playwright -f Dockerfile.dev .
```

Run the targets in it. `PNPM_SETUP=true` skips `corepack enable` (the image
has pnpm), and `-e NODE_AUTH_TOKEN` passes the token by name only, so its
value never appears on the command line (see above). The `pnpmstore` volume
keeps pnpm's store out of the repository: on the bind mount pnpm would put it
in `.pnpm-store/` in the repository root, an untracked directory. The
`store-dir` line in `Dockerfile.dev` points pnpm at the volume (the
`npm_config_store_dir` and `pnpm_config_store_dir` environment variables had
no effect with this pnpm):

```sh
docker run --rm --network dev-net -v "$PWD":/src -w /src -e NODE_AUTH_TOKEN \
  -v pnpmstore:/root/.local/share/pnpm/store \
  -e DEMO_DATABASE_URL='postgres://mailarchive:mailarchive@dev-pg:5432/mailarchive?sslmode=disable' \
  dev-playwright make web-e2e PNPM_SETUP=true
```

`make docs-screenshots PNPM_SETUP=true` runs the same way. Screenshots made
on another platform differ from the committed ones by font rendering or
anti-aliasing; there, commit only the images whose content changed, not the
whole output as "Documentation" below says.

On macOS, without the containers, four things differ and are not bugs:

- `TestOpenBlobsUnreadableParent` fails when `TMPDIR` lies under the `/var`
  symlink; use a `TMPDIR` without a symlink.
- golangci-lint reports `raceEnabled` as unused unless run with
  `GOOS=linux`.
- The end-to-end specs that listen on 127.0.0.2 (`frame-links`, `referrer`,
  `css-images`) fail with `EADDRNOTAVAIL`; the loopback range is complete
  only on Linux.
- `python3` may be the system 3.9; the review gate then needs `PYTHON3` set
  to a newer one (`make review-gate PYTHON3=/path/to/python3`).

## Web UI

The UI lives in `web/`: React, TypeScript, Vite and the Carbon Design System
(`@carbon/react`; page layout in `web/src/layout.css`), with pnpm
through corepack. `make web` builds it into `internal/web/ui/dist`, which is
embedded into the binary; a plain `go build` without it serves a hint page.

```sh
cd web
corepack enable
pnpm install
pnpm dev        # http://localhost:5173, proxies /api to `serve` on :8080
pnpm test
```

UI texts are one module per language: `web/src/i18n.en.ts` and
`web/src/i18n.de.ts`; `web/src/i18n.ts` holds the language logic. Only the
active language loads, before the first render (`web/src/start.ts`; the login
gate and the profile load a language before they apply it). The German
dictionary has the type of the English one, so a missing translation fails
the type check. A new language is one more `i18n.<l>.ts`, an entry in
`languages` and `languageNames` (`web/src/i18n.ts`) and in `languageChunks`
(`web/scripts/lazyChunks.mjs`); the profile offers it without a server change.
A new format for dates and numbers is one more entry in `formatChoices`
(`web/src/Profile.tsx`). A new string is one key in both language files; it
counts against the initial-JS budget with the size of the larger language only.

pnpm refuses packages released less than a day ago (supply-chain protection).
Keep it that way instead of adding exceptions. The one exception is our own
`@pklnx/design-system` (maintainer decision of 2026-11-25; see
[Dependencies](#dependencies)).

The rules for UI pull requests (Carbon's install scripts and telemetry, the
bundled fonts, lazy views and the initial-bundle budget, the pklnx design
system and its theme) are in
[`.claude/rules/web-ui.md`](https://github.com/pklnx/archivum/blob/main/.claude/rules/web-ui.md).

The logo files are copied unchanged from the pklnx design system's package
(`@pklnx/design-system/brand/archivum/*`). The app shows the archivum mark
next to its name in the header, on the login pages and in the empty reader,
in the file of the app's theme (`archivum-mark-light.svg` on light grounds,
`archivum-mark-dark.svg` on dark ones), and below 48 px, in the header, its
small variant (`archivum-mark-small-*.svg`), as the design system asks. The
favicon and the app icons are the mark on its orchid tile. The docs show the
archivum lockup in the nav (one file per theme, in place of the site title,
as in the README) and the mark as the hero. `brand-assets.json` names the version, the
source and the checksum of each file, and
`web/src/brandAssets.test.ts` fails on a changed copy, on a copy that differs
from its source in the installed package, or on a brand file without a row. They are not under the licence
in `LICENSE`: see `BRAND-ASSETS.md`. A new file in `web/public` also needs an entry
in `rootFiles` (`internal/web/ui/ui.go`), or the server answers 404 for it.

### End-to-end tests

`web/e2e` holds a Playwright suite that drives the UI in Chromium against
the demo server (see [Documentation](#documentation)): login with 2FA and its
errors, search and the message view, "Only in archive", accounts, retention,
users and the phone layout. It also checks dark mode (computed colours and
contrast), phones and tablets through device emulation (touch, `pointer:
coarse`, the iPhone's safe-area insets) and a model of Safari's and
Firefox's focus on click (`web/e2e/clickModel.ts`). What only a real device,
Safari, Firefox or a screen reader can show stays on the manual checklist,
the open issue labelled
[`device-checks`](https://github.com/pklnx/archivum/issues?q=is%3Aissue%20is%3Aopen%20label%3Adevice-checks).
It needs Go, a
PostgreSQL user with `CREATEDB` and a Chromium:

```sh
make web-e2e DEMO_DATABASE_URL='postgres://archivum:<password>@localhost:5432/archivum?sslmode=disable'
```

The config (`web/playwright.config.ts`) builds the UI, builds and starts a
fresh demo on <http://localhost:18181> (IMAP on port 18143), logs the demo
admin in once and stops the demo at the end. The demo's fake sign-in with
Microsoft and Google (pklnx/archivum#3) answers on <http://127.0.0.1:18189>,
another site than the UI, as a real provider is; its fake IMAP server logs
in only with its tokens. Both are in `tools/demo` and the test helpers only:
the server never imports them (`TestNoFakesInTheServer`). Set `CHROMIUM_PATH` to use an
installed Chromium, or run `pnpm exec playwright install chromium` once in
`web/`. An installed Chromium should have the same major version as the one
Playwright brings (`pnpm exec playwright --version` names the Playwright
release; its release notes name the Chromium). Older builds word console
messages differently, and the guards match some of them by their text. CI
runs the suite in Playwright's own headless shell. A single test: `cd web && pnpm e2e -g "phone"`. A failed test keeps a
trace in `web/test-results/` (`pnpm exec playwright show-trace <file>`); the
trace has no DOM snapshots and no network log, because Playwright's DOM
snapshotter makes the browser log blocked script in sandboxed frames, which
the guards fail on (#260).

The tests fail on page errors, console errors, CSP violations and requests
to any other host (`web/e2e/fixtures.ts`). They use role and label queries,
wait for elements and responses, never for time, and run without retries.
Names a test creates are unique per run, and no test depends on another.
CI runs the suite in the `web-e2e` job. The suite itself (`pnpm e2e`, about
260 tests on one worker, with the UI and demo builds) took 8.6 to 12.2
minutes there, median about 11.4, over the ten newest green `main` runs
(2026-11-05 to 2026-11-12); the whole job a median of about 12.4. The job
installs Playwright's headless shell and its full Chromium (for the resource
hint test below), without apt, and checks their libraries
(`scripts/ci-playwright-chromium.sh`): the runner image has them. If one is
missing, the run shows a warning and installs them with apt, which can take
8 to 13 minutes when the runner's apt mirror is slow. The job's timeout is 20
minutes so that this fallback fits.

On docs-only changes, where only `docs/**`, `.claude/**` or `*.md` files
change (`*.md` also matches in code directories), CI skips every test job:
`test`, `lint`, `vulncheck`, `docker`, `compose`, `web`, `audit`, `web-e2e`
`web-e2e-webkit` and `web-e2e-firefox` (maintainer, 2026-11-25). Only `changes`, `review-gate`,
the secret scan, `label` and, when `docs/**` changed, the docs build run. This
holds for a pull request and for the push of its merge to `main`. The docs
files that tests read do not count as docs here: `docs/public/**`,
`BRAND-ASSETS.md` and `README.md` (`web/src/brandAssets.test.ts`) and
`docs/guide/journaling.md` (`web/src/journalSetup.test.ts`).
`scripts/ci-docs-only-test.sh` fails when a test names another file that would
count as docs. Neither does a workflow change count as docs, so a CI change
always runs everything. The `changes` job
decides this with `scripts/ci-docs-only.sh`. The skip happens at job level,
not with a workflow-level `paths:` filter: a skipped job counts as passing for
a required check, while a workflow that never starts would leave it pending
for ever. The filter fails closed: a failed detection, an empty diff, a push
whose previous commit is not in the history, or any other changed file runs
every job. `web-e2e` is a required check.

`web/e2e/hints.spec.ts` checks that resource hints in an HTML mail
(`<link rel=prerender>`, `preconnect`, `dns-prefetch`) and frame sources
(`<iframe src>`, which Chromium connects to before the CSP blocks it) send
nothing. It
launches its own browser: Playwright's **full** Chromium
(`channel: "chromium"`), because the headless shell never sends a hint,
with a persistent profile, because the full Chromium sends a preconnect or
DNS prefetch only there, and with background networking on. So it needs
the full Chromium: run `pnpm exec playwright install chromium` in `web/`
(it installs the headless shell too), or point `CHROMIUM_PATH` to a full
Chromium. It keeps that browser off the network with
`--host-resolver-rules` (every name outside `localhost` and `*.localhost`,
IP addresses included, fails to resolve) and checks Chromium's net log for
it at the end; the only other address it accepts is the UDP `connect()` of
Chromium's IPv6 reachability check (2001:4860:4860::8888, which sends no
packet and which no flag turns off), identified by its socket. Its
listeners use ports 18184 to 18187 on 127.0.0.1 and
`[::1]`; `web/e2e/referrer.spec.ts` uses 127.0.0.2:18183. A positive control
(hints the test adds to the mail's document) shows that hints fire in that
browser; a hint of the mail fails the test at once, and no control fails it
at the timeout. The rest of the suite keeps Playwright's default launch, in
which this cannot be seen.

`web/e2e/css-images.spec.ts` checks that images an HTML mail sets through
CSS are never requested, also after **Load remote images**: the demo's CSS
checks give every construct its own path on the recorder of
`referrer.spec.ts` (`referrerOrigin`, 127.0.0.2:18183, `recorder.ts`). Its
positive controls are a CSS background and a CSS mask that the test adds to
the mail's document; they must arrive, the background with neither
`Referer` nor `Origin` and the mask with the archive's origin in `Origin` and
no `Referer`, in Chromium and WebKit, so an absence means something, and a
last control is the signal for the negative
check. It runs in the fixture's page (the project's browser) and in a context
of the full Chromium with default launch arguments (no persistent profile).
The CSS check mail holds no SVG or MathML, so it is also the positive
control that an ordinary HTML mail still loads remote images. A second
mail, with SVG and MathML (presentation attributes, an SVG `<image>`, SVG `<style>` the
server's rewrite cannot read as the browser does, and the x/net/html parser
divergences found in review), must get a CSP without remote images,
issue no request, and show the web UI's hint that remote images stay
blocked.

#### WebKit

The suite also runs in Playwright's WebKit
(#398). That is WebKit's
Linux port, not Safari: it covers WebKit's layout and CSS engine, its
JavaScript and DOM event order, CSP and sandbox enforcement, flatpickr, and
the phone viewports with touch taps. It does not cover macOS platform
behaviour (a click that does not focus, overlay scrollbars, the trackpad,
native select popups), iOS (safe areas, the home-screen mode, gestures, text
autosizing), real passkeys, VoiceOver, or text widths, which differ by a few
pixels between Linux and macOS font rendering. Those stay in the manual device
checks.

`E2E_BROWSER` picks the engine for a run: `chromium` (the default),
`webkit` or `firefox` (below); anything else is an error. A run has exactly one project, because
the tests change the demo's data (`retention.spec.ts` empties a folder) and
a second project against the same demo would fail. `pnpm e2e:webkit` in
`web/` runs the `webkit` project, and so does
`E2E_BROWSER=webkit make web-e2e`. WebKit has to be installed first:
`pnpm exec playwright install --with-deps webkit` (its system libraries come
from apt), or `pnpm exec playwright install webkit` where they are already
there. Some tests listen on 127.0.0.2, so they need Linux's loopback range.

Tests that WebKit cannot run carry a tag, and the `webkit` project leaves them
out (`grepInvert`); they run in every Chromium run. No test is skipped per
browser.

- `@cdp`: the test uses the DevTools protocol (`newCDPSession`): Chromium's
  accessibility tree, touch swipes, the safe-area insets.
- `@chromium-layer`: the test checks the web UI's own blocker for links in
  the mail frame. WebKit does not run the listeners the web UI adds to the
  sandboxed frame
  (#459), so there the
  server's link rewrite is the protection. `web/e2e/frame-links.spec.ts`
  checks it in both engines: no link in an HTML mail leads into the app, and
  a link redirecting back to the archive is refused (its server listens on
  127.0.0.2:18182).
- `@chromium-launch`: the test launches its own Chromium (`hints.spec.ts`,
  the full-Chromium case of `css-images.spec.ts`).
- `@cross-site-coop`: the test navigates cross-site to a page with
  Cross-Origin-Opener-Policy: the return from the demo's fake sign-in
  provider in `oauth.spec.ts`. Playwright 1.65's driver fails every such
  navigation in its WebKit build with an internal "Assertion error"
  ([microsoft/playwright#44254](https://github.com/microsoft/playwright/issues/44254));
  the steps up to the provider's page run in both engines. Drop the tag
  once Playwright's WebKit passes.
- `@chromium-pan`: the test pans the visual viewport stand-in until the
  calendar, dropped to the view's top, lies over the Until field
  (`filters.spec.ts`, #205). In Playwright's WebKit the field moves with
  that pan while the calendar is not dropped again, so the calendar never
  covers the field there. The hiding itself is covered by the component
  tests and, in both engines, by the Log page's phone tests in
  `log.spec.ts`.

Where an expected value is a fact of the engine, not of the app, the test
names that fact, and reads it from the browser where it can
(`web/e2e/engine.ts`). In Playwright's WebKit:

- there is no WebAuthn (it stubs `PublicKeyCredential` as an object), so the
  login page offers no passkey;
- there is no `clipboard-write` permission;
- `-webkit-user-select` is inherited but the unprefixed `user-select` is not,
  so the tests read the prefixed one first;
- the mouse wheel does not work in a mobile context;
- some lengths and positions come out with sub-pixel differences, so a few
  checks allow them (a frame's height under 1 px at the Pixel 7's 2.625
  pixel ratio, a table row's alignment 2 px instead of 1.5).

A WebKit failure of an assertion about the app is an app bug.

Playwright's trace screenshots add an inline style to the page in WebKit,
which the app's CSP refuses
(#343), so the `webkit`
project records traces without screenshots. In WebKit the guards'
`securitypolicyviolation` listener is the guard of record, with a few narrow
exceptions (`web/e2e/fixtures.ts`), each with a test in `guards.spec.ts` that
it still fails what it must:

- WebKit's own console lines for a refused style ("Refused to apply a
  stylesheet …") and for a remote image the mail frame refuses carry no
  useful location, so the guards accept them by their words; on an app page
  the listener still reports each refusal.
- WebKit refuses a fetch that a document starts while its frame has a
  navigation to a new document in flight, and logs "Fetch API cannot load
  … due to access control checks.", which Playwright's WebKit reports
  as a page error (#552).
  The guards hold that page error, by the first line of its stack and for a
  same-origin `/api/` URL only, while a main-frame document navigation of the
  page is in flight (its request seen, not yet committed), and accept it once
  that navigation commits a new document; otherwise, or if the navigation
  fails or the test ends first, it is reported. An uncaught exception of the
  page's own code that carries the text is reported as a console error.

CI runs it in the `web-e2e-webkit` job, next to `web-e2e` and with the same
skip rule. It is a job of its own, not a matrix: a matrix would rename the
required check `web-e2e`. The job always installs WebKit's libraries with
apt, which took 30 seconds to 8 minutes over the ten newest green `main`
runs while the job ran one spec (median about 40 seconds); `web-e2e`'s apt
fallback took 8 to 13 minutes when the mirror was slow
(`scripts/ci-playwright-chromium.sh`), so its timeout is 30 minutes. It is
not a required check, but a red result blocks merging.

#### Firefox

Playwright's Firefox runs only the tests tagged `@firefox` (#134), not the
suite: how much of the rest passes there is not established, and the click
model and the guards were built for two engines. The tag marks tests about
Firefox's own behaviour; they run in Chromium and WebKit as well. Today these
are the two that click into the mail frame and expect the user panel and the
filter popover to close: Firefox blurs the window while the old element is
still active and makes the frame active afterwards, so the check in
`web/src/useFrameFocusClose.ts` runs one task later. `pnpm e2e:firefox` in
`web/` runs the `firefox` project, and so does
`E2E_BROWSER=firefox make web-e2e`. Install the browser first:
`pnpm exec playwright install --with-deps firefox`, or
`pnpm exec playwright install firefox` where the libraries are already there.
CI runs it in the `web-e2e-firefox` job, a job of its own with the same skip
rule as `web-e2e-webkit`, a 15-minute timeout and no required check; a red
result blocks merging.

## Documentation

These docs are built with [VitePress](https://vitepress.dev/) from `docs/`.
The site is not published (GitHub Pages stays off): the docs are read as
files in the repository on GitHub. CI builds the site and runs the link check
in pull requests and on pushes to `main` that change `docs/`, `README.md`,
`internal/web/openapi.yaml` or `.github/workflows/docs.yml`; a merge that
touches none of them builds no docs. The build fails on broken page links and
missing images. It uses the pklnx VitePress theme (`@pklnx/design-system/theme/vitepress.css`,
IBM Plex, from the design system's package on GitHub Packages as in `web/`,
see [Setup](#setup)). `pnpm build` ends with
`docs/scripts/check-dist.mjs`, which fails when the built site lacks the font
and icon licence texts under `licenses/`, emits the default theme's Inter
font, misses a logo or `theme-color`, or when the lockfile installs a
`@carbon/` or `@ibm/` package.

```sh
cd docs
pnpm install
pnpm dev        # http://localhost:5173/archivum/
```

Screenshots come from the demo server, which serves made-up mail from an
in-memory IMAP server and a temporary database:

```sh
make docs-screenshots DEMO_DATABASE_URL='postgres://archivum:<password>@localhost:5432/archivum?sslmode=disable'
```

It needs a Chromium for Playwright (`npx playwright install chromium`, or set
`CHROMIUM_PATH`). Run it after visible UI changes and commit the new images.
The shots use a fixed clock (`DOCS_NOW` in `scripts/docs-screenshots.sh`):
the demo dates its mail from it, the browser's clock stands just after it,
and times the server records during the run are moved next to it
(`docs/scripts/pin-times.mjs`). Two runs give the same images, so only real
UI changes show up in the diff and the output can be committed as it is.
`DOCS_SCREENSHOTS_DIR` sets another output folder.

The run fails when an API answer has a time after `DOCS_NOW` that the
rewrite did not move (the error names the path, the key and the value), or
when it ends more than 4 minutes after the demo was ready. Such a time
comes from the real clock and would change from day to day: pin it in the
rewrite's window, derive it from `DOCS_NOW` in the demo, or, if it is stable
(derived from a mail date, like `retainUntil`), add its API path and key to
`STABLE_TIMES`. `pnpm test` in `docs` runs the unit tests of the rewrite and
the check; CI runs them with the docs build. Retention is still decided
against the real clock: move `DOCS_NOW` forward and commit the full set of
new images once if it ever flips a shot. The demo auditor's 90-day grant
starts a day before `DOCS_NOW`, so `DOCS_NOW` must also lie less than about
89 days before the run; otherwise the demo stops with an error that says so.

Known gaps. The check sees only RFC 3339 strings in JSON answers. It misses
a real-clock time at or before `DOCS_NOW` (it looks like a mail date),
date-only strings, epoch numbers and answers that are not JSON. It does not
compare two runs either, so randomness or an unstable order shows up only
when the next `make docs-screenshots` changes an image.
The demo alone: `go run ./tools/demo -db URL`, then open
<http://localhost:18080> (passkeys need the host name, not the IP address).

The docs are read as files on GitHub, so their links follow GitHub's rules,
and `pnpm test` in `docs` checks them (`docs/scripts/check-links.mjs`; from
`docs/`, `node scripts/check-links.mjs` prints `file:line: problem`). It reads
`README.md` and every `docs/**/*.md` and checks that each relative link, image
and `<img src>` points at an existing file, that each anchor (`file.md#x`, and
a bare `#x` in the same file) is a heading under GitHub's slug rules or an
explicit `<a id>`, and that no target is root-absolute (`/screenshots/…`):
GitHub resolves those against the repository root, so the image would not
show. Reference screenshots relatively: `../public/screenshots/<name>.png`
from `docs/guide/`, `./public/screenshots/<name>.png` from `docs/index.md`;
VitePress resolves them as well and fails the build on a missing file. The
docs `build` job is not a required check, but a red result blocks merging (as
with `web-e2e-webkit`). One gap: a pull request that renames a file `README.md`
links (`LICENSE`, `NOTICE`, `BRAND-ASSETS.md`) without touching `README.md` or
`docs/` does not run the job; the break shows on the next docs pull request.

## Database migrations

Migrations are SQL files in `internal/store/migrations`, managed with
[goose](https://github.com/pressly/goose) and embedded in the binary. Each
file has an `Up` and a `Down` section:

```sql
-- +goose Up
ALTER TABLE messages ADD COLUMN thread_id TEXT;

-- +goose Down
ALTER TABLE messages DROP COLUMN thread_id;
```

Name new files with the next number. Never edit a migration that has been
released; add a new one. Every migration runs in a transaction of its own:
`-- +goose NO TRANSACTION` is refused by `TestMigrationsAreTransactional`,
because `serve` and `worker` apply migrations at start and rely on a failed
one rolling back completely (see
[Start-up of serve and worker](./architecture.md#start-up-of-serve-and-worker)). The store tests roll every migration down and up
again, so a broken `Down` section fails CI. The [review gate](./review-gate.md)
lints the `Up` section of new migrations with squawk and reports an edited
or deleted migration.

## Database queries

Queries are plain SQL in `internal/store/queries/*.sql`.
[sqlc](https://sqlc.dev/) checks them against the schema and generates
type-safe Go code in `internal/store/db`, which `internal/store` wraps. After
changing a query or adding a migration:

```sh
make generate      # regenerate internal/store/db (commit the result)
make sqlc-check    # what CI runs: vet queries and fail on stale code
```

## Pull requests and labels

Changes start as an issue with an approved plan; the flow, the reviews and
the labels are in [Development process](./process.md).

`main` is protected: changes go through pull requests, squash-merged after
an approving review and green required checks (`test`, `lint`, `vulncheck`,
`docker`, `compose`, `web`, `web-e2e` and `secret-scan`); auto-merge is not
used. Not required are `audit` and `docs-audit` (see
[Dependencies](#dependencies)), `review-gate` (see
[Review gate](./review-gate.md)), `web-e2e-webkit` and `web-e2e-firefox` (see
[End-to-end tests](#end-to-end-tests)). Agent rules are in `CLAUDE.md` at
the repository root. The labels and who sets them:
[Labels](./process.md#_14-labels).

A bare `#N` in a file written before the move to this repository refers to
an issue or pull request of the project's earlier repository, which is not
public, not of this one; text written after the move cites
`pklnx/archivum#N`. The repository was `keepia/archive` until the move to
archivum (pklnx/archivum#164), which kept the issue numbers, so
`keepia/archive#N` in older text (released migrations, dated logs) is the
same issue as `pklnx/archivum#N`.

## Outside contributions

Pull requests from forks are not merged: the licence (`LICENSE`) grants no
right to make changes or new works, and the project's process never merges
code from outside the project's accounts
([Development process](./process.md), section 2). Report bugs and ideas as
issues, and vulnerabilities privately, as `SECURITY.md` describes.

A fork's `pull_request` runs wait for a maintainer's approval (a repository
setting, approval for all outside contributors, made at the move to the
public repository), and no such run is approved. No workflow uses
`pull_request_target`, whose runs are not held for approval; GitHub restricts
that event on public repositories by default, and it stays that way. If a
fork's `pull_request` run were approved, these jobs would run without the
packages token: `test`, `lint`, `vulncheck`, `changes` and `audit`
(`ci.yml`), `secret-scan` (`secrets.yml`) and `docs-audit` (`docs.yml`). These need it (`packages: read`, for `@pklnx/design-system`):
`review-gate`, `docker`, `compose`, `web`, `web-e2e`, `web-e2e-webkit` and
`web-e2e-firefox` (`ci.yml`) and the docs `build` (`docs.yml`); so does `release`, which never
runs for a pull request. The labeler (`labeler.yml`) runs only for pull
requests from branches of this repository and skips those from forks and
from Dependabot, which changes no file that a label rule covers.

## CI

- A pull request's CI run cancels the older run of the same pull request;
  runs on `main` are never cancelled, so every merge gets a complete result.
  The docs workflow queues its `main` runs instead, so they stay in order.
- Every job has a timeout (`timeout-minutes`), about two to five times its
  longest run so far.
- CI pulls Docker Hub images through mirror.gcr.io (Google's public Docker Hub
  cache), with Docker Hub as the fallback, so a Docker Hub error or rate limit
  does not fail a job. These pulls are anonymous: dockerd would send the
  runner's Docker Hub login to the mirror, which refuses it. The PostgreSQL
  services of the `test`, `web-e2e`, `web-e2e-webkit` and `web-e2e-firefox` jobs are named on the
  mirror directly and have no fallback. Users' builds (the Dockerfile, `docker-compose.yml`,
  `./archivum`, the release workflow) do not use the mirror; see the comments in
  `.github/workflows/ci.yml`.
- The `docker` job keeps its layer cache in the GitHub Actions cache. Only
  runs on `main` write it; pull requests read it.
- The jobs that install `web/` or `docs/` dependencies or build the image
  have `packages: read` for `@pklnx/design-system` on GitHub Packages. Their
  `GITHUB_TOKEN` goes only to the `pnpm install` step (`NODE_AUTH_TOKEN` and
  `pnpm_config__auth`) or to the image build as the build secret
  `node_auth_token`. If that install gets 403, the package does not grant
  this repository read access yet: the maintainer adds it under the
  package's settings (Manage Actions access, role Read; README of
  pklnx/design-system, "GitHub Packages"). `pnpm audit` sends the lockfile to the npm registry
  and needs no token, so the `audit` and `docs-audit` jobs get none.

## Flaky tests

A rerun caused by a flaky test is logged in [Flaky tests](./flaky-tests.md).

## Security checks

### Dependencies

- CI runs `govulncheck`, `go mod verify`, `go vet`, golangci-lint (with
  `gosec`) and tests with the race detector.
- The `review-gate` job checks what a pull request changes: HTTP requests
  without a context in new Go code, new migrations and changed workflows
  (template injection and other actionlint errors). See
  [Review gate](./review-gate.md).
- `pnpm audit` runs in the `audit` (UI, production dependencies) and
  `docs-audit` (docs site) checks, which are not required: they call the npm
  registry, which can time out, and Dependabot covers the same advisories. A
  red audit does not block a merge, but it is not ignored either. The
  coordinator reads its log: a registry error needs nothing (no flaky-test
  row, since it is not a test); a real advisory gets a recorded outcome, as a
  review gate finding does: fixed (usually a Dependabot pull request), not
  affected (with the reason), or an exception
  ([outcomes and exceptions](./review-gate.md#findings-outcomes-and-exceptions)).
  An advisory that cannot be fixed now gets a follow-up issue as well.
- Dependabot opens weekly update pull requests for Go modules, npm packages
  (UI and docs), GitHub Actions and Docker images. PostgreSQL major versions
  are excluded because they need a data migration. Dependabot waits 14 days
  after a release before it opens a version update (`cooldown` in
  `.github/dependabot.yml`); security updates are exempt.
- `@pklnx/design-system` (the theme and the logo files, see
  [Web UI](#web-ui); used by both `web/` and `docs/`) comes from GitHub
  Packages with an exact version (the one in `web/package.json` and
  `docs/package.json`; [Setup](#setup): installing it needs a token, also
  of the public package). Its release
  workflow publishes the release's tarball byte for byte and checks that the
  registry holds exactly that file, so the registry's integrity is the
  release's. Dependabot can propose a bump (it reads the package through the
  repository's access); whether it comes from Dependabot or by hand, verify
  it in the pull request. Download the new release from
  `pklnx/design-system` (public) with
  `gh release download vX.Y.Z --repo pklnx/design-system`, check it with
  `sha256sum -c SHA256SUMS`, and check that its commit is on the design
  system's `main` (in a clone: `git merge-base --is-ancestor vX.Y.Z
  origin/main`). Then set the version in both `web/package.json` and
  `docs/package.json`, run `pnpm install` with `NODE_AUTH_TOKEN` set in
  `web/` and in `docs/`, and compare the `integrity` line in
  `web/pnpm-lock.yaml` and `docs/pnpm-lock.yaml` with the tarball's:
  `echo "sha512-$(openssl dgst -sha512 -binary pklnx-design-system-X.Y.Z.tgz | openssl base64 -A)"`.
  The lockfile entry keeps the `tarball` URL pnpm writes for GitHub Packages
  (`https://npm.pkg.github.com/download/@pklnx/design-system/X.Y.Z/…`):
  a frozen install cannot rebuild it from the name and version, so never
  remove it. pnpm's one-day release age does not apply to it:
  `minimumReleaseAgeExclude` in `web/pnpm-workspace.yaml` and
  `docs/pnpm-workspace.yaml` lists `@pklnx/design-system` for every version
  (our own package; maintainer decision of 2026-11-25), so a version
  published minutes ago installs, also from a frozen lockfile. No other
  package gets such an entry. `pnpm build` in `docs/` runs
  `scripts/check-dist.mjs`, which counts the Carbon icons' Apache-2.0 notice
  in the built CSS; if the new release adds or removes an icon, update the
  expected count there. If the release changes brand files, copy them
  unchanged from its `brand/archivum/` export and update `brand-assets.json`,
  `BRAND-ASSETS.md` and the version in the path of `NOTICE`; `web/src/brandAssets.test.ts` compares every copy with
  the installed package. Note the verification output in the pull request.
- GitHub Actions are pinned to commit SHAs; workflows run with read-only
  permissions unless a job needs more.
- Direct Go dependencies are few: go-imap v2 (still in beta) with go-sasl,
  go-message, pgx, goose, cobra, x/net, x/term and x/text.

### Secret scanning

The `secret-scan` check (`.github/workflows/secrets.yml`) runs
[gitleaks](https://github.com/gitleaks/gitleaks) with its built-in rules and
the narrow allowlist in `.gitleaks.toml`:

- on every pull request: the commits the pull request adds
  (`base..head`);
- on every push to `main`: the commits the push adds (`before..after`). A
  push without a previous commit, or whose previous commit is not in the
  clone, scans only its last commit and says so in the log.

The workflow has no `paths` filter, so the check runs on every pull request;
`secret-scan` is a required check. Secret values are redacted in the log. Pull
request runs cancel older runs of the same pull request; push runs are never
cancelled.

```sh
make secrets        # scan the full history of all local refs
make secrets-test   # self-test: the scan fails and passes where it should
```

gitleaks is pinned in the Makefile (`GITLEAKS_VERSION`) and verified through
the Go checksum database. Dependabot does not update it: bump it by hand,
then rescan the full history with `make secrets` on a clone with all
branches and tags.

**If the check finds a credential:**

1. Treat it as leaked: rotate or revoke it first. Removing the commit does
   not help, because the value stays in the history and in clones.
2. Never post the value on GitHub (issues, pull requests, comments). Report
   it to the maintainer privately.
3. Remove it from the branch. On a pull request branch, rewrite the branch
   so no commit contains the value. On `main` the history is not rewritten:
   after rotating, add the finding's fingerprint (`commit:file:rule:line`,
   printed by gitleaks) to `.gitleaksignore` with a comment.

**False positives** (a fake key in a test fixture) get a narrow entry in
`.gitleaks.toml`: one `[[allowlists]]` block with `condition = "AND"`, the
fixture's exact path and a regex for the fake value, and a comment saying why
it is safe. Global regexes and path globs are not allowed. Better still,
build fake credentials at runtime in tests, so nothing in the repository
matches a rule (see `scripts/secret-scan-test.sh`). A fake value that is only
in the history and not on `main` (for example on the branch of a closed pull
request, which `make secrets` scans in a full clone) gets its fingerprint in
`.gitleaksignore` with a comment instead.
