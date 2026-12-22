#!/bin/sh
# Tests scripts/next-version.sh in a temporary git repository, with JSON
# fixtures for the GitHub API responses. No network.
#
# Usage: scripts/next-version-test.sh
#   NEXT_VERSION=path   test another copy of the script (for counter-proofs)
#   RELEASE_NOTES=path  the same for scripts/release-notes.sh
#   RELEASE_BUNDLE=path the same for scripts/release-bundle.sh (the copy finds
#                       docker-compose.yml, .env.example, ka, ma, LICENSE and
#                       NOTICE in the parent folder of its own folder)
set -eu

command -v jq > /dev/null || {
	echo "next-version-test: jq is required" >&2
	exit 1
}
command -v git > /dev/null || {
	echo "next-version-test: git is required" >&2
	exit 1
}

here=$(cd "$(dirname "$0")" && pwd)
script=${NEXT_VERSION:-$here/next-version.sh}
script=$(cd "$(dirname "$script")" && pwd)/$(basename "$script")
notes_script=${RELEASE_NOTES:-$here/release-notes.sh}
notes_script=$(cd "$(dirname "$notes_script")" && pwd)/$(basename "$notes_script")
bundle_script=${RELEASE_BUNDLE:-$here/release-bundle.sh}
bundle_script=$(cd "$(dirname "$bundle_script")" && pwd)/$(basename "$bundle_script")
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
tab=$(printf '\t')
failed=0 passed=0

# Only the settings below, not the user's git configuration.
GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
export GIT_CONFIG_GLOBAL GIT_CONFIG_NOSYSTEM

fail() {
	echo "FAIL $1: $2"
	failed=$((failed + 1))
}

# ok NAME WANT INPUT ARGS...: the script prints WANT, nothing on stderr (no
# warning) and exits 0.
ok() {
	name=$1 want=$2 input=$3
	shift 3
	if got=$(printf '%s' "$input" | sh "$script" "$@" 2> "$tmp/err"); then
		if [ "$got" != "$want" ]; then
			fail "$name" "got '$got', want '$want'"
		elif [ -s "$tmp/err" ]; then
			fail "$name" "unexpected stderr: $(cat "$tmp/err")"
		else
			passed=$((passed + 1))
		fi
	else
		fail "$name" "exit $?, want '$want': $(cat "$tmp/err")"
	fi
}

# warns NAME WANT TEXT INPUT ARGS...: the script prints WANT, exits 0 and
# writes a warning that contains TEXT on stderr.
warns() {
	name=$1 want=$2 text=$3 input=$4
	shift 4
	if got=$(printf '%s' "$input" | sh "$script" "$@" 2> "$tmp/err"); then
		if [ "$got" != "$want" ]; then
			fail "$name" "got '$got', want '$want'"
		elif ! grep -q 'warning:' "$tmp/err" || ! grep -qF -- "$text" "$tmp/err"; then
			fail "$name" "stderr '$(cat "$tmp/err")' lacks a warning with '$text'"
		else
			passed=$((passed + 1))
		fi
	else
		fail "$name" "exit $?, want '$want': $(cat "$tmp/err")"
	fi
}

# bad NAME TEXT INPUT ARGS...: the script exits 2 with TEXT in its message
# and prints nothing on stdout.
bad() {
	name=$1 text=$2 input=$3
	shift 3
	set +e
	got=$(printf '%s' "$input" | sh "$script" "$@" 2> "$tmp/err")
	code=$?
	set -e
	if [ "$code" -ne 2 ]; then
		fail "$name" "exit $code, want 2 (stdout '$got')"
	elif [ -n "$got" ]; then
		fail "$name" "printed '$got' on failure"
	elif ! grep -qF -- "$text" "$tmp/err"; then
		fail "$name" "message '$(cat "$tmp/err")' lacks '$text'"
	else
		passed=$((passed + 1))
	fi
}

# contains NAME TEXT OUTPUT / lacks NAME TEXT OUTPUT
contains() {
	case $3 in
	*"$2"*) passed=$((passed + 1)) ;;
	*) fail "$1" "'$2' missing in: $3" ;;
	esac
}
lacks() {
	case $3 in
	*"$2"*) fail "$1" "'$2' found in: $3" ;;
	*) passed=$((passed + 1)) ;;
	esac
}

# row NUMBER TITLE LABEL...: a line as `pr` prints it.
row() {
	r="$1$tab$2"
	shift 2
	for l in "$@"; do
		r="$r$tab$l"
	done
	printf '%s\n' "$r"
}

