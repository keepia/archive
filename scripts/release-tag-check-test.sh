#!/bin/sh
# Tests the release workflow's step "Tag and release do not exist yet" and
# scripts/release-tag-check.sh (#662). The step's run block is taken from
# .github/workflows/release.yml and run with bash, as the runner runs it,
# against a fake gh and a fake git on PATH. The fake git fails as git does
# without credentials when it cannot reach the repository; the step must
# not call it.
# The fake gh answers `gh api` from canned pages: the first page always,
# the others only with --paginate, each through jq with the --jq filter
# (gh prints strings raw, as jq -r does); an API error comes as gh gives
# it: the body on stdout, "gh: ... (HTTP 404)" on stderr, exit 1. `gh
# release view` answers "release not found" unless the case says
# otherwise. Also checks that no step of release.yml and no script it calls
# runs a git command that talks to the remote. No network, no token.
#
# Usage: scripts/release-tag-check-test.sh   (needs bash and jq)
set -eu

here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/.." && pwd)
workflow=$repo/.github/workflows/release.yml
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
failed=0 passed=0

fail() {
	echo "FAIL $1: $2"
	failed=$((failed + 1))
}
ok() {
	passed=$((passed + 1))
}

if ! command -v jq > /dev/null || ! command -v bash > /dev/null; then
	echo "release-tag-check-test: needs bash and jq" >&2
	exit 1
fi

mkdir "$tmp/bin" "$tmp/pages"
cat > "$tmp/bin/gh" << 'EOF'
#!/bin/sh
printf 'gh %s\n' "$*" >> "$FAKE_LOG"
if [ "$1" = api ]; then
	jqf= prev= paginate=no
	for a in "$@"; do
		if [ "$prev" = --jq ]; then jqf=$a; fi
		if [ "$a" = --paginate ]; then paginate=yes; fi
		prev=$a
	done
	if [ "$FAKE_API_RC" != 0 ]; then
		cat "$FAKE_DIR/page1"
		echo "gh: Not Found (HTTP 404)" >&2
		exit "$FAKE_API_RC"
	fi
	for page in "$FAKE_DIR"/page*; do
		if [ "$page" != "$FAKE_DIR/page1" ] && [ "$paginate" != yes ]; then break; fi
		if [ -z "$jqf" ]; then cat "$page"; else jq -r "$jqf" "$page" || exit 1; fi
	done
	exit 0
fi
if [ "$1 $2" = "release view" ]; then
	case $FAKE_RELEASE in
	exists) echo '{"tagName":"'"$3"'"}'; exit 0 ;;
	error) echo "HTTP 502: Bad Gateway (https://api.github.com/graphql)" >&2; exit 1 ;;
	esac
	echo "release not found" >&2
	exit 1
fi
echo "unexpected gh call: $*" >&2
exit 98
EOF
cat > "$tmp/bin/git" << 'EOF'
#!/bin/sh
printf 'git %s\n' "$*" >> "$FAKE_LOG"
echo "fatal: could not read Username for 'https://github.com': No such device or address" >&2
exit 128
EOF
chmod +x "$tmp/bin/gh" "$tmp/bin/git"

# The step's run block: the lines after `run: |`, without the indentation.
awk '
	$0 == "      - name: Tag and release do not exist yet" { step = 1; next }
	step && !run && /^      - / { exit }
	step && !run && $0 == "        run: |" { run = 1; next }
	run && $0 != "" && substr($0, 1, 10) != "          " { exit }
	run { print substr($0, 11) }
' "$workflow" > "$tmp/step.sh"
if [ -s "$tmp/step.sh" ]; then ok; else fail "step found" "no run block of 'Tag and release do not exist yet' in $workflow"; fi
if grep -qxF 'if ! out=$(scripts/release-tag-check.sh "$GITHUB_REPOSITORY" "$VERSION" 2>&1); then' "$tmp/step.sh"; then
	ok
else
	fail "step calls the script" "$(cat "$tmp/step.sh")"
fi

# ref REF: one entry of a matching-refs answer.
ref() {
	printf '{"ref":"%s","node_id":"REF_x","url":"https://api.github.com/repos/keepia/archive/git/%s","object":{"sha":"9055365","type":"commit","url":"https://api.github.com/x"}}' "$1" "$1"
}
# pages PAGE...: the fake gh's answer, one argument per page.
pages() {
	rm -f "$tmp/pages"/page*
	n=0
	for p in "$@"; do
		n=$((n + 1))
		printf '%s\n' "$p" > "$tmp/pages/page$n"
	done
}

# step [API_RC [RELEASE]]: runs the step for VERSION 1.7.0; sets rc, out, log.
step() {
	: > "$tmp/log"
	rc=0
	out=$(cd "$repo" && FAKE_LOG="$tmp/log" FAKE_DIR="$tmp/pages" FAKE_API_RC=${1:-0} FAKE_RELEASE=${2:-absent} \
		GH_TOKEN=fake VERSION=1.7.0 GITHUB_REPOSITORY=keepia/archive PATH="$tmp/bin:$PATH" \
		bash --noprofile --norc -e -o pipefail "$tmp/step.sh" 2>&1) || rc=$?
	log=$(cat "$tmp/log")
}
# expect NAME RC MESSAGE: the last run exited RC; its output holds MESSAGE,
# or with an empty MESSAGE no ::error:: at all.
expect() {
	if [ "$rc" -ne "$2" ]; then
		fail "$1" "exit $rc, want $2: $out"
	elif [ -z "$3" ] && printf '%s\n' "$out" | grep -qF '::error::'; then
		fail "$1" "unexpected error: $out"
	elif [ -n "$3" ] && ! printf '%s\n' "$out" | grep -qF -- "$3"; then
		fail "$1" "output lacks '$3': $out"
	else
		ok
	fi
}
# calls NAME CALL...: the fakes were called exactly so, in this order.
calls() {
	name=$1
	shift
	want=$(printf '%s\n' "$@")
	if [ "$log" = "$want" ]; then ok; else fail "$name" "calls: $log; want: $want"; fi
}
api="gh api --paginate repos/keepia/archive/git/matching-refs/tags/v1.7.0 --jq .[].ref"
view="gh release view v1.7.0 --repo keepia/archive --json tagName"

