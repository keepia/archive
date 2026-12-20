#!/bin/sh
# Tests scripts/old-names.sh in temporary git repositories, then runs it on
# this repository. No network.
#
# Usage: scripts/old-names-test.sh
#   OLD_NAMES=path  test another copy of the script (for counter-proofs)
set -eu

here=$(cd "$(dirname "$0")" && pwd)
script=${OLD_NAMES:-$here/old-names.sh}
script=$(cd "$(dirname "$script")" && pwd)/$(basename "$script")
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
tab=$(printf '\t')
failed=0 passed=0

GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
export GIT_CONFIG_GLOBAL GIT_CONFIG_NOSYSTEM

fail() {
	echo "FAIL $1: $2"
	failed=$((failed + 1))
}

# repo NAME: a fresh repository $tmp/NAME with one committed file holding
# only new names and names the checks must not match, and the allowlist
# $tmp/NAME.allow (empty).
repo() {
	r=$tmp/$1
	mkdir -p "$r/docs" "$r/scripts"
	git -C "$r" init -q
	printf '%s\n' "https://github.com/keepia/archive" \
		"https://github.com/keepia/archive/blob/main/docs/guide/" "mail-archive.tar.gz" \
		"keepia-archive.tar.gz" "./archivum sync" "../../ma" "../../ka" "./mail/x" "./kafka" \
		"archivum sync" "docker compose run --rm archivum sync" "bin/archivum" "archivum:local" \
		"a mail-archive installation" "a keepia-archive installation" "archivum_users 1" \
		"MAIL_ARCHIVE_SECRET_KEY=x" "mail_archive.collation_reindexed" "KEEPIA_ARCHIVE_" \
		"X-Archivum-Id: 1" "ghcr.io/pklnx/archivum:1.11.0" > "$r/docs/new.md"
	git -C "$r" add -A
	git -C "$r" -c user.name=t -c user.email=t@example.invalid commit -q -m init
	: > "$tmp/$1.allow"
}

# check NAME RC SUBSTRING: the script on $tmp/NAME with $tmp/NAME.allow exits
# RC and (if SUBSTRING is not empty) prints SUBSTRING.
check() {
	rc=0
	out=$(OLD_NAMES_ALLOW="$tmp/$1.allow" sh "$script" "$tmp/$1" 2>&1) || rc=$?
	if [ "$rc" -ne "$2" ]; then
		fail "$1" "exit $rc, want $2: $out"
	elif [ -n "$3" ] && ! printf '%s\n' "$out" | grep -qF -- "$3"; then
		fail "$1" "output lacks '$3': $out"
	else
		passed=$((passed + 1))
	fi
}

repo clean
check clean 0 ""

repo github
echo "see https://github.com/pklnx/mail-archive/issues/1" > "$tmp/github/docs/a.md"
check github 1 "old address: docs/a.md:1:see https://github.com/pklnx/mail-archive/issues/1"

repo image
echo "KEEPIA_ARCHIVE_IMAGE=ghcr.io/pklnx/mail-archive:1.6.1" > "$tmp/image/env"
check image 1 "old address: env:1:"

repo docs-site
echo "https://pklnx.github.io/mail-archive/guide/" > "$tmp/docs-site/docs/a.md"
check docs-site 1 "old address: docs/a.md:1:"

repo slug
echo "gh api repos/pklnx/mail-archive/pulls" > "$tmp/slug/scripts/x.sh"
check slug 1 "old address: scripts/x.sh:1:"

repo upper-case
echo "https://GitHub.com/PKLNX/Mail-Archive" > "$tmp/upper-case/docs/a.md"
check upper-case 1 "old address: docs/a.md:1:"

# Committed files count as well as untracked ones.
repo committed
echo "ghcr.io/pklnx/mail-archive" > "$tmp/committed/docs/b.md"
git -C "$tmp/committed" add -A
git -C "$tmp/committed" -c user.name=t -c user.email=t@example.invalid commit -q -m b
check committed 1 "old address: docs/b.md:1:"

# An ignored file does not count.
repo ignored
echo "dist/" > "$tmp/ignored/.gitignore"
mkdir "$tmp/ignored/dist"
echo "ghcr.io/pklnx/mail-archive" > "$tmp/ignored/dist/notes.md"
check ignored 0 ""

# An allowed line passes; another old address in the same file does not.
repo allowed
printf '%s\n' "**First release** see https://pklnx.github.io/mail-archive/x" > "$tmp/allowed/scripts/notes.sh"
printf 'address%sscripts/notes.sh%s**First release**\n' "$tab" "$tab" > "$tmp/allowed.allow"
check allowed 0 ""
repo allowed-other-line
printf '%s\n' "**First release** see https://pklnx.github.io/mail-archive/x" \
	"Image: ghcr.io/pklnx/mail-archive" > "$tmp/allowed-other-line/scripts/notes.sh"