# --- last and base, in a temporary repository ---------------------------

repo=$tmp/repo
git init -q "$repo"
cd "$repo"
git -c user.name=test -c user.email=test@example.com -c commit.gpgsign=false \
	commit -q --allow-empty -m tags

ok "last: no tags" "" "" last
ok "base: no tags" "" "" base

git tag v26.9-1
git tag v26.09-7
git tag v26.10-2
git tag v26.10-11
git tag v26.10-rc
git tag v1.0.0-rc1
git tag v01.0.0
git tag v1.0.0.0
git tag xv2.0.0
ok "last: only old and malformed tags" "" "" last
ok "base: highest vYY.MM-N, numeric N" "v26.10-11" "" base

git tag v1.0.0
ok "last: v1.0.0" "1.0.0" "" last
ok "base: after v1.0.0" "v1.0.0" "" base

git tag v1.2.3
git tag v1.9.0
git tag v1.10.0
ok "last: numeric, not lexical" "1.10.0" "" last
ok "base: highest semver tag" "v1.10.0" "" base

# Only the first old tag: the case of a product with a single vYY.MM-N
# release.
repo1=$tmp/repo1
git init -q "$repo1"
cd "$repo1"
git -c user.name=test -c user.email=test@example.com -c commit.gpgsign=false \
	commit -q --allow-empty -m tags
git tag v26.10-1
ok "last: only v26.10-1" "" "" last
ok "base: only v26.10-1" "v26.10-1" "" base

# Semver tags on a side branch, as 1.6.1 and 1.6.2 came from release/1.6.x
# while main went on from v1.6.0 (#585, #592). release.yml lists the
# release range with git rev-list --first-parent BASE..HEAD on main: it must
# hold exactly main's commits since v1.6.0, none of the side branch.
repo2=$tmp/repo2
git init -q -b main "$repo2"
cd "$repo2"
c() {
	git -c user.name=test -c user.email=test@example.com -c commit.gpgsign=false \
		commit -q --allow-empty -m "$1"
}
c v160
git tag v1.6.0
git switch -q -c release/1.6.x
c v161
git tag v1.6.1
c v162
git tag v1.6.2
git switch -q main
c main1
c main2
ok "last: highest tag on a side branch" "1.6.2" "" last
ok "base: highest tag on a side branch" "v1.6.2" "" base
want=$(git rev-list --first-parent v1.6.0..main)
got=$(git rev-list --first-parent "$(sh "$script" base)..main")
if [ "$got" = "$want" ] && [ "$(printf '%s\n' "$got" | wc -l)" -eq 2 ]; then
	passed=$((passed + 1))
else
	fail "range from a side-branch tag" "want main's 2 commits since v1.6.0, got: $got"
fi
# Then 1.6.3 from main again: the range starts there.
git tag v1.6.3
c main3
ok "last: back on main" "1.6.3" "" last
ok "base: back on main" "v1.6.3" "" base
if [ "$(git rev-list --first-parent "$(sh "$script" base)..main" | wc -l)" -eq 1 ]; then
	passed=$((passed + 1))
else
	fail "range after v1.6.3" "want 1 commit"
fi

# .github/previous-release, in a repository that starts again with one
# commit and no tags (the public repository with a fresh history, #672):
# `last` takes the version from the file, `base` stays empty (v1.7.1 does
# not exist there), and the first release needs a version input above it.
nl='
'
repo3=$tmp/repo3
git init -q -b main "$repo3"
cd "$repo3"
mkdir .github
printf '1.7.1\n' > .github/previous-release
git add .github/previous-release
c initial
initial=$(git rev-parse HEAD)
ok "previous-release: last" "1.7.1" "" last
ok "previous-release: base" "" "" base
mkdir -p sub/dir
cd sub/dir
ok "previous-release: last from a subdirectory" "1.7.1" "" last
cd "$repo3"
# The range as release.yml lists it: the whole history, the initial commit,
# which has no pull request.
base=$(sh "$script" base)
if [ "$(git rev-list --first-parent "${base:+$base..}HEAD")" = "$initial" ]; then
	passed=$((passed + 1))
else
	fail "previous-release: range" "want only the initial commit"
