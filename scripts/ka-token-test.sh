#!/bin/sh
# Tests what `./archivum` (until 1.10 `./ka`) does without NODE_AUTH_TOKEN, with a fake docker on PATH
# (no network, no Docker): in a source tree it tries the image build first
# and stops, with a message naming the token and with the build's exit code,
# only when the build fails; a cached build goes on (cron jobs keep working
# until the source changes); a release bundle (no Dockerfile) builds nothing. The Makefile's message ends
# in the same clause. Needs make and sh.
#
# Usage: scripts/ka-token-test.sh
#   KA=path        test another copy of archivum (for counter-proofs)
#   MAKEFILE=path  test another copy of the Makefile
set -eu

here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/.." && pwd)
ka=${KA:-$repo/archivum}
makefile=${MAKEFILE:-$repo/Makefile}
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
failed=0 passed=0
dummy=ghp_DUMMYTOKENVALUE0123456789

fail() {
	echo "FAIL $1: $2"
	failed=$((failed + 1))
}
ok() { passed=$((passed + 1)); }

# The fake docker logs its arguments to $FAKE_LOG. `compose config`, `ps` and
# `exec` print nothing; `compose ... build` fails with exit code 17 when
# FAKE_BUILD=fail (and prints Docker's own short error); everything else
# succeeds.
mkdir "$tmp/bin"
cat >"$tmp/bin/docker" <<'EOS'
#!/bin/sh
echo "docker $*" >>"$FAKE_LOG"
case " $* " in
*" build "*)
	if [ "${FAKE_BUILD:-ok}" = fail ]; then
		echo "failed to solve: process did not complete successfully" >&2
		exit 17
	fi
	;;
esac
exit 0
EOS
chmod +x "$tmp/bin/docker"

# layout NAME [source]: $tmp/NAME holds a copy of archivum and, for
# "source", an empty Dockerfile (a release bundle has none).
layout() {
	mkdir "$tmp/$1"
	cp "$ka" "$tmp/$1/archivum"
	chmod +x "$tmp/$1/archivum"
	if [ "${2:-}" = source ]; then : >"$tmp/$1/Dockerfile"; fi
}

# run NAME TOKEN BUILD: archivum sync in $tmp/NAME, with NODE_AUTH_TOKEN unset
# (TOKEN "unset"), empty, or the given value; BUILD is ok or fail. Sets rc,
# out (stdout and stderr) and log (the fake docker's calls).
run() {
	log=$tmp/$1.log
	: >"$log"
	rc=0
	case $2 in
	unset) tokenenv="-u NODE_AUTH_TOKEN" ;;
	*) tokenenv="NODE_AUTH_TOKEN=$2" ;;
	esac
	# shellcheck disable=SC2086
	out=$(cd "$tmp/$1" && env $tokenenv PATH="$tmp/bin:$PATH" FAKE_LOG="$log" FAKE_BUILD=$3 ./archivum sync 2>&1) || rc=$?
	log=$(cat "$log")
}

has() { printf '%s\n' "$1" | grep -qF -- "$2"; }

# 1. Source tree, token unset, build fails: archivum ends with the build's exit
# code (17; scripts and cron jobs see docker's code, as for every other
# failing docker call), the message names the token, nothing was started.
layout c1 source
run c1 unset fail
out1=$out
if [ "$rc" -ne 17 ]; then fail 1 "exit $rc, want 17: $out"
elif ! has "$out" NODE_AUTH_TOKEN || ! has "$out" read:packages; then fail 1 "message lacks the token: $out"
elif ! has "$log" "compose --progress quiet build archivum"; then fail 1 "no build call: $log"
elif has "$log" " up " || has "$log" " run "; then fail 1 "started something: $log"
else ok; fi

# 2. The same with the variable set but empty.
layout c2 source
run c2 "" fail
if [ "$rc" -ne 17 ]; then fail 2 "exit $rc, want 17: $out"
elif ! has "$out" NODE_AUTH_TOKEN; then fail 2 "message lacks the token: $out"
else ok; fi

# 3. Token unset, build succeeds (cache hit): no message, build, up, run.
layout c3 source
run c3 unset ok
if [ "$rc" -ne 0 ]; then fail 3 "exit $rc, want 0: $out"
elif has "$out" NODE_AUTH_TOKEN; then fail 3 "unexpected message: $out"
else
	b=$(printf '%s\n' "$log" | grep -n ' build archivum' | head -n 1 | cut -d: -f1)
	u=$(printf '%s\n' "$log" | grep -n ' up -d' | head -n 1 | cut -d: -f1)
	r=$(printf '%s\n' "$log" | grep -n ' run ' | head -n 1 | cut -d: -f1)
	if [ -z "$b" ] || [ -z "$u" ] || [ -z "$r" ] || [ "$b" -ge "$u" ] || [ "$u" -ge "$r" ]; then
		fail 3 "want build, then up, then run: $log"
	else ok; fi
fi

# 4. Token set: no build call of its own (only run --build), no message, and
# the token's value is in no output and not in the log.
layout c4 source
run c4 "$dummy" fail
if [ "$rc" -ne 0 ]; then fail 4 "exit $rc, want 0: $out"
elif has "$out" NODE_AUTH_TOKEN; then fail 4 "unexpected message: $out"
elif has "$log" ' build archivum'; then fail 4 "built on its own: $log"
elif ! has "$log" ' run --rm --build'; then fail 4 "no run --build: $log"
elif has "$out" "$dummy" || has "$log" "$dummy"; then fail 4 "the token's value leaked"
else ok; fi

# 5. Release bundle (no Dockerfile), no token: no build call, no message.
layout c5
run c5 unset fail
if [ "$rc" -ne 0 ]; then fail 5 "exit $rc, want 0: $out"
elif has "$out" NODE_AUTH_TOKEN; then fail 5 "unexpected message: $out"
elif has "$log" ' build'; then fail 5 "built in a bundle: $log"
elif ! has "$log" ' run '; then fail 5 "run not called: $log"
else ok; fi

# 6. The Makefile's message (make docker, token unset) and archivum's end in
# the same clause.
mk=$(cd "$repo" && env -u NODE_AUTH_TOKEN PATH="$tmp/bin:$PATH" FAKE_LOG="$tmp/make.log" make -s -f "$makefile" docker 2>&1) || true
tail_of() { printf '%s\n' "$1" | sed -n 's/.*\(needs a classic token with read:packages.*\)$/\1/p' | head -n 1; }
mt=$(tail_of "$mk")
kt=$(tail_of "$out1")
if [ -z "$mt" ] || [ -z "$kt" ]; then fail 6 "a message lacks the clause: make: $mk; ka: $out1"
elif [ "$mt" != "$kt" ]; then fail 6 "the clauses differ: make: $mt; ka: $kt"
else ok; fi

echo "ka-token-test: $passed passed, $failed failed"
[ "$failed" -eq 0 ]