printf 'address%sscripts/notes.sh%s**First release**\n' "$tab" "$tab" > "$tmp/allowed-other-line.allow"
check allowed-other-line 1 "old address: scripts/notes.sh:2:Image: ghcr.io/pklnx/mail-archive"

# A directory entry allows every file under it, and only there.
repo directory
mkdir "$tmp/directory/.claude" "$tmp/directory/.claudex"
echo "repos/pklnx/mail-archive" > "$tmp/directory/.claude/ops.md"
echo "repos/pklnx/mail-archive" > "$tmp/directory/.claudex/ops.md"
printf 'address%s.claude/%s*\n' "$tab" "$tab" > "$tmp/directory.allow"
check directory 1 "old address: .claudex/ops.md:1:"
if printf '%s\n' "$out" | grep -qF ".claude/ops.md"; then
	fail "directory: .claude/ops.md allowed" "$out"
else
	passed=$((passed + 1))
fi

# A file entry does not cover another file with the same prefix.
repo file-prefix
echo "ghcr.io/pklnx/mail-archive" > "$tmp/file-prefix/docs/a.md.bak"
printf 'address%sdocs/a.md%s*\n' "$tab" "$tab" > "$tmp/file-prefix.allow"
check file-prefix 1 "old address: docs/a.md.bak:1:"

# An entry that allows nothing fails, so the list only shrinks.
repo stale
printf 'address%sdocs/gone.md%s*\n' "$tab" "$tab" > "$tmp/stale.allow"
check stale 1 "allowlist entry allows nothing, remove it: address${tab}docs/gone.md"

