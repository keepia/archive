#!/bin/sh
# Fails when a name from before the move to keepia (#585) appears in the
# repository outside the allowlist below. Tracked and untracked (not
# ignored) text files count. The checks, each reported with its own words:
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
# The old names that still work (until 2.0) are allowed only where they are
# kept on purpose: the ./ma wrapper, the Compose aliases, the image's link,
# the metrics and the header written under both names, and the docs and
# tests that say so. Names that never change (the session cookie
# mail_archive_session, the pg_notify channel mail_archive_jobs, the
# cryptographic and format labels and the application names) are allowed
# where they are defined or described.
#
# Usage: scripts/old-names.sh [DIR]
#   DIR             the repository to check; default: this script's repository
#   OLD_NAMES_ALLOW a file with another allowlist, in the format below (tests)
#
# An allowlist line is CHECK, a tab, PATH, a tab, and TEXT: a hit of the
# check CHECK (or of any check when CHECK is *) is allowed if its file is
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
command	docs/development/flaky-tests.md	TestStartCancelNotRecorded
# Released migrations are never edited.
wrapper	internal/store/migrations/	*
command	internal/store/migrations/	*
# ./ma: the wrapper, and where it is tested and documented (until 2.0).
wrapper	ma	*
wrapper	scripts/compose-smoke-test.sh	*
# The upgrade test runs a 1.6.0 installation and its scripts unchanged.
wrapper	scripts/compose-upgrade-test.sh	*
command	scripts/compose-upgrade-test.sh	--no-deps -T mail-archive --version
wrapper	scripts/release-bundle.sh	wrapper (and ./ma, its old name)
wrapper	.github/workflows/ci.yml	./ma, as after an upgrade from 1.6
wrapper	docs/guide/getting-started.md	the `./ka` wrapper (and `./ma`, its
wrapper	docs/guide/getting-started.md	names `./ma` and `docker compose run --rm mail-archive
wrapper	docs/guide/getting-started.md	2.0; `./ma` notes the new name on stderr.
wrapper	docs/guide/operations.md	`./ka`, `./ma`,
wrapper	docs/guide/operations.md	`./ma`, the old name of `./ka`
wrapper	docs/guide/operations.md	`./ka` is the `./ma` of those versions
wrapper	docs/reference/cli.md	and `./ma` runs `./ka`
wrapper	cmd/keepia-archive/commands.go	./ma
wrapper	cmd/keepia-archive/commands_test.go	./ma
wrapper	cmd/keepia-archive/datadir_test.go	./ma
wrapper	cmd/keepia-archive/ka_test.go	./ma
# The command's old name: the image's link, the Compose aliases, their tests
# and docs (until 2.0).
command	Dockerfile	ln -s keepia-archive /out/bin/mail-archive
command	.gitignore	./cmd/mail-archive before 1.7
command	docker-compose.yml	*
command	scripts/compose-env-test.sh	docker compose run --rm mail-archive ...
command	scripts/compose-smoke-test.sh	--entrypoint /usr/local/bin/mail-archive
command	docs/guide/getting-started.md	docker compose run --rm mail-archive
# Never changed: the application names and the attestation's format label,
# which "mail-archive encryption", "jobs" and "export" also match.
command	internal/store/writers.go	"mail-archive encryption "
command	internal/store/jobs.go	"mail-archive jobs listener"
command	docs/development/architecture.md	`mail-archive jobs listener`
command	internal/archive/atrest_test.go	"mail-archive encryption enable"
command	internal/archive/convert_test.go	'mail-archive encryption enable'
command	internal/archive/rekey_test.go	"mail-archive encryption
command	cmd/keepia-archive/encryption_rekey_test.go	"mail-archive encryption rekey"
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
header	docs/guide/operations.md	as `X-Mail-Archive-Id`,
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

awk -v allowfile="$allow" '
BEGIN {
	tab = sprintf("\t")
	word["address"] = "old address"
	word["wrapper"] = "old wrapper name"
	word["command"] = "old command or service name"
	word["metrics"] = "old metric name"
	word["header"] = "old header name"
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
		incheck = (check[k] == "*" || check[k] == c)
		inpath = (p == path[k]) || (path[k] ~ /\/$/ && index(p, path[k]) == 1)
		if (incheck && inpath && (text[k] == "*" || index(content, text[k]) > 0)) { used[k] = 1; ok = 1 }
	}
	if (!ok) { print word[c] ": " hit; bad = 1 }
}
END {
	for (k = 1; k <= n; k++) if (!used[k]) { print "old-names: allowlist entry allows nothing, remove it: " entry[k]; bad = 1 }
	if (bad) {
		print "old-names: use github.com/keepia/archive, ghcr.io/keepia/archive, ./ka, keepia-archive, keepia_archive_ and X-Keepia-Archive-Id (scripts/old-names.sh)"
		exit 1
	}
}
' "$hits"