fi
line=$(printf '[]' | sh "$script" pr "$initial")
ok "previous-release: next with the version input" 1.7.2 "$line$nl" next 1.7.1 1.7.2
ok "previous-release: next with a higher version input" 1.8.0 "$line$nl" next 1.7.1 1.8.0
bad "previous-release: next without the version input" "set the version input" "$line$nl" next 1.7.1 ""
bad "previous-release: next with 1.7.0" "not greater than the last version 1.7.1" "$line$nl" next 1.7.1 1.7.0
bad "previous-release: next with 1.7.1" "not greater than the last version 1.7.1" "$line$nl" next 1.7.1 1.7.1
# Without its newline the file is still one line.
printf '1.7.1' > .github/previous-release
ok "previous-release: no newline" "1.7.1" "" last
# Invalid content fails; base does not read the file.
for content in v1.7.1 1.7 1.7.1-rc1 01.7.1 ' 1.7.1' 'latest'; do
	printf '%s\n' "$content" > .github/previous-release
	bad "previous-release: '$content' fails" "is not X.Y.Z" "" last
done
: > .github/previous-release
bad "previous-release: empty fails" "is not X.Y.Z" "" last
printf '\n' > .github/previous-release
bad "previous-release: empty line fails" "is not X.Y.Z" "" last
printf '1.7.1\r\n' > .github/previous-release
bad "previous-release: CRLF fails" "is not X.Y.Z" "" last
printf '1.7.1\n1.7.2\n' > .github/previous-release
bad "previous-release: two lines fail" "more than one line" "" last
ok "previous-release: base ignores an invalid file" "" "" base
rm .github/previous-release
mkdir .github/previous-release
bad "previous-release: a directory fails" "is not a file" "" last
rmdir .github/previous-release
ok "previous-release: no file, no tags" "" "" last
# Once a vX.Y.Z tag exists, the file has no effect, whatever it holds.
printf 'v1.7.1\n' > .github/previous-release
git tag v1.7.1
ok "previous-release: tag v1.7.1, invalid file ignored" "1.7.1" "" last
ok "previous-release: base from the tag v1.7.1" "v1.7.1" "" base
git tag -d v1.7.1 > /dev/null
printf '1.7.1\n' > .github/previous-release
git tag v1.7.0
ok "previous-release: a lower tag wins over the file" "1.7.0" "" last
ok "previous-release: base from the lower tag" "v1.7.0" "" base
git tag -d v1.7.0 > /dev/null
git tag v26.10-11
ok "previous-release: old tags only, last from the file" "1.7.1" "" last
ok "previous-release: old tags only, base the old tag" "v26.10-11" "" base
git tag -d v26.10-11 > /dev/null

cd "$tmp"

# --- pr, with API response fixtures ---------------------------------------

sha=0123456789abcdef0123456789abcdef01234567
other=fedcba9876543210fedcba9876543210fedcba98

# pull SHA NUMBER MERGED BASE LABELS-JSON [TITLE]: one pull request object.
pull() {
	jq -n --arg sha "$1" --argjson n "$2" --argjson merged "$3" --arg base "$4" \
		--argjson labels "$5" --arg title "${6:-Title $2}" \
		'{number: $n, title: $title, merged_at: $merged, merge_commit_sha: $sha,
		  base: {ref: $base}, labels: [$labels[] | {name: .}]}'
}
merged='"2026-10-23T12:00:00Z"'

ok "pr: merged into main" "$(row 212 "Title 212" docs bug)" \
	"[$(pull $sha 212 "$merged" main '["docs","bug"]')]" pr $sha
ok "pr: no labels" "$(row 7 "Title 7")" \
	"[$(pull $sha 7 "$merged" main '[]')]" pr $sha
ok "pr: not merged" "-$tab$sha$tab" \
	"[$(pull $sha 5 null main '["feature"]')]" pr $sha
ok "pr: base not main" "-$tab$sha$tab" \
	"[$(pull $sha 5 "$merged" release '["feature"]')]" pr $sha
ok "pr: other merge_commit_sha" "-$tab$sha$tab" \
	"[$(pull $other 5 "$merged" main '["feature"]')]" pr $sha
ok "pr: two PRs, one matches" "$(row 9 "Title 9" bug)" \
	"[$(pull $other 8 "$merged" main '["breaking"]'),$(pull $sha 9 "$merged" main '["bug"]')]" pr $sha
ok "pr: empty array" "-$tab$sha$tab" "[]" pr $sha
ok "pr: label with a space" "$(row 3 "Title 3" "good first issue" feature)" \
	"[$(pull $sha 3 "$merged" main '["good first issue","feature"]')]" pr $sha