pages "[$(ref refs/tags/v1.7.0)]"
step
expect "the exact tag exists" 1 "::error::tag v1.7.0 exists; set the version input"
calls "the exact tag: only the API" "$api"

pages "[$(ref refs/tags/v1.7.0),$(ref refs/tags/v1.7.0-rc1),$(ref refs/tags/v1.7.01)]"
step
expect "the exact tag next to longer ones" 1 "::error::tag v1.7.0 exists; set the version input"

pages "[$(ref refs/tags/v1.7.0-rc1)]" "[$(ref refs/tags/v1.7.0)]"
step
expect "the exact tag on the second page" 1 "::error::tag v1.7.0 exists; set the version input"

pages "[$(ref refs/tags/v1.7.0-rc1),$(ref refs/tags/v1.7.01)]"
step
expect "only longer tags with the prefix" 0 ""
calls "longer tags: on to the release check" "$api" "$view"

pages "[]"
step
expect "no tag" 0 ""
calls "no tag: on to the release check" "$api" "$view"

pages '{"message":"Not Found","documentation_url":"https://docs.github.com/rest","status":"404"}'
step 1
expect "the API fails" 1 "::error::could not check for tag v1.7.0: "
expect "the API error is shown" 1 "gh: Not Found (HTTP 404)"
calls "the API fails: no release check" "$api"

pages '<html>busy</html>'
step
expect "the answer is no JSON" 1 "::error::could not check for tag v1.7.0: "

pages '{"message":"Moved"}'
step
expect "the answer is an object" 1 "::error::could not check for tag v1.7.0: "

pages '[{}]'
step
expect "an entry without a ref" 1 "::error::could not check for tag v1.7.0: unexpected answer: null"

pages "[$(ref refs/tags/other)]"
step
expect "a tag outside the prefix" 1 "::error::could not check for tag v1.7.0: unexpected answer: refs/tags/other"

pages "[$(ref refs/heads/v1.7.0)]"
step
expect "a branch, not a tag" 1 "::error::could not check for tag v1.7.0: unexpected answer: refs/heads/v1.7.0"

pages "[]"
step 0 exists
expect "no tag, but the release exists" 1 "::error::release v1.7.0 exists; set the version input"

pages "[]"
step 0 error
expect "no tag, the release check fails" 1 "::error::could not check for release v1.7.0: HTTP 502"

# The script on its own: wrong arguments stop before gh is asked.
script_run() {
	: > "$tmp/log"
	rc=0
	out=$(FAKE_LOG="$tmp/log" FAKE_DIR="$tmp/pages" FAKE_API_RC=0 FAKE_RELEASE=absent PATH="$tmp/bin:$PATH" \
		sh "$here/release-tag-check.sh" "$@" 2>&1) || rc=$?
	log=$(cat "$tmp/log")
}
script_run keepia/archive
expect "one argument" 2 "usage"
script_run keepia/archive 1.7
expect "version not X.Y.Z" 2 "not a release version: 1.7"
script_run keepia/archive v1.7.0
expect "version with v" 2 "not a release version: v1.7.0"
script_run archive 1.7.0
expect "repository without owner" 2 "not a repository: archive"
script_run keepia/archive/x 1.7.0
expect "repository with a path" 2 "not a repository"
calls "no gh call on wrong arguments"

# No git command that talks to the remote, in release.yml (comments aside)
# or in a script it calls: the checkouts keep no credentials.
remote='(^|[^A-Za-z0-9_-])git([^A-Za-z0-9_-].*)?[^A-Za-z0-9_/-](ls-remote|fetch|pull|push|clone|remote)([^A-Za-z0-9_-]|$)'
if printf '%s\n' 'refs=$(git ls-remote --tags origin "refs/tags/v$VERSION")' 'git -C dir fetch origin' | grep -cE "$remote" | grep -qx 2 &&
	! printf '%s\n' 'git rev-list --first-parent "$range"' 'gh api "repos/x/git/matching-refs/tags/v1"' 'git tag -l "v*"' | grep -qE "$remote"; then
	ok
else
	fail "the remote-git pattern" "does not tell remote from local git"
fi
for f in "$workflow" $(grep -oE 'scripts/[A-Za-z0-9._-]+\.sh' "$workflow" | sort -u | sed "s|^|$repo/|"); do
	if [ ! -f "$f" ]; then
		fail "no remote git in $f" "missing"
	elif hits=$(grep -nE "$remote" "$f" | grep -vE '^[0-9]+:[[:space:]]*#'); then
		fail "no remote git in ${f#"$repo"/}" "$hits"
	else
		ok
	fi
done

echo "release-tag-check-test: $passed passed, $failed failed"
[ "$failed" -eq 0 ]
