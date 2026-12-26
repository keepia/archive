GO        ?= go
BIN       := bin/archivum
VERSION   ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
# sqlc version for code generation. Dependabot cannot update `go run pkg@version`,
# so bump it here by hand.
SQLC      := GOTOOLCHAIN=$$($(GO) env GOVERSION) $(GO) run github.com/sqlc-dev/sqlc/cmd/sqlc@v1.31.1
# gitleaks version for secret scanning. Dependabot cannot update
# `go install pkg@version` either, so bump it here by hand and rescan the full
# history (`make secrets`) after a bump.
GITLEAKS_VERSION := v8.30.1
GITLEAKS  := bin/gitleaks-$(GITLEAKS_VERSION)/gitleaks
# Git history to scan; `make secrets` scans all refs unless SECRETS_LOG_OPTS
# (git log options, e.g. a commit range) is set.
SECRETS_SOURCE ?= .
TEST_DATABASE_URL ?= postgres://mailarchive:mailarchive@localhost:5432/mailarchive?sslmode=disable
# The Carbon and IBM Plex packages of the web UI report usage to IBM after
# install. web/pnpm-workspace.yaml blocks their install scripts; this is a
# second guard for every recipe here (web, web-test, web-e2e, docs-screenshots).
export IBM_TELEMETRY_DISABLED := true
# Makes pnpm available for the web, web-e2e and docs recipes: a pnpm already on
# PATH is used as is, corepack is enabled only when there is none. Use your own
# pnpm by putting it on PATH, or skip the step with `make PNPM_SETUP=true ...`.
# scripts/makefile-pnpm-test.sh guards this.
PNPM_SETUP ?= command -v pnpm >/dev/null 2>&1 || corepack enable
# @pklnx/design-system comes from GitHub Packages (web/.npmrc, docs/.npmrc) and
# needs a classic token with read:packages in NODE_AUTH_TOKEN
# (docs/development/index.md, "Setup"). pnpm reads no credentials from
# a project .npmrc, so the pnpm recipes get the token through
# pnpm_config__auth, scoped to @pklnx; pnpm expands the placeholder. Without
# NODE_AUTH_TOKEN nothing is set, and a token in ~/.npmrc still works.
ifdef NODE_AUTH_TOKEN
export pnpm_config__auth := {"https://npm.pkg.github.com":{"@pklnx":{"authToken":"$${NODE_AUTH_TOKEN}"}}}
endif
# The image builds pass NODE_AUTH_TOKEN as the build secret node_auth_token
# (Dockerfile) and stop with this message when it is unset.
NEED_NODE_AUTH_TOKEN = @test -n "$$NODE_AUTH_TOKEN" || { echo 'NODE_AUTH_TOKEN is not set: the image build installs @pklnx/design-system from GitHub Packages and needs a classic token with read:packages (docs/development/index.md, "Setup")' >&2; exit 1; }

.PHONY: web web-test docs docs-screenshots build test test-unit lint vuln secrets secrets-test generate sqlc-check tidy docker docker-multiarch clean

## web: build the web UI (embedded by `build`)
web:
	cd web && $(PNPM_SETUP) && pnpm install --frozen-lockfile && pnpm build

## web-test: typecheck and unit-test the web UI
web-test:
	cd web && pnpm install --frozen-lockfile && pnpm typecheck && pnpm test

.PHONY: web-e2e
## web-e2e: end-to-end tests of the web UI against the demo server (needs DEMO_DATABASE_URL)
web-e2e:
	@: "$${DEMO_DATABASE_URL:?set DEMO_DATABASE_URL to a PostgreSQL URL with CREATEDB}"
	cd web && $(PNPM_SETUP) && pnpm install --frozen-lockfile && pnpm e2e

## docs: build the documentation site into docs/.vitepress/dist
docs:
	cd docs && $(PNPM_SETUP) && pnpm install --frozen-lockfile && pnpm build

## docs-screenshots: regenerate docs/public/screenshots (needs DEMO_DATABASE_URL)
docs-screenshots:
	scripts/docs-screenshots.sh

build:
	$(GO) build -trimpath -ldflags="-s -w -X main.version=$(VERSION)" -o $(BIN) ./cmd/archivum

# go test's limit per package, the same as in .github/workflows/ci.yml. Go's
# default of 10 min is too short with -race: internal/archive and
# internal/store can take longer, and on a slow machine so can
# internal/attachtext, which test-unit runs too (up to 813 s in CI).
GO_TEST_TIMEOUT := 35m

## test: all tests, including PostgreSQL integration tests
test:
	TEST_DATABASE_URL="$(TEST_DATABASE_URL)" $(GO) test -race -shuffle=on -count=1 -timeout=$(GO_TEST_TIMEOUT) ./...

## test-unit: tests that need no database
test-unit:
	$(GO) test -race -shuffle=on -timeout=$(GO_TEST_TIMEOUT) ./...

lint:
	golangci-lint run

# govulncheck must be built with the project's toolchain (see go.mod) to load
# packages that require it.
vuln:
	GOTOOLCHAIN=$$($(GO) env GOVERSION) $(GO) run golang.org/x/vuln/cmd/govulncheck@v1.8.0 ./...

# gitleaks is built with the project's toolchain and verified through the Go
# checksum database, like govulncheck.
$(GITLEAKS):
	GOTOOLCHAIN=$$($(GO) env GOVERSION) GOBIN="$(CURDIR)/$(dir $(GITLEAKS))" $(GO) install \
		-ldflags=-X=github.com/zricethezav/gitleaks/v8/version.Version=$(GITLEAKS_VERSION) \
		github.com/zricethezav/gitleaks/v8@$(GITLEAKS_VERSION)

