#!/bin/sh
# Tests scripts/release-image-pull.sh with a fake docker on PATH that plays
# `docker buildx imagetools inspect`. No network, no registry, no login.
#
# Usage: scripts/release-image-pull-test.sh
#   RELEASE_IMAGE_PULL=path  test another copy of the script (counter-proofs)
set -eu

here=$(cd "$(dirname "$0")" && pwd)
script=${RELEASE_IMAGE_PULL:-$here/release-image-pull.sh}
script=$(cd "$(dirname "$script")" && pwd)/$(basename "$script")
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
failed=0 passed=0

# The fake docker appends its arguments, one per line, to $FAKE_LOG. It
# prints FAKE_OUT and exits FAKE_RC.
mkdir "$tmp/bin"
cat > "$tmp/bin/docker" << 'EOF'
#!/bin/sh
for a in "$@"; do
	printf '%s\n' "$a" >> "$FAKE_LOG"
done
printf '%s\n' "$FAKE_OUT"
exit "$FAKE_RC"
EOF
chmod +x "$tmp/bin/docker"

fail() {
	echo "FAIL $1: $2"
	failed=$((failed + 1))
}

# run OUT RC ARGS...: runs the script; sets rc, out and log.
run() {
	FAKE_OUT=$1 FAKE_RC=$2
	shift 2
	: > "$tmp/log"
	rc=0
	out=$(FAKE_LOG="$tmp/log" FAKE_OUT=$FAKE_OUT FAKE_RC=$FAKE_RC \
		PATH="$tmp/bin:$PATH" sh "$script" "$@" 2>&1) || rc=$?
	log=$(cat "$tmp/log")
}

# expect NAME RC SUBSTRING: the last run exited RC and its output holds SUBSTRING.
expect() {
	if [ "$rc" -ne "$2" ]; then
		fail "$1" "exit $rc, want $2: $out"
	elif ! printf '%s\n' "$out" | grep -qF -- "$3"; then
		fail "$1" "output lacks '$3': $out"
	else
		passed=$((passed + 1))
	fi
}

# has NAME LINE: the fake docker was called with the argument LINE.
has() {
	if printf '%s\n' "$log" | grep -qxF -- "$2"; then
		passed=$((passed + 1))
	else
		fail "$1" "no docker argument '$2' in: $log"
	fi
}

d=sha256:$(printf 'a%.0s' $(seq 64))
other=sha256:$(printf 'b%.0s' $(seq 64))
manifest() { printf '{"mediaType":"application/vnd.oci.image.index.v1+json","digest":"%s","size":1609}' "$1"; }

run "$(manifest "$d")" 0 ghcr.io/keepia/archive 1.7.0 "$d"
expect "pushed digest passes" 0 "ghcr.io/keepia/archive:1.7.0 can be pulled with the login and has digest $d"
has "reads the exact tag" "ghcr.io/keepia/archive:1.7.0"
has "reads with imagetools" "imagetools"
has "reads the manifest digest" "{{json .Manifest}}"

run "$(manifest "$other")" 0 ghcr.io/keepia/archive 1.7.0 "$d"
expect "another digest fails" 1 "ghcr.io/keepia/archive:1.7.0 has digest $other, not the pushed $d"

run "ERROR: failed to authorize: failed to fetch anonymous token: unexpected status: 401 Unauthorized" 1 \
	ghcr.io/keepia/archive 1.7.0 "$d"
expect "no access fails" 1 "cannot pull ghcr.io/keepia/archive:1.7.0 with the workflow's login: ERROR: failed to authorize"

run "ERROR: ghcr.io/keepia/archive:1.7.0: not found" 1 ghcr.io/keepia/archive 1.7.0 "$d"
expect "missing tag fails" 1 "not found"

run '{"mediaType":"application/vnd.oci.image.index.v1+json"}' 0 ghcr.io/keepia/archive 1.7.0 "$d"
expect "manifest without a digest fails" 1 "no digest in the manifest"

run "not json" 0 ghcr.io/keepia/archive 1.7.0 "$d"
expect "answer that is not JSON fails" 1 "no digest in the manifest"

run "$(manifest "$d")" 0 ghcr.io/keepia/archive 1.7.0
expect "two arguments" 2 "usage"
run "$(manifest "$d")" 0 ghcr.io/keepia/archive 1.7.0 ""
expect "empty digest" 2 "not an image digest: ''"
run "$(manifest "$d")" 0 ghcr.io/keepia/archive 1.7.0 sha256:abc
expect "short digest" 2 "not an image digest"
run "$(manifest "$d")" 0 ghcr.io/keepia/archive 1.7 "$d"
expect "version not X.Y.Z" 2 "not a release version: 1.7"
run "$(manifest "$d")" 0 archive 1.7.0 "$d"
expect "image without a repository" 2 "not an image name: archive"
run "$(manifest "$d")" 0 ghcr.io/Keepia/archive 1.7.0 "$d"
expect "upper-case image" 2 "not an image name"
# Wrong arguments stop before the registry is asked (checked for the last
# run above).
if [ -s "$tmp/log" ]; then
	fail "no docker call on wrong arguments" "$log"
else
	passed=$((passed + 1))
fi

echo "release-image-pull-test: $passed passed, $failed failed"
[ "$failed" -eq 0 ]