ok "pr: title with tab, newline and |" "$(row 4 "a b | c d" bug)" \
	"[$(pull $sha 4 "$merged" main '["bug"]' "a${tab}b | c
d")]" pr $sha
bad "pr: empty input" "no API response" "" pr $sha
bad "pr: blank input" "no API response" "
" pr $sha
bad "pr: API error object" "not a JSON array" '{"message":"Not Found"}' pr $sha
bad "pr: invalid JSON" "not a JSON array" '[{"number":' pr $sha
bad "pr: no SHA" "usage" "[]" pr

# --- next -----------------------------------------------------------------

bug=$(row 10 "Fix" bug)
docs=$(row 11 "Docs" docs)
none=$(row 12 "Unlabelled")
feature=$(row 13 "Feature" feature)
breaking=$(row 14 "Breaking" breaking)
migration=$(row 15 "Schema" db-migration)
featured=$(row 16 "Featured" featured)
nonbreaking=$(row 17 "Non-breaking" non-breaking)
spaced=$(row 18 "Spaced" "breaking change")
nopr="-$tab$sha$tab"
nopr2="-$tab$other$tab"
nl='
'

ok "next: bug gives patch" 1.2.4 "$bug$nl" next 1.2.3
ok "next: docs gives patch" 1.2.4 "$docs$nl" next 1.2.3
ok "next: unlabelled gives patch" 1.2.4 "$none$nl" next 1.2.3
ok "next: bug and docs give patch" 1.2.4 "$bug$nl$docs$nl" next 1.2.3
ok "next: feature and bug give minor" 1.3.0 "$feature$nl$bug$nl" next 1.2.3
ok "next: bug and feature give minor" 1.3.0 "$bug$nl$feature$nl" next 1.2.3
ok "next: breaking and feature give major" 2.0.0 "$breaking$nl$feature$nl" next 1.2.3
ok "next: feature and breaking give major" 2.0.0 "$feature$nl$breaking$nl" next 1.2.3
ok "next: featured is not feature" 1.2.4 "$featured$nl" next 1.2.3
ok "next: non-breaking is not breaking" 1.2.4 "$nonbreaking$nl" next 1.2.3
ok "next: 'breaking change' is not breaking" 1.2.4 "$spaced$nl" next 1.2.3
ok "next: db-migration alone gives minor" 1.3.0 "$migration$nl" next 1.2.3
ok "next: bug and db-migration give minor" 1.3.0 "$bug$nl$migration$nl" next 1.2.3
ok "next: db-migration and breaking give major" 2.0.0 "$migration$nl$breaking$nl" next 1.2.3
ok "next: input without trailing newline" 1.3.0 "$bug$nl$feature" next 1.2.3
ok "next: minor resets patch" 1.10.0 "$feature$nl" next 1.9.7
ok "next: major resets minor and patch" 2.0.0 "$breaking$nl" next 1.9.7
ok "next: empty override means none" 1.2.4 "$bug$nl" next 1.2.3 ""
ok "next: empty override means none (minor)" 1.3.0 "$migration$nl" next 1.2.3 ""
bad "next: empty stdin" "nothing merged" "" next 1.2.3
bad "next: blank lines only" "nothing merged" "$nl$nl" next 1.2.3
bad "next: commit without PR" "$sha" "$bug$nl$nopr$nl" next 1.2.3
bad "next: commit without PR asks for the version input" "version input" "$nopr$nl" next 1.2.3
bad "next: two commits without PR name both" "$other" "$nopr$nl$nopr2$nl" next 1.2.3
bad "next: commit without PR, empty override" "$sha" "$nopr$nl" next 1.2.3 ""
bad "next: malformed line" "not a pull request line" "abc${tab}x$nl" next 1.2.3
bad "next: malformed last" "last version" "$bug$nl" next v1.2.3
bad "next: no arguments" "usage" "$bug$nl" next

# First semver release: 1.0.0 whatever the labels.
ok "first: breaking gives 1.0.0" 1.0.0 "$breaking$nl" next ""
ok "first: feature gives 1.0.0" 1.0.0 "$feature$nl" next ""
ok "first: bug gives 1.0.0" 1.0.0 "$bug$nl" next ""
ok "first: no labels give 1.0.0" 1.0.0 "$none$nl" next ""
ok "first: empty override means none" 1.0.0 "$bug$nl" next "" ""
bad "first: empty stdin" "nothing merged" "" next ""
bad "first: empty stdin with override 1.0.0" "nothing merged" "" next "" 1.0.0
bad "first: commit without PR" "$sha" "$nopr$nl" next ""
ok "first: commit without PR with override 1.0.0" 1.0.0 "$nopr$nl" next "" 1.0.0
ok "first: override equal to 1.0.0" 1.0.0 "$bug$nl" next "" 1.0.0

