#!/bin/sh
# Fails when an operational name of an older release appears in the
# repository outside the allowlist below: those from before the move to
# keepia (until 1.6, #585) and those of keepia Archive (1.7 to 1.10, #164).
# Tracked and untracked (not ignored) text files count. The checks, each
# reported with its own words; until 1.6:
#
#   address  the repository github.com/pklnx/mail-archive (also as the slug
#            pklnx/mail-archive), the image ghcr.io/pklnx/mail-archive and
#            the docs site pklnx.github.io/mail-archive; case is ignored
#   wrapper  ./ma, the old name of the ./ka wrapper
#   command  mail-archive as the command (mail-archive sync, bin/mail-archive,
#            cmd/mail-archive, the Cobra name) and as the Compose service or
#            local image (docker compose run --rm mail-archive, mail-archive:local)
#   metrics  the old metric prefix mail_archive_
#   header   the old webhook header X-Mail-Archive-Id; case is ignored
#
# 1.7 to 1.10 (keepia Archive):
#
#   kimage     the image ghcr.io/keepia/archive; case is ignored (the
#              repository's URL github.com/keepia/archive is not checked)
#   kvariable  a variable KEEPIA_ARCHIVE_* outside the alias table
#   kwrapper   ./ka, the old name of the ./archivum wrapper
#   kcommand   keepia-archive as the command, the Compose service or the
#              local image, as for mail-archive above
#   kmetrics   the old metric prefix keepia_archive_
#   kheader    the old webhook header X-Keepia-Archive-Id; case is ignored
#
# The brand, dropped with the move to archivum (1.11, #164):
#
#   brand      the word keepia, in any case and any form (keepia Archive,
#              keepia-archive, @keepia/, keepia/archive#N, KEEPIA_ARCHIVE_);
#              a line that another check reports needs an entry for that
#              check and one for brand
#
# The old names that still work (until 2.0) are allowed only where they are
# kept on purpose: the ./ka and ./ma wrappers, the Compose aliases and
# fallbacks, the alias table, the image's links, the metrics and the headers
# written under all names, the bundles of older releases kept for the
# upgrade tests, and the docs and tests that say so. Names that never change (the session cookie
# mail_archive_session, the pg_notify channel mail_archive_jobs, the
# cryptographic and format labels and the application names) are allowed
# where they are defined or described. keepia is allowed only with a reason:
# the labels and old names above, released migrations, historic text, and
# until part 1 of #164 (#168) the keepia design system, logo files and the
# product name in the web UI (the last block of the list, which part 1
# removes).
#
# Usage: scripts/old-names.sh [DIR]
#   DIR             the repository to check; default: this script's repository
#   OLD_NAMES_ALLOW a file with another allowlist, in the format below (tests)
#
# An allowlist line is CHECK, a tab, PATH, a tab, and TEXT: a hit of the
# check CHECK (or of any check but brand when CHECK is *) is allowed if its file is
# PATH (or lies under PATH when PATH ends with /) and the line contains TEXT
# literally; TEXT * allows every line. An entry that allows no hit fails the
# check too, so the list only shrinks.
set -eu

here=$(cd "$(dirname "$0")" && pwd)
dir=${1:-$here/..}
cd "$dir"

allow=$(mktemp)
hits=$(mktemp)
trap 'rm -f "$allow" "$hits"' EXIT
if [ -n "${OLD_NAMES_ALLOW:-}" ]; then
	cat "$OLD_NAMES_ALLOW" > "$allow"
else
	cat > "$allow" << 'EOF'