# The old command and wire names (#585, part 6; those of 1.7 to 1.10, #164),
# each with its own words.
for c in \
	"wrapper|./ma sync|old wrapper name: docs/a.md:1:" \
	"wrapper-line-start|./ma|old wrapper name: docs/a.md:1:" \
	"wrapper-quoted|run \`./ma migrate\`|old wrapper name: docs/a.md:1:" \
	"command|mail-archive sync --account work|old command or service name: docs/a.md:1:" \
	"command-version|mail-archive --version|old command or service name: docs/a.md:1:" \
	"service-run|docker compose run --rm -T mail-archive backup|old command or service name: docs/a.md:1:" \
	"service-keys|docker compose --progress quiet run --rm mail-archive-keys \"\$@\"|old command or service name: docs/a.md:1:" \
	"service-definition|  mail-archive-keygen:|old command or service name: docs/a.md:1:" \
	"binary|COPY /out/bin/ /usr/local/bin/mail-archive|old command or service name: docs/a.md:1:" \
	"package|go build ./cmd/mail-archive|old command or service name: docs/a.md:1:" \
	"image|image: mail-archive:local|old command or service name: docs/a.md:1:" \
	"cobra|Use: \"mail-archive\",|old command or service name: docs/a.md:1:" \
	"metrics|mail_archive_users{kind=\"admin\"} 1|old metric name: docs/a.md:1:" \
	"header|req.Header.Set(\"X-Mail-Archive-Id\", id)|old header name: docs/a.md:1:" \
	"header-case|x-mail-archive-id: 1|old header name: docs/a.md:1:" \
	"kimage|image: ghcr.io/keepia/archive:1.7.0|old image name (1.7 to 1.10): docs/a.md:1:" \
	"kimage-case|GHCR.io/Keepia/Archive|old image name (1.7 to 1.10): docs/a.md:1:" \
	"kvariable|KEEPIA_ARCHIVE_SECRET_KEY=x|old variable name (1.7 to 1.10): docs/a.md:1:" \
	"kwrapper|./ka sync|old wrapper name (1.7 to 1.10): docs/a.md:1:" \
	"kwrapper-line-start|./ka|old wrapper name (1.7 to 1.10): docs/a.md:1:" \
	"kcommand|keepia-archive sync --account work|old command or service name (1.7 to 1.10): docs/a.md:1:" \
	"kservice-run|docker compose run --rm -T keepia-archive backup|old command or service name (1.7 to 1.10): docs/a.md:1:" \
	"kservice-definition|  keepia-archive-keys:|old command or service name (1.7 to 1.10): docs/a.md:1:" \
	"kbinary|go build ./cmd/keepia-archive|old command or service name (1.7 to 1.10): docs/a.md:1:" \
	"kimage-local|image: keepia-archive:local|old command or service name (1.7 to 1.10): docs/a.md:1:" \
	"kcobra|Use: \"keepia-archive\",|old command or service name (1.7 to 1.10): docs/a.md:1:" \
	"kmetrics|keepia_archive_users{kind=\"admin\"} 1|old metric name (1.7 to 1.10): docs/a.md:1:" \
	"kheader|x-keepia-archive-id: 1|old header name (1.7 to 1.10): docs/a.md:1:"; do
	name=${c%%|*}
	rest=${c#*|}
	repo "$name"
	printf '%s\n' "${rest%%|*}" > "$tmp/$name/docs/a.md"
	check "$name" 1 "${rest#*|}"
done

# An entry allows the hits of its own check only; * allows every check.
repo check-scoped
printf '%s\n' "./ma sync with mail_archive_users" > "$tmp/check-scoped/docs/a.md"
printf 'wrapper%sdocs/a.md%s*\n' "$tab" "$tab" > "$tmp/check-scoped.allow"
check check-scoped 1 "old metric name: docs/a.md:1:"
if printf '%s\n' "$out" | grep -qF "old wrapper name"; then
	fail "check-scoped: the wrapper hit not allowed" "$out"
else
	passed=$((passed + 1))
fi
repo check-any
printf '%s\n' "./ma sync with mail_archive_users" > "$tmp/check-any/docs/a.md"
printf '*%sdocs/a.md%s*\n' "$tab" "$tab" > "$tmp/check-any.allow"
check check-any 0 ""

# keepia in a file's path (pklnx/archivum#168): its name or a directory's, in
# any case, binary files included, committed or untracked.
bp="keepia in a file name, the brand dropped in 1.11"
repo brandpath
echo "archivum" > "$tmp/brandpath/docs/keepia-notes.md"
check brandpath 1 "$bp: docs/keepia-notes.md:0:docs/keepia-notes.md"
repo brandpath-binary
mkdir -p "$tmp/brandpath-binary/docs/public"
printf '\211PNG\r\n\032\n\000\000' > "$tmp/brandpath-binary/docs/public/keepia-archive-favicon-32.png"
git -C "$tmp/brandpath-binary" add -A
git -C "$tmp/brandpath-binary" -c user.name=t -c user.email=t@example.invalid commit -q -m png
check brandpath-binary 1 "$bp: docs/public/keepia-archive-favicon-32.png:0:"
repo brandpath-directory
mkdir -p "$tmp/brandpath-directory/web/KeepIA"
echo "<svg/>" > "$tmp/brandpath-directory/web/KeepIA/mark.svg"
check brandpath-directory 1 "$bp: web/KeepIA/mark.svg:0:"
# An entry allows it; * does not, so a file name needs a reason of its own.
repo brandpath-allowed
mkdir -p "$tmp/brandpath-allowed/scripts/testdata/keepia-archive"
echo "x" > "$tmp/brandpath-allowed/scripts/testdata/keepia-archive/ka"
printf 'brandpath%sscripts/testdata/keepia-archive/%s*\n' "$tab" "$tab" > "$tmp/brandpath-allowed.allow"
check brandpath-allowed 0 ""
repo brandpath-star
echo "x" > "$tmp/brandpath-star/docs/keepia.md"
printf '*%sdocs/keepia.md%s*\n' "$tab" "$tab" > "$tmp/brandpath-star.allow"
check brandpath-star 1 "$bp: docs/keepia.md:0:"
# Ignored files and tracked files deleted in the working tree do not count.
repo brandpath-ignored
echo "dist/" > "$tmp/brandpath-ignored/.gitignore"
mkdir "$tmp/brandpath-ignored/dist"
echo "x" > "$tmp/brandpath-ignored/dist/keepia.js"
check brandpath-ignored 0 ""
repo brandpath-deleted
echo "x" > "$tmp/brandpath-deleted/docs/keepia-old.md"
git -C "$tmp/brandpath-deleted" add -A
git -C "$tmp/brandpath-deleted" -c user.name=t -c user.email=t@example.invalid commit -q -m old
rm "$tmp/brandpath-deleted/docs/keepia-old.md"
check brandpath-deleted 0 ""
# keepia in a file's content alone is no brandpath hit (the clean fixture
# holds keepia-archive.tar.gz), and an entry that allows nothing fails.
repo brandpath-stale
printf 'brandpath%sdocs/keepia-gone.md%s*\n' "$tab" "$tab" > "$tmp/brandpath-stale.allow"
check brandpath-stale 1 "allowlist entry allows nothing, remove it: brandpath${tab}docs/keepia-gone.md"

# An allowlist line with an unknown check or without the check column fails.
repo unknown-check
printf '%s\n' "./ma sync" > "$tmp/unknown-check/docs/a.md"
printf 'wrappers%sdocs/a.md%s*\n' "$tab" "$tab" > "$tmp/unknown-check.allow"
check unknown-check 1 "allowlist line with an unknown check: wrappers"
repo two-columns
printf 'docs/a.md%s*\n' "$tab" > "$tmp/two-columns.allow"
check two-columns 1 "allowlist line without two tabs: docs/a.md"

# This repository, with the script's own allowlist.
rc=0
out=$(sh "$script" "$here/.." 2>&1) || rc=$?
if [ "$rc" -eq 0 ]; then
	passed=$((passed + 1))
else
	fail "this repository" "exit $rc: $out"
fi

echo "old-names-test: $passed passed, $failed failed"
[ "$failed" -eq 0 ]