# Override.
bad "override: equal" "not greater" "$bug$nl" next 1.2.3 1.2.3
bad "override: lower" "not greater" "$bug$nl" next 1.2.3 1.1.9
bad "override: lower major" "not greater" "$bug$nl" next 1.2.3 0.9.9
ok "override: numeric patch compare" 1.2.10 "$bug$nl" next 1.2.9 1.2.10
ok "override: numeric minor compare" 1.10.0 "$bug$nl" next 1.9.0 1.10.0
ok "override: numeric major compare" 10.0.0 "$bug$nl" next 9.0.0 10.0.0
warns "override: below the proposal warns" 1.2.4 "lower than the proposal 1.3.0" "$feature$nl" next 1.2.3 1.2.4
warns "override: below a major proposal warns" 1.3.0 "lower than the proposal 2.0.0" "$breaking$nl" next 1.2.3 1.3.0
warns "override: below the proposal, numeric" 1.9.1 "lower than the proposal 1.10.0" "$feature$nl" next 1.9.0 1.9.1
ok "override: equal to the proposal" 1.3.0 "$feature$nl" next 1.2.3 1.3.0
ok "override: above the proposal" 3.0.0 "$bug$nl" next 1.2.3 3.0.0
ok "override: commit without PR, no proposal" 1.2.4 "$feature$nl$nopr$nl" next 1.2.3 1.2.4
bad "override: with v" "not X.Y.Z" "$bug$nl" next 1.2.3 v1.2.4
bad "override: two fields" "not X.Y.Z" "$bug$nl" next 1.2.3 1.2
bad "override: suffix" "not X.Y.Z" "$bug$nl" next 1.2.3 1.2.4-rc1
bad "override: leading zero" "not X.Y.Z" "$bug$nl" next 1.2.3 01.2.4
bad "override: newline" "not X.Y.Z" "$bug$nl" next 1.2.3 "1.2.4${nl}x"
bad "override: empty stdin" "nothing merged" "" next 1.2.3 1.2.4
ok "override: commit without PR" 1.2.4 "$nopr$nl" next 1.2.3 1.2.4
ok "override: commit without PR among PRs" 1.3.0 "$bug$nl$nopr$nl" next 1.2.3 1.3.0
bad "override: first release 0.9.0" "at least 1.0.0" "$bug$nl" next "" 0.9.0
bad "override: first release 0.100.0" "at least 1.0.0" "$bug$nl" next "" 0.100.0
ok "override: first release 2.0.0" 2.0.0 "$bug$nl" next "" 2.0.0

# --- summary --------------------------------------------------------------

summary() {
	printf '%s\n' "$1" | sh "$script" summary
}
s=$(summary "$migration")
contains "summary: db-migration row is minor" "| #15 | Schema | \`db-migration\` | minor, no kind label |" "$s"
lacks "summary: db-migration row never says patch" "patch" "$s"
s=$(summary "$none")
contains "summary: unlabelled row" "| #12 | Unlabelled |  | patch, no kind label |" "$s"
s=$(summary "$(row 20 "Security fix" security)")
contains "summary: security is a kind label" "| #20 | Security fix | \`security\` | patch |" "$s"
s=$(summary "$(row 21 "Both" bug db-migration)")
contains "summary: bug and db-migration" "| #21 | Both | \`bug\`, \`db-migration\` | minor |" "$s"
s=$(summary "$breaking")
contains "summary: breaking" "| #14 | Breaking | \`breaking\` | major |" "$s"
s=$(summary "$feature")
contains "summary: feature" "| #13 | Feature | \`feature\` | minor |" "$s"
s=$(summary "$featured")
contains "summary: featured" "| #16 | Featured | \`featured\` | patch, no kind label |" "$s"
s=$(summary "$nopr")
contains "summary: commit without PR" "| - | $sha | | commit without pull request: set \`version\` |" "$s"
s=$(summary "$(row 22 "a | b" bug)")
contains "summary: | escaped" "| #22 | a \\| b | \`bug\` | patch |" "$s"
s=$(summary "$(row 23 "Spaced" "good first issue" chore)")
contains "summary: label with a space" "| #23 | Spaced | \`good first issue\`, \`chore\` | patch |" "$s"
s=$(summary "")
contains "summary: header" "| PR | Title | Labels | Effect |" "$s"