## secrets: scan the git history (all refs by default) for committed credentials
secrets: $(GITLEAKS)
	$(GITLEAKS) git --redact --verbose --no-banner --exit-code 1 --config .gitleaks.toml \
		--log-opts="$$SECRETS_LOG_OPTS" $(SECRETS_SOURCE)

## secrets-test: self-test of the secret scan (temporary git repos, no network)
secrets-test: $(GITLEAKS)
	GITLEAKS="$(CURDIR)/$(GITLEAKS)" sh scripts/secret-scan-test.sh

.PHONY: review-gate review-gate-test review-gate-tools
# Review gate (scripts/review-gate.sh, docs/development/review-gate.md):
# deterministic checks on what the branch changes. Tool versions are pinned
# here and in tools/review-gate/package-lock.json (squawk, oxlint,
# oxlint-tsgolint); bump them by hand,
# like sqlc and gitleaks. Each Go tool is built with the project's toolchain
# into its own folder under bin/, verified through the Go checksum database.
GOLANGCI_LINT_VERSION := v2.14.0
GOLANGCI_LINT := bin/golangci-lint-$(GOLANGCI_LINT_VERSION)/golangci-lint
ACTIONLINT_VERSION := v1.7.12
ACTIONLINT := bin/actionlint-$(ACTIONLINT_VERSION)/actionlint
SQUAWK := tools/review-gate/node_modules/.bin/squawk
SQUAWK_STAMP := tools/review-gate/node_modules/.installed
# oxlint and its type-aware engine come from the same npm install.
OXLINT := tools/review-gate/node_modules/.bin/oxlint
TSGOLINT := tools/review-gate/node_modules/.bin/tsgolint
# zizmor comes from PyPI (tools/review-gate/requirements.txt: pinned version,
# hash of every wheel) into a venv of its own under bin/.
ZIZMOR := bin/zizmor-venv/bin/zizmor
ZIZMOR_STAMP := bin/zizmor-venv/.installed
PYTHON3 ?= python3
# The branch or commit the gate compares against (CI: the pull request's base).
BASE ?= origin/main
REVIEW_GATE_ENV = GOLANGCI_LINT="$(abspath $(GOLANGCI_LINT))" ACTIONLINT="$(abspath $(ACTIONLINT))" SQUAWK="$(abspath $(SQUAWK))" ZIZMOR="$(abspath $(ZIZMOR))" OXLINT="$(abspath $(OXLINT))" TSGOLINT="$(abspath $(TSGOLINT))"

$(GOLANGCI_LINT):
	GOTOOLCHAIN=$$($(GO) env GOVERSION) GOBIN="$(CURDIR)/$(dir $(GOLANGCI_LINT))" $(GO) install \
		github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)

$(ACTIONLINT):
	GOTOOLCHAIN=$$($(GO) env GOVERSION) GOBIN="$(CURDIR)/$(dir $(ACTIONLINT))" $(GO) install \
		github.com/rhysd/actionlint/cmd/actionlint@$(ACTIONLINT_VERSION)

# npm ci installs exactly the lockfile (integrity hashes, no install scripts).
$(SQUAWK_STAMP): tools/review-gate/package-lock.json
	npm ci --ignore-scripts --no-audit --no-fund --prefix tools/review-gate
	touch $@

# --require-hashes: every file must match its pinned hash; --only-binary: no
# build from source. The venv is rebuilt whenever requirements.txt changes.
$(ZIZMOR_STAMP): tools/review-gate/requirements.txt
	rm -rf bin/zizmor-venv
	$(PYTHON3) -m venv bin/zizmor-venv
	bin/zizmor-venv/bin/pip install --disable-pip-version-check --quiet --no-deps --only-binary=:all: --require-hashes -r tools/review-gate/requirements.txt
	touch $@

## review-gate-tools: build or install the review gate's tools
review-gate-tools: $(GOLANGCI_LINT) $(ACTIONLINT) $(SQUAWK_STAMP) $(ZIZMOR_STAMP)

## review-gate: check what the branch changes against BASE (one line; non-zero on findings or tool errors)
review-gate: review-gate-tools
	@$(REVIEW_GATE_ENV) BASE="$(BASE)" sh scripts/review-gate.sh

## review-gate-test: self-test of the review gate (temp git repos, no network)
review-gate-test: review-gate-tools
	$(REVIEW_GATE_ENV) sh scripts/review-gate-test.sh

## generate: regenerate database code from internal/store/queries
generate:
	$(SQLC) generate

## sqlc-check: fail if generated database code is stale or queries are invalid
sqlc-check: generate
	$(SQLC) vet
	git diff --exit-code -- internal/store/db
	@test -z "$$(git ls-files --others --exclude-standard -- internal/store/db)" || { echo "untracked generated files in internal/store/db"; exit 1; }

tidy:
	$(GO) mod tidy
	$(GO) mod verify

docker:
	$(NEED_NODE_AUTH_TOKEN)
	docker build --secret id=node_auth_token,env=NODE_AUTH_TOKEN --build-arg VERSION=$(VERSION) -t archivum:local .

docker-multiarch:
	$(NEED_NODE_AUTH_TOKEN)
	docker buildx build --secret id=node_auth_token,env=NODE_AUTH_TOKEN --platform linux/amd64,linux/arm64 --build-arg VERSION=$(VERSION) -t archivum:multiarch .

clean:
	rm -rf bin