# The check itself.
*	scripts/old-names.sh	*
*	scripts/old-names-test.sh	*
# The notes of the first release from the public repository say where the
# images of the older releases are (#672).
address	scripts/release-notes.sh	\`ghcr.io/pklnx/mail-archive\` up to 1.6.3
address	scripts/next-version-test.sh	"release-notes: first from the public repository, older images"
# Historic text.
address	docs/guide/operations.md	1.6.3 were published as `ghcr.io/pklnx/mail-archive`
address	docs/guide/operations.md	`ghcr.io/pklnx/mail-archive`) does not
address	docs/guide/operations.md	or without a tag, or `ghcr.io/pklnx/mail-archive`), or
command	docs/development/flaky-tests.md	TestStartCancelNotRecorded
# Released migrations are never edited.
wrapper	internal/store/migrations/	*
command	internal/store/migrations/	*
# ./ma: the wrapper, and where it is tested and documented (until 2.0).
wrapper	ma	*
# The upgrade test runs a 1.6.0 installation and its scripts unchanged.
*	scripts/compose-upgrade-test.sh	*
*	scripts/release-bundle.sh	*
*	.github/workflows/ci.yml	*
*	docs/guide/getting-started.md	and `./ma`, its old names, which run `./archivum`
*	docs/guide/getting-started.md	names `./ka`, `./ma`, `docker compose run --rm keepia-archive
*	docs/guide/getting-started.md	`./ma` note the new name on stderr.
kwrapper	docs/guide/getting-started.md	the `./archivum` wrapper (and `./ka`
kwrapper	docs/guide/getting-started.md	keep working until 2.0; `./ka` and
wrapper	docs/guide/operations.md	`./ka`, `./ma`,
*	docs/guide/operations.md	`./ka` and `./ma`, the old names of `./archivum`
wrapper	docs/guide/operations.md	`./archivum` is the `./ma` of those versions
wrapper	docs/guide/operations.md	- **`./ka` and `./ma` print a note on stderr on every call**
wrapper	docs/reference/cli.md	and `./ma` run `./archivum`
kwrapper	docs/reference/cli.md	`mail-archive`, and `./ka`
wrapper	cmd/archivum/commands.go	./ma
wrapper	cmd/archivum/commands_test.go	./ma
wrapper	cmd/archivum/datadir_test.go	./ma
wrapper	cmd/archivum/ka_test.go	./ma
# The command's old name: the image's link, the Compose aliases, their tests
# and docs (until 2.0).
*	Dockerfile	ln -s archivum /out/bin/
*	.gitignore	./cmd/keepia-archive (1.7 to 1.10) and ./cmd/mail-archive
command	docker-compose.yml	*
*	scripts/compose-env-test.sh	*
*	scripts/compose-smoke-test.sh	*
command	docs/guide/getting-started.md	docker compose run --rm mail-archive
# Never changed: the application names and the attestation's format label,
# which "mail-archive encryption", "jobs" and "export" also match.
command	internal/store/writers.go	"mail-archive encryption "
command	internal/store/jobs.go	"mail-archive jobs listener"
command	docs/development/architecture.md	`mail-archive jobs listener`
command	internal/archive/atrest_test.go	"mail-archive encryption enable"
command	internal/archive/convert_test.go	'mail-archive encryption enable'
command	internal/archive/rekey_test.go	"mail-archive encryption
command	cmd/archivum/encryption_rekey_test.go	"mail-archive encryption rekey"
command	internal/attest/statement.go	"mail-archive export v1\n"
command	internal/attest/statement.go	"mail-archive export v2\n"
command	internal/attest/statement.go	statementPrefix = "mail-archive export v"
command	internal/attest/statement_test.go	"mail-archive export v
command	internal/attest/statement_pq_test.go	"mail-archive export v2"
command	docs/development/architecture.md	`mail-archive export v1`
command	docs/development/architecture.md	`mail-archive export v2`
command	docs/guide/gobd-export.md	(first line `mail-archive export v
# An export written by v1.6.0, kept byte for byte: export verify of 1.7
# reads it (internal/gobd/export160_test.go).
*	internal/gobd/testdata/export-v1.6.0/	*
# The release bundle of 1.6.0, kept as files: the upgrade test installs it
# (scripts/compose-upgrade-test.sh, #672).
*	scripts/testdata/bundle-v1.6.0/	*
# The test that pins every name above that never changes.
*	internal/formatlabels/labels_test.go	*
# Metrics under the old prefix (until 2.0), and the never-changed cookie and
# pg_notify channel.
metrics	internal/web/metrics_test.go	`mail_archive_
metrics	docs/guide/operations.md	`mail_archive_
metrics	internal/web/auth.go	"mail_archive_session"
metrics	internal/web/openapi.yaml	mail_archive_session
metrics	docs/reference/security.md	__Host-mail_archive_session
metrics	internal/store/jobs.go	"mail_archive_jobs"
metrics	internal/store/queries/jobs.sql	mail_archive_jobs
metrics	internal/store/db/jobs.sql.go	mail_archive_jobs
metrics	docs/development/architecture.md	LISTEN mail_archive_jobs
# The webhook header under its old name (until 2.0).
header	internal/notify/webhook.go	X-Mail-Archive-Id
header	internal/notify/webhook_internal_test.go	X-Mail-Archive-Id
*	docs/guide/operations.md	`X-Keepia-Archive-Id` and `X-Mail-Archive-Id`; the `User-Agent` is
*	docs/guide/operations.md	and `X-Mail-Archive-Id`, its old names, which are deprecated
kheader	docs/guide/operations.md	`X-Archivum-Id` header, and with the same value as `X-Keepia-Archive-Id`
*	archivum	*
kwrapper	ka	*
*	cmd/archivum/ka_test.go	*
kwrapper	cmd/archivum/commands.go	./ka
kvariable	cmd/archivum/startup.go	its old name KEEPIA_ARCHIVE_PGDATA_VOLUME
kvariable	cmd/archivum/env_test.go	*
kvariable	internal/config/alias_test.go	*
kvariable	internal/config/secrets_test.go	*
kwrapper	scripts/ka-token-test.sh	*
*	scripts/testdata/bundle-v1.10.0/	*
kvariable	docker-compose.yml	*
kcommand	docker-compose.yml	*
kimage	.env.example	(ghcr.io/keepia/archive)
kimage	scripts/next-version-test.sh	*
kvariable	scripts/next-version-test.sh	*
kimage	scripts/release-notes.sh	**First release from the public repository.**
kheader	internal/notify/webhook.go	X-Keepia-Archive-Id
kheader	internal/notify/webhook_internal_test.go	X-Keepia-Archive-Id
kcommand	internal/attest/statement.go	"keepia-archive export statement v2"
kcommand	internal/attest/pq_test.go	"keepia-archive export statement v2"
kcommand	internal/gobd/statement_pq_test.go	"keepia-archive export statement v2"
kcommand	docs/development/architecture.md	`keepia-archive export statement v2`
kcommand	docs/development/flaky-tests.md	*
kwrapper	docs/development/flaky-tests.md	*
kwrapper	internal/store/migrations/	*
kwrapper	docs/guide/operations.md	*
kvariable	docs/guide/operations.md	*
kimage	docs/guide/operations.md	*
kmetrics	docs/guide/operations.md	`keepia_archive_
kvariable	docs/reference/configuration.md	*
# brand: the word keepia (any case), dropped with the move to archivum in
# 1.11 (#164, part 3). Each entry below is a reason to keep it. An entry with
# the check * does not cover brand: every file needs its own brand entries,
# so a whole-file entry for the other checks lets no new keepia text in.
#
# The check itself, the pinned labels' test and the 1.10.0 bundle (kept
# byte for byte for the upgrade test).
brand	scripts/old-names.sh	*
brand	scripts/old-names-test.sh	*
brand	internal/formatlabels/labels_test.go	*
brand	scripts/testdata/bundle-v1.10.0/	*
#
# Migrations are not edited: the released ones never, and 00054 and 00055
# (unreleased) keep their comments too, so the review gate's
# migration-changed rule stays green.
brand	internal/store/migrations/00046_attestation_pq.sql	keepia/archive#
brand	internal/store/migrations/00047_message_stores.sql	keepia/archive#
brand	internal/store/migrations/00048_store_per_account.sql	keepia/archive#
brand	internal/store/migrations/00049_store_split.sql	keepia/archive#
brand	internal/store/migrations/00050_oauth_accounts.sql	keepia/archive#
brand	internal/store/migrations/00051_alert_mail_followups.sql	keepia/archive#
brand	internal/store/migrations/00052_smtp_journal_addresses.sql	keepia/archive#
brand	internal/store/migrations/00053_content_encryption.sql	keepia/archive#
brand	internal/store/migrations/00054_content_crypt.sql	keepia/archive#
brand	internal/store/migrations/00055_content_encryption_rights.sql	keepia/archive#
# Dated log, and the note that keepia/archive#N in such text is the same issue
# as pklnx/archivum#N.
brand	docs/development/flaky-tests.md	*
brand	docs/development/index.md	`pklnx/archivum#N`. The repository was `keepia/archive` until the move to
brand	docs/development/index.md	`keepia/archive#N` in older text (released migrations, dated logs) is the
brand	CLAUDE.md	(`keepia/archive#N` in older text is the same issue
# Labels that never change (internal/formatlabels pins them): content
# encryption, attestation, export statement, the OAuth sign-in key.
brand	internal/formatlabels/doc.go	from keepia Archive itself (#164)
brand	internal/contentcrypt/seal.go	"keepia-archive content
brand	internal/contentcrypt/wrap.go	"keepia-archive content key wrap v1
brand	internal/contentcrypt/wrap_test.go	"keepia-archive content key wrap v1\x00"
brand	internal/attest/attest.go	"keepia-archive attestation v2"
brand	internal/attest/statement.go	"keepia-archive export statement v2"
brand	internal/attest/pq_test.go	"keepia-archive export statement v2"
brand	internal/attest/pq_test.go	the line struct of keepia-archive before format 2
brand	internal/archive/attest_pq_test.go	"keepia-archive attestation v2"
brand	internal/archive/attest_stream_test.go	"keepia-archive attestation v2"
brand	internal/gobd/statement_pq_test.go	= "keepia-archive
brand	docs/development/architecture.md	"keepia-archive content
brand	docs/development/architecture.md	`keepia-archive attestation v2`
brand	docs/development/architecture.md	`keepia-archive export statement v2`
brand	web/src/oauthFlow.ts	"keepia-archive.oauth-sign-in"
brand	web/src/oauth.test.tsx	"keepia-archive.oauth-sign-in"
# The operational names of 1.7 to 1.10, which keep working until 2.0: the
# variables, the binary's and the services' names, the database and volume
# names, the metrics, the header, the bundle, the old image; where they are
# read, written, tested and documented.
brand	docker-compose.yml	KEEPIA_ARCHIVE
brand	docker-compose.yml	keepia-archive
brand	docker-compose.yml	keepia_archive
brand	.github/workflows/ci.yml	KEEPIA_ARCHIVE
brand	.github/workflows/ci.yml	keepia-archive
brand	.github/workflows/ci.yml	keepia_archive
brand	.github/workflows/ci.yml	(#585, #164) and no keepia
brand	archivum	KEEPIA_ARCHIVE
brand	archivum	ghcr.io/keepia/archive
brand	archivum	ghcr\.io/keepia/archive
brand	archivum	see \"Upgrading from keepia Archive\" in docs/guide/operations.md
brand	cmd/archivum/ka_test.go	KEEPIA_ARCHIVE
brand	cmd/archivum/ka_test.go	keepia-archive
brand	cmd/archivum/ka_test.go	keepia_archive
brand	cmd/archivum/ka_test.go	ghcr.io/keepia/archive
brand	docs/guide/getting-started.md	docker compose run --rm keepia-archive
brand	scripts/release-bundle.sh	KEEPIA_ARCHIVE
brand	scripts/release-bundle.sh	keepia-archive
brand	scripts/compose-smoke-test.sh	KEEPIA_ARCHIVE
brand	scripts/compose-smoke-test.sh	keepia-archive
brand	scripts/compose-smoke-test.sh	keepia_archive
brand	scripts/compose-smoke-test.sh	SMOKE_ENV_NAMES=keepia
brand	scripts/compose-smoke-test.sh	must be new, keepia or old
brand	scripts/compose-upgrade-test.sh	KEEPIA_ARCHIVE
brand	scripts/compose-upgrade-test.sh	keepia-archive
brand	scripts/compose-upgrade-test.sh	keepia_archive
brand	scripts/compose-env-test.sh	KEEPIA_ARCHIVE
brand	scripts/compose-env-test.sh	keepia-archive
brand	scripts/compose-env-test.sh	keepia_archive
brand	scripts/compose-env-test.sh	keepia_only
brand	scripts/compose-env-test.sh	keepia prefix
brand	scripts/compose-env-test.sh	keepia-
brand	scripts/compose-env-test.sh	keepia.env
brand	scripts/compose-env-test.sh	img:keepia
brand	scripts/compose-env-test.sh	all-keepia.env
brand	scripts/compose-env-test.sh	in old keepia new
brand	internal/config/alias.go	*
brand	internal/config/alias_test.go	*
brand	internal/config/secrets.go	KEEPIA_ARCHIVE_*
brand	internal/config/secrets_test.go	*
brand	cmd/archivum/env_test.go	*
brand	cmd/archivum/startup.go	its old name KEEPIA_ARCHIVE_PGDATA_VOLUME
brand	cmd/archivum/maintenance.go	keepia_archive
brand	cmd/archivum/maintenance.go	KEEPIA_ARCHIVE_*
brand	cmd/archivum/maintenance_test.go	keepia_archive
brand	cmd/archivum/maintenance_test.go	KEEPIA_ARCHIVE_*
brand	internal/notify/webhook.go	*
brand	internal/notify/webhook_internal_test.go	*
brand	internal/web/metrics.go	"keepia_archive_"
brand	internal/web/metrics_test.go	keepia_archive_
brand	Dockerfile	keepia-archive
brand	.gitignore	/keepia-archive
brand	.dockerignore	/keepia-archive
brand	.env.example	named KEEPIA_ARCHIVE_*
brand	.env.example	keeps keepia-archive and keepia_archive
brand	.env.example	(ghcr.io/keepia/archive)
brand	.github/workflows/release.yml	keepia-archive.tar.gz
brand	scripts/release-notes.sh	keepia-archive.tar.gz
brand	scripts/release-notes.sh	(keepia Archive) reads [Upgrading from keepia Archive]
brand	scripts/next-version-test.sh	*
brand	docs/development/architecture.md	`KEEPIA_ARCHIVE_*`
brand	docs/development/index.md	(keepia_archive with a .env of 1.7 to 1.10
brand	docs/reference/cli.md	keepia-archive
brand	docs/reference/cli.md	keepia_archive
brand	docs/reference/configuration.md	KEEPIA_ARCHIVE_
brand	docs/reference/configuration.md	keepia-archive
brand	docs/reference/configuration.md	keepia_archive
brand	docs/reference/security.md	KEEPIA_ARCHIVE_*
brand	docs/guide/audit-log.md	`keepia-archive_default`
brand	docs/guide/tamper-evidence.md	(up to 1.10: `keepia-archive`)
brand	docs/guide/getting-started.md	keepia-archive.tar.gz
brand	docs/guide/operations.md	keepia-archive
brand	docs/guide/operations.md	keepia_archive
brand	docs/guide/operations.md	KEEPIA_ARCHIVE_
brand	docs/guide/operations.md	ghcr.io/keepia/archive
brand	docs/guide/operations.md	X-Keepia-Archive-Id
brand	docs/guide/operations.md	\(keepia\|mail\)-archive
# The product's name up to 1.10, where the upgrade notes need it: the labels
# and object names that installations of 1.7 to 1.10 keep.
brand	docs/guide/operations.md	Upgrading from keepia Archive
brand	docs/guide/operations.md	Up to 1.10 the product was called keepia Archive
brand	docs/guide/operations.md	`keepia Archive
brand	docs/guide/operations.md	(keepia Archive)
brand	docs/guide/operations.md	-Identity "keepia Archive"
brand	docs/guide/journaling.md	is named `keepia Archive`
brand	docs/guide/journaling.md	-Identity "keepia Archive"
brand	docs/guide/gobd-export.md	(named keepia Archive up to 1.10)
brand	internal/gobd/readme.go	keepia Archive genannt
brand	internal/gobd/readme.go	(named keepia Archive up
brand	internal/gobd/export160_test.go	product was named keepia Archive
# Historic text.
brand	docs/development/process.md	both for the move to keepia
brand	scripts/release-notes.sh	**First release from the public repository.**
# Until the transfer (after-transfer step 4 of #164): the gh api commands
# must reach the repository under its current name.
brand	.claude/github-operations.md	repos/keepia/archive/
# Until part 1 (#168), which removes every entry from here to the end of the
# list: the keepia design system (@keepia/design-system, its theme, tokens
# and registry scope), the keepia logo files and their legal files, and the
# product name in the web UI and the docs site's nav logo. Part 1 also
# rewords or allows the keepia/mail#7 reference in docs/.vitepress/config.mts.
brand	BRAND-ASSETS.md	*
brand	brand-assets.json	*
brand	NOTICE	(the keepia logo and
brand	THIRD_PARTY_NOTICES.md	keepia design system's Carbon theme
brand	THIRD_PARTY_NOTICES.md	`@keepia/` scope
brand	README.md	keepia-archive-lockup-
brand	Makefile	@keepia
brand	.github/workflows/ci.yml	@keepia
brand	archivum	@keepia/design-system
brand	docker-compose.yml	@keepia/design-system
brand	Dockerfile	@keepia
brand	.github/dependabot.yml	@keepia
brand	.github/workflows/docs.yml	@keepia
brand	.github/workflows/release.yml	@keepia/design-system
brand	.claude/rules/web-ui.md	*
brand	scripts/licenses.sh	*
brand	scripts/licenses-test.sh	*
brand	scripts/ci-docs-only-test.sh	keepia-archive-mark.svg
brand	web/.npmrc	*
brand	web/package.json	"@keepia/design-system"
brand	web/pnpm-lock.yaml	*
brand	web/pnpm-workspace.yaml	"@keepia/design-system"
brand	web/index.html	*
brand	web/public/manifest.webmanifest	*
brand	web/src/brand/keepia-archive-favicon.svg	*
brand	web/src/brand/keepia-mark.svg	*
brand	web/src/brandAssets.test.ts	*
brand	web/src/brandTheme.test.ts	*
brand	web/src/ProductMark.tsx	*
brand	web/src/ProductMark.test.tsx	*
brand	web/src/i18n.en.ts	keepia Archive
brand	web/src/i18n.de.ts	keepia Archive
brand	web/src/index.css	*
brand	web/src/layout.css	The keepia mark
brand	web/src/recoveryCodes.test.ts	keepia Archive
brand	web/e2e/brand.ts	*
brand	web/e2e/header.spec.ts	*
brand	web/e2e/login.spec.ts	*
brand	web/e2e/theme.spec.ts	*
brand	web/e2e/primary.spec.ts	"keepia Archive"
brand	web/e2e/user-panel.spec.ts	"keepia Archive"
brand	docs/.npmrc	*
brand	docs/package.json	"@keepia/design-system"
brand	docs/pnpm-lock.yaml	*
brand	docs/pnpm-workspace.yaml	"@keepia/design-system"
brand	docs/.vitepress/config.mts	*
brand	docs/.vitepress/theme/index.ts	*
brand	docs/.vitepress/theme/custom.css	keepia theme
brand	docs/public/keepia-archive-favicon.svg	*
brand	docs/public/keepia-archive-lockup-dark.svg	*
brand	docs/public/keepia-archive-lockup-light.svg	*
brand	docs/public/keepia-archive-mark.svg	*
brand	docs/index.md	/keepia-archive-mark.svg
brand	docs/scripts/check-dist.mjs	*
brand	docs/scripts/screenshots.mjs	"keepia Archive"
brand	docs/guide/web-ui.md	keepia design system
brand	docs/guide/getting-started.md	keepia/design-system#2
brand	docs/development/index.md	@keepia
brand	docs/development/index.md	keepia design
brand	docs/development/index.md	keepia/design-system
brand	docs/development/index.md	keepia-design-system
brand	docs/development/index.md	keepia mark
brand	docs/development/index.md	keepia-mark.svg
brand	docs/development/index.md	tell keepia Archive from
brand	docs/development/index.md	keepia Mail and Docs. The docs show the keepia Archive lockup
brand	docs/development/index.md	keepia VitePress theme
EOF
fi

# search CHECK [-i] PATTERN...: the hits of git grep -E as CHECK<tab>hit.
search() {
	name=$1
	shift
	flags=-nIE
	if [ "$1" = -i ]; then
		flags=-nIiE
		shift
	fi
	# Each PATTERN becomes -e PATTERN, in place.
	n=$#
	while [ "$n" -gt 0 ]; do
		set -- "$@" -e "$1"
		shift
		n=$((n - 1))
	done
	out=$(git grep --untracked "$flags" "$@" -- .) || {
		rc=$?
		[ "$rc" -eq 1 ] || exit "$rc"
		out=
	}
	[ -z "$out" ] || printf '%s\n' "$out" | sed "s/^/$name	/" >> "$hits"
}

cmds='account|attest|audit|auditor|backup|encryption|export|group|hold|import|jobs|keygen|migrate|notify'
cmds="$cmds|prepare-data|reindex|restore-dump|retention|seal-stream|secret-key|serve|setup|status|sync"
cmds="$cmds|unseal-stream|usage|user|verify|worker|--version|--help|help"

search address -i 'pklnx/mail-archive' 'pklnx\.github\.io/mail-archive'
search wrapper '(^|[^A-Za-z0-9_.])\./ma([^A-Za-z0-9_]|$)'
search command "mail-archive ($cmds)([^A-Za-z0-9_-]|\$)" \
	'compose( [^|;&]*)? (run|exec|config|logs)( [^|;&]*)? mail-archive(-keygen|-keys)?([^A-Za-z0-9_.-]|$)' \
	'(bin|cmd)/mail-archive([^A-Za-z0-9_.-]|$)' 'mail-archive:(local|smoke|multiarch)' \
	'^  mail-archive(-keygen|-keys)?:' 'extends: mail-archive' 'Use: *"mail-archive"' 'return "mail-archive"'
search metrics 'mail_archive_[a-z]'
search header -i 'X-Mail-Archive-Id'
search kimage -i 'ghcr\.io/keepia/archive'
search kvariable 'KEEPIA_ARCHIVE_[A-Z0-9]'
search kwrapper '(^|[^A-Za-z0-9_.])\./ka([^A-Za-z0-9_]|$)'
search kcommand "keepia-archive ($cmds)([^A-Za-z0-9_-]|\$)" \
	'compose( [^|;&]*)? (run|exec|config|logs)( [^|;&]*)? keepia-archive(-keygen|-keys)?([^A-Za-z0-9_.-]|$)' \
	'(bin|cmd)/keepia-archive([^A-Za-z0-9_.-]|$)' 'keepia-archive:(local|smoke|multiarch|notices)' \
	'^  keepia-archive(-keygen|-keys)?:' 'extends: keepia-archive' 'Use: *"keepia-archive"' 'return "keepia-archive"'
search kmetrics 'keepia_archive_[a-z]'
search kheader -i 'X-Keepia-Archive-Id'
search brand -i 'keepia'

awk -v allowfile="$allow" '
BEGIN {
	tab = sprintf("\t")
	word["address"] = "old address"
	word["wrapper"] = "old wrapper name"
	word["command"] = "old command or service name"
	word["metrics"] = "old metric name"
	word["header"] = "old header name"
	word["kimage"] = "old image name (1.7 to 1.10)"
	word["kvariable"] = "old variable name (1.7 to 1.10)"
	word["kwrapper"] = "old wrapper name (1.7 to 1.10)"
	word["kcommand"] = "old command or service name (1.7 to 1.10)"
	word["kmetrics"] = "old metric name (1.7 to 1.10)"
	word["kheader"] = "old header name (1.7 to 1.10)"
	word["brand"] = "keepia, the brand dropped in 1.11"
	while ((getline line < allowfile) > 0) {
		if (line == "" || line ~ /^#/) continue
		i = index(line, tab)
		rest = substr(line, i + 1)
		j = index(rest, tab)
		if (i == 0 || j == 0) { print "old-names: allowlist line without two tabs: " line; bad = 1; continue }
		n++
		check[n] = substr(line, 1, i - 1)
		path[n] = substr(rest, 1, j - 1)
		text[n] = substr(rest, j + 1)
		entry[n] = line
		used[n] = 0
		if (check[n] != "*" && !(check[n] in word)) { print "old-names: allowlist line with an unknown check: " line; bad = 1 }
	}
}
$0 != "" {
	# check<tab>path:line:content; paths in this repository hold no colon.
	c = $0; sub(/\t.*/, "", c)
	hit = substr($0, length(c) + 2)
	p = hit; sub(/:.*/, "", p)
	content = hit; sub(/^[^:]*:[0-9]+:/, "", content)
	ok = 0
	for (k = 1; k <= n; k++) {
		incheck = (check[k] == "*" && c != "brand") || check[k] == c
		inpath = (p == path[k]) || (path[k] ~ /\/$/ && index(p, path[k]) == 1)
		if (incheck && inpath && (text[k] == "*" || index(content, text[k]) > 0)) { used[k] = 1; ok = 1 }
	}
	if (!ok) { print word[c] ": " hit; bad = 1 }
}
END {
	for (k = 1; k <= n; k++) if (!used[k]) { print "old-names: allowlist entry allows nothing, remove it: " entry[k]; bad = 1 }
	if (bad) {
		print "old-names: use ghcr.io/pklnx/archivum, ARCHIVUM_*, ./archivum, archivum, archivum_ and X-Archivum-Id (scripts/old-names.sh)"
		exit 1
	}
}
' "$hits"