# --- release-bundle.sh ----------------------------------------------------

for v in 26.10-11 1.0 v1.0.0 01.0.0; do
	if out=$(sh "$bundle_script" "$v" "$tmp/dist" 2>&1); then
		fail "release-bundle: rejects $v" "accepted: $out"
	else
		contains "release-bundle: rejects $v" "not a release version" "$out"
	fi
done
# A newline in the version is a separate case: the list above splits on
# whitespace. Exit 2 and the message, not just any failure: without the
# script's `case`, sed fails with exit 1 on the newline.
nl_version="1.0.0${nl}x"
rc=0
out=$(sh "$bundle_script" "$nl_version" "$tmp/dist" 2>&1) || rc=$?
if [ "$rc" -eq 2 ]; then
	contains "release-bundle: rejects a newline in the version" "not a release version" "$out"
else
	fail "release-bundle: rejects a newline in the version" "exit $rc, want 2: $out"
fi
if out=$(sh "$bundle_script" 99.0.0 "$tmp/dist" 2>&1); then
	passed=$((passed + 1))
	readme=$(tar -xzOf "$tmp/dist/archivum.tar.gz" archivum/README.txt)
	contains "release-bundle: README names the product and the version" "archivum 99.0.0" "$readme"
	contains "release-bundle: README names the docs in the repository" "Docs:    https://github.com/pklnx/archivum/tree/main/docs" "$readme"
	contains "release-bundle: README says the image is public" "The image is public: no login to ghcr.io is needed." "$readme"
	lacks "release-bundle: README does not log in to ghcr.io" "docker login" "$readme"
	lacks "release-bundle: README does not call the image private" "image is private" "$readme"
	lacks "release-bundle: README does not call the repository private" "repository is private" "$readme"
	contains "release-bundle: README downloads the bundle without an account" "  curl -fsSLO https://github.com/pklnx/archivum/releases/latest/download/archivum.tar.gz" "$readme"
	contains "release-bundle: README downloads SHA256SUMS without an account" "  curl -fsSLO https://github.com/pklnx/archivum/releases/latest/download/SHA256SUMS" "$readme"
	contains "release-bundle: README downloads with gh" "  gh release download --repo pklnx/archivum --pattern archivum.tar.gz --pattern SHA256SUMS --clobber" "$readme"
	contains "release-bundle: README extracts in the installation directory" \
		"  sha256sum -c --ignore-missing SHA256SUMS && tar -xzf archivum.tar.gz --strip-components=1" "$readme"
	contains "release-bundle: README starts with ./archivum" "  ./archivum migrate " "$readme"
	lacks "release-bundle: README has no docs site" "github.io" "$readme"
	contains "release-bundle: default image" "\${ARCHIVUM_IMAGE:-\${KEEPIA_ARCHIVE_IMAGE:-\${MAIL_ARCHIVE_IMAGE:-ghcr.io/pklnx/archivum:99.0.0}}}" \
		"$(tar -xzOf "$tmp/dist/archivum.tar.gz" archivum/docker-compose.yml)"
	# All three bundles, the same files apart from the top directory, and
	# one SHA256SUMS that covers them.
	for name in archivum keepia-archive mail-archive; do
		mkdir -p "$tmp/unpacked/$name"
		if tar -C "$tmp/unpacked/$name" -xzf "$tmp/dist/$name.tar.gz" 2>/dev/null &&
			[ "$(ls -A "$tmp/unpacked/$name")" = "$name" ]; then
			passed=$((passed + 1))
		else
			fail "release-bundle: $name.tar.gz holds $name/" "$(ls -A "$tmp/unpacked/$name" 2>&1)"
		fi
	done
	for name in keepia-archive mail-archive; do
		if diff -r "$tmp/unpacked/archivum/archivum" "$tmp/unpacked/$name/$name" > "$tmp/bundle.diff" 2>&1; then
			passed=$((passed + 1))
		else
			fail "release-bundle: $name.tar.gz holds the files of archivum.tar.gz" "$(cat "$tmp/bundle.diff")"
		fi
	done
	for f in archivum ka ma; do
		if [ -x "$tmp/unpacked/archivum/archivum/$f" ]; then
			passed=$((passed + 1))
		else
			fail "release-bundle: $f is in the bundle and executable" "$(ls -l "$tmp/unpacked/archivum/archivum" 2>&1)"
		fi
	done
	# The licence and the notice travel with every bundle, unchanged from the
	# repository the bundle script builds from.
	bundle_repo=$(dirname "$(dirname "$bundle_script")")
	for f in LICENSE NOTICE; do
		if [ -f "$bundle_repo/$f" ] && cmp -s "$bundle_repo/$f" "$tmp/unpacked/archivum/archivum/$f" &&
			cmp -s "$bundle_repo/$f" "$tmp/unpacked/keepia-archive/keepia-archive/$f" &&
			cmp -s "$bundle_repo/$f" "$tmp/unpacked/mail-archive/mail-archive/$f"; then
			passed=$((passed + 1))
		else
			fail "release-bundle: $f is in every bundle, unchanged" "$(ls -l "$tmp/unpacked/archivum/archivum" 2>&1)"
		fi
	done
	sums=$(cut -d' ' -f3 "$tmp/dist/SHA256SUMS" | tr '\n' ' ')
	if [ "$sums" = "archivum.tar.gz keepia-archive.tar.gz mail-archive.tar.gz " ] && (cd "$tmp/dist" && sha256sum -c --quiet SHA256SUMS); then
		passed=$((passed + 1))
	else
		fail "release-bundle: SHA256SUMS covers every bundle" "$(cat "$tmp/dist/SHA256SUMS")"
	fi
else
	fail "release-bundle: accepts 99.0.0" "$out"
fi

# --- release-notes.sh -----------------------------------------------------

ops=https://github.com/pklnx/archivum/blob/main/docs/guide/operations.md
move="**First release from the public repository.**"
if out=$(sh "$notes_script" 1.7.3 ghcr.io/pklnx/archivum 1.7.2 v1.7.2 2>&1); then
	contains "release-notes: later, image line" \
		"\`ghcr.io/pklnx/archivum:1.7.3\` (linux/amd64, linux/arm64), also tagged \`1.7\`, \`1\` and \`latest\`." "$out"
	lacks "release-notes: later, no move paragraph" "$move" "$out"
	lacks "release-notes: later, no licence paragraph" "PolyForm" "$out"
	lacks "release-notes: later, no 1.7.0 head" "is now keepia Archive" "$out"
	lacks "release-notes: later, no first-semver paragraph" "26.10" "$out"
	contains "release-notes: later, upgrade paragraph" "./archivum migrate" "$out"
	contains "release-notes: upgrade from keepia Archive" "An installation of 1.10 or older (keepia Archive) reads [Upgrading from keepia Archive]($ops#upgrading-from-keepia-archive) first; among other things, the image is now \`ghcr.io/pklnx/archivum\`, which needs no login to ghcr.io." "$out"
	contains "release-notes: getting started in the repository" "(https://github.com/pklnx/archivum/blob/main/docs/guide/getting-started.md)" "$out"
	contains "release-notes: upgrades in the repository" "($ops#upgrades)" "$out"
	contains "release-notes: new installation starts with the download" "**New installation:** download the bundle without an account" "$out"
	lacks "release-notes: no login to ghcr.io" "docker login" "$out"
	lacks "release-notes: the image is not called private" "image is private" "$out"
	lacks "release-notes: the repository is not called private" "repository and the image are private" "$out"
	lacks "release-notes: no login to GitHub needed" "log in once with \`gh auth login\`" "$out"
	contains "release-notes: new installation downloads without an account" "\`curl -fsSL --remote-name-all https://github.com/pklnx/archivum/releases/download/v1.7.3/archivum.tar.gz https://github.com/pklnx/archivum/releases/download/v1.7.3/SHA256SUMS\`" "$out"
	contains "release-notes: new installation downloads with gh" "\`gh release download v1.7.3 --repo pklnx/archivum --pattern archivum.tar.gz --pattern SHA256SUMS\`" "$out"
	contains "release-notes: one SHA256SUMS for all bundles" "\`sha256sum -c --ignore-missing SHA256SUMS\` (it also lists \`keepia-archive.tar.gz\` and \`mail-archive.tar.gz\`, the same bundle under its old names)" "$out"
	contains "release-notes: upgrade in the installation directory" "in your installation directory download the bundle as above (\`gh release download\` with \`--clobber\`)" "$out"
	contains "release-notes: upgrade strips the top directory" "\`tar -xzf archivum.tar.gz --strip-components=1\`" "$out"
	lacks "release-notes: later, no docs site" "github.io" "$out"
	lacks "release-notes: the download names its version" "releases/latest/download" "$out"
	contains "release-notes: upgrade without a login" "**Upgrade:** back up, then in your installation directory" "$out"
	lacks "release-notes: upgrade does not log in" "log in to ghcr.io" "$out"
else
	fail "release-notes: later release" "$out"
fi
# The first release from the public repository: no vX.Y.Z tag, so BASE is
# empty and LAST comes from .github/previous-release.
if out=$(sh "$notes_script" 1.7.2 ghcr.io/keepia/archive 1.7.1 "" 2>&1); then
	contains "release-notes: first from the public repository, the paragraph" "$move" "$out"
	contains "release-notes: first from the public repository, fresh history" "moved to a new public repository with a fresh history, so the releases up to and including 1.7.1 are not on this releases page" "$out"
	contains "release-notes: first from the public repository, older images" "their images stay on ghcr.io (\`ghcr.io/keepia/archive\` 1.7.0 and 1.7.1, \`ghcr.io/pklnx/mail-archive\` up to 1.6.3)" "$out"
	contains "release-notes: first from the public repository, the licence" "From this version on, keepia Archive is licensed under the PolyForm Strict License 1.0.0 (see \`LICENSE\` and \`NOTICE\`, also in the bundle)." "$out"
	contains "release-notes: first from the public repository, MIT up to 1.7.1" "Versions up to and including 1.7.1 were released under the MIT License, and whoever received them under it keeps those rights." "$out"
	contains "release-notes: first from the public repository, the image" "An upgrade as above needs no other change: the image is still \`ghcr.io/keepia/archive\`." "$out"
	lacks "release-notes: first from the public repository, no login" "still private" "$out"
	contains "release-notes: first from the public repository, the usual head" "**New installation:** download the bundle" "$out"
	lacks "release-notes: first from the public repository, no 1.7.0 head" "is now keepia Archive" "$out"
	lacks "release-notes: first from the public repository, no first-semver paragraph" "26.10" "$out"
	lacks "release-notes: first from the public repository, no docs site" "github.io" "$out"
else
	fail "release-notes: first from the public repository" "$out"
fi
# Only a vX.Y.Z tag counts as a base that was released from.
for b in v26.10-11 v1.7.2-rc1 v1.7 "v1.7.2${nl}x"; do
	if out=$(sh "$notes_script" 1.7.2 ghcr.io/keepia/archive 1.7.1 "$b" 2>&1); then
		contains "release-notes: base '$b' is no vX.Y.Z tag" "$move" "$out"
	else
		fail "release-notes: base '$b'" "$out"
	fi
done
# No vX.Y.Z tag and no last version: no .github/previous-release.
rc=0
out=$(sh "$notes_script" 1.0.0 ghcr.io/keepia/archive "" "" 2>&1) || rc=$?
if [ "$rc" -eq 2 ]; then
	contains "release-notes: no tag and no last version" ".github/previous-release" "$out"
else
	fail "release-notes: no tag and no last version" "exit $rc, want 2: $out"
fi
# The blocks for 1.7.0 and for the first semver release are gone.
if out=$(sh "$notes_script" 1.7.0 ghcr.io/keepia/archive 1.6.3 v1.6.3 2>&1); then
	lacks "release-notes: 1.7.0 has no 1.7.0 head" "is now keepia Archive" "$out"
	lacks "release-notes: 1.7.0 has no move paragraph" "$move" "$out"
else
	fail "release-notes: 1.7.0" "$out"
fi
if out=$(sh "$notes_script" 1.0.0 ghcr.io/keepia/archive "" v0.9.0 2>&1); then
	lacks "release-notes: empty LAST has no first-semver paragraph" "First release with semantic versioning" "$out"
	lacks "release-notes: empty LAST has no updater paragraph" "26.10" "$out"
else
	fail "release-notes: empty LAST" "$out"
fi
if out=$(sh "$notes_script" 1.0.0 ghcr.io/keepia/archive 1.0.0 2>&1); then
	fail "release-notes: three arguments" "accepted: $out"
else
	contains "release-notes: three arguments" "usage" "$out"
fi

echo "next-version-test: $passed passed, $failed failed"
[ "$failed" -eq 0 ]
