#!/bin/sh
# Upgrade smoke test (#585, part 7): an installation of 1.6.0, made from the
# 1.6.0 release bundle, upgraded with a new bundle as the docs say, without
# any change to .env or the scripts. It keeps its Compose project
# (mail-archive), its database volume (mail-archive_pgdata), its database
# (mailarchive), its messages and its backup names (mailarchive-<time>), and
# no second volume or stack appears. Then the counter-proof: without the
# name: mail-archive fallback in docker-compose.yml, ./ka refuses while the
# old stack runs, and once it is stopped Compose creates a second, empty
# database volume, which the start-up guard of the web server and of
# migrate refuses next to the archive's messages.
#
# Usage: scripts/compose-upgrade-test.sh BUNDLE   (needs Docker)
#   BUNDLE         keepia-archive.tar.gz from scripts/release-bundle.sh
#   UPGRADE_IMAGE  the image both releases run, which must exist locally
#                  (default keepia-archive:smoke, from compose-smoke-test.sh):
#                  set as MAIL_ARCHIVE_IMAGE in .env, as 1.6.0 names it
#
# The 1.6.0 bundle is kept in scripts/testdata/bundle-v1.6.0/mail-archive/:
# the files of mail-archive.tar.gz as the release script of v1.6.0 built
# them from that tag (git archive v1.6.0 scripts/release-bundle.sh
# docker-compose.yml docker-compose.smtp.yml .env.example ma, then
# release-bundle.sh 1.6.0), unchanged but for the example address in the
# usage comment of ma. It is kept as files, not taken from the tag, because
# the public repository starts with a fresh history without tags (#672).
#
# The installation directory is named archive-upgrade, not mail-archive:
# without name: in docker-compose.yml, Compose takes the project name from
# the directory's name, so in a directory named mail-archive the
# counter-proof would find the old project again and prove nothing (plan
# review of #585). It refuses to run while a project or volume of either
# name exists, because it removes them at the end.
set -eu

bundle=${1:?usage: compose-upgrade-test.sh BUNDLE}
image=${UPGRADE_IMAGE:-keepia-archive:smoke}
base=1.6.0
repo=$(cd "$(dirname "$0")/.." && pwd)
from=$repo/scripts/testdata/bundle-v1.6.0/mail-archive
bundle=$(cd "$(dirname "$bundle")" && pwd)/$(basename "$bundle")
old=mail-archive
other=archive-upgrade

# Only the files' own settings: nothing of this process's environment may
# choose the project, the files or the variables.
for name in $(env | awk -F= '/^(KEEPIA_ARCHIVE|MAIL_ARCHIVE|COMPOSE|DOCKER_DEFAULT)_[A-Za-z0-9_]*=/ { print $1 }'); do
	unset "$name"
done

for project in "$old" "$other"; do
	if [ -n "$(docker ps -aq --filter "label=com.docker.compose.project=$project")" ] ||
		docker volume inspect "${project}_pgdata" >/dev/null 2>&1; then
		echo "refusing to run: a Compose project or volume named $project exists, and this test removes it at the end" >&2
		exit 1
	fi
done

work=$(mktemp -d)
install=$work/$other
case $(basename "$install") in
"$old")
	echo "the installation directory must not be named $old" >&2
	exit 1
	;;
esac

fail() {
	echo "FAIL: $*" >&2
	exit 1
}

expect() { # expect <file> <extended regex>
	if ! grep -Eq "$2" "$1"; then
		echo "expected output matching: $2" >&2
		cat "$1" >&2
		exit 1
	fi
}

# Archive files belong to the container user (UID 65532), so on Linux they
# are inspected and removed from a container: the PostgreSQL image.
in_data() {
	docker run --rm -v "$install/data:/data" --entrypoint sh postgres:18 -c "$1"
}

volumes() { docker volume ls -q | sort; }

# The projects whose containers run from the installation directory.
projects() {
	docker ps --filter "label=com.docker.compose.project.working_dir=$install" \
		--format '{{.Label "com.docker.compose.project"}}' | sort -u | tr '\n' ' '
}

tables() {
	docker compose --progress quiet exec -T postgres psql -U mailarchive -d mailarchive -Atc \
		"SELECT count(*) FROM pg_tables WHERE schemaname = 'public'" | tr -d ' \r'
}

cleanup() {
	status=$?
	if [ "$status" -ne 0 ] && [ -d "$install" ]; then
		echo "--- upgrade test failed, logs follow ---" >&2
		(cd "$install" && docker compose -p "$old" logs postgres web >&2) || true
		(cd "$install" && docker compose -p "$other" logs postgres >&2) || true
	fi
	if [ -d "$install" ]; then
		in_data 'rm -rf /data/* /data/.[!.]*' >/dev/null 2>&1 || true
		for project in "$old" "$other"; do
			(cd "$install" && docker compose -p "$project" --profile cli --profile worker down -v --remove-orphans >/dev/null 2>&1) || true
		done
	fi
	rm -rf "$work"
	exit "$status"
}
trap cleanup EXIT

echo "== the $base installation"
# The release bundle of $base, copied to the installation directory: its
# files and no other (no ./ka, which came with 1.7).
files=$(ls -A "$from" | LC_ALL=C sort | tr '\n' ' ')
[ "$files" = ".env.example README.txt docker-compose.smtp.yml docker-compose.yml ma " ] ||
	fail "the $base bundle in scripts/testdata holds '$files'"
cp -Rp "$from" "$install"
test -x "$install/ma" || fail "the $base bundle's ma is not executable"
cd "$install"
# .env from the bundle's .env.example, as its README says: the 1.6 names, no
# COMPOSE_PROJECT_NAME, no database name. Random host ports and the image
# to test; a test instance without encryption at rest.
sed -e 's/^POSTGRES_PASSWORD=.*/POSTGRES_PASSWORD=upgrade-test/' \
	-e "s|^MAIL_ARCHIVE_SECRET_KEY=.*|MAIL_ARCHIVE_SECRET_KEY=$(openssl rand -base64 32)|" .env.example > .env
cat >> .env <<ENV
MAIL_ARCHIVE_IMAGE=$image
POSTGRES_PORT=0
WEB_PORT=0
SMTP_PORT=0
MAIL_ARCHIVE_PUBLIC_URL=http://localhost
MAIL_ARCHIVE_ENCRYPTION_AT_SETUP=off
ENV
if grep -Eq '^(COMPOSE_PROJECT_NAME|KEEPIA_ARCHIVE_DB_NAME|KEEPIA_ARCHIVE_PGDATA_VOLUME)=' .env; then
	fail "the $base .env sets a name"
fi
mkdir import
cp -R "$repo/internal/archive/testdata/import/thunderbird" import/
chmod -R a+rX import

./ma migrate > "$work/out" 2>&1 || { cat "$work/out" >&2; exit 1; }
expect "$work/out" 'applied 00001_initial.sql'
./ma import old --from /import/thunderbird --format mbox > "$work/out" 2>&1 || { cat "$work/out" >&2; exit 1; }
expect "$work/out" 'added 4'
echo 'upgrade test password' | ./ma user add upgrade --password-stdin > "$work/out" 2>&1 || { cat "$work/out" >&2; exit 1; }
docker compose --progress quiet up -d --wait web
./ma status > "$work/before" 2>/dev/null
expect "$work/before" 'unique messages in archive: 4'
[ "$(projects)" = "$old " ] || fail "the $base installation runs the projects '$(projects)', want $old"
volumes > "$work/volumes-before"
grep -qx "${old}_pgdata" "$work/volumes-before" || fail "no volume ${old}_pgdata"

echo "== upgrade with the new bundle, as the docs say"
# In the installation directory, over its files; .env, data/ and the rest
# stay. Then the commands of the bundle's README, the scripts unchanged
# (./ma, now the wrapper of ./ka).
cp .env "$work/env-before"
tar -xzf "$bundle" --strip-components=1
test -x ./ka || fail "the bundle has no ./ka"
cmp -s .env "$work/env-before" || fail "the upgrade changed .env"
./ma migrate > "$work/out" 2> "$work/err" || { cat "$work/out" "$work/err" >&2; exit 1; }
expect "$work/out" 'database schema is up to date'
expect "$work/err" '^note: \./ma is now \./ka; \./ma keeps working until 2\.0$'
expect "$work/err" 'old environment variable names in use: .*MAIL_ARCHIVE_SECRET_KEY \(now KEEPIA_ARCHIVE_SECRET_KEY\)'
docker compose --progress quiet up -d --wait web

echo "== the same project, volume, database and messages"
docker compose config > "$work/config"
expect "$work/config" "^name: $old\$"
[ "$(projects)" = "$old " ] || fail "after the upgrade the projects '$(projects)' run, want $old"
volumes > "$work/volumes-after"
cmp -s "$work/volumes-before" "$work/volumes-after" ||
	fail "the volumes changed: $(diff "$work/volumes-before" "$work/volumes-after" | grep '^[<>]' | tr '\n' ' ')"
docker inspect -f '{{range .Mounts}}{{.Name}} {{end}}' "$(docker compose ps -q postgres)" > "$work/out"
expect "$work/out" "(^| )${old}_pgdata( |\$)"
docker compose --progress quiet exec -T postgres printenv POSTGRES_DB > "$work/out"
expect "$work/out" '^mailarchive$'
./ma status > "$work/after" 2>/dev/null
expect "$work/after" 'unique messages in archive: 4'
docker compose --progress quiet logs web > "$work/out" 2>&1
expect "$work/out" 'level=WARN msg="old environment variable names in use: .*MAIL_ARCHIVE_SECRET_KEY \(now KEEPIA_ARCHIVE_SECRET_KEY\)'
WEB_PORT=$(docker compose port web 8080 | sed 's/.*://')
status=$(curl -s -o /dev/null -w '%{http_code}' --retry 10 --retry-delay 1 --retry-all-errors "http://localhost:$WEB_PORT/api/status")
[ "$status" = 401 ] || fail "the web server answers $status without a login, want 401"
# The old CLI service name, as scripts of 1.6 use it.
docker compose --progress quiet run --rm --no-deps -T mail-archive --version > "$work/out"
expect "$work/out" '^keepia-archive version '
# Backups keep their names, so cleanup jobs keep matching.
./ma backup "$work/backups" > "$work/out" 2>/dev/null || { cat "$work/out" >&2; exit 1; }
expect "$work/out" "wrote .*/mailarchive-[0-9TZ]+\\.dump and"
ls "$work/backups"/mailarchive-*.dump >/dev/null

echo "== counter-proof: without the name: fallback"
cp docker-compose.yml "$work/docker-compose.yml"
sed "/^name: $old\$/d" "$work/docker-compose.yml" > docker-compose.yml
docker compose config > "$work/config"
expect "$work/config" "^name: $other\$"
# While the old stack runs, ./ka refuses before any Compose command.
status=0
./ka status > "$work/out" 2>&1 || status=$?
[ "$status" -eq 1 ] || { cat "$work/out" >&2; fail "./ka with another project running: exit $status, want 1"; }
expect "$work/out" "containers of the Compose project $old run from this directory, but the commands here would use the project $other"
volumes > "$work/volumes-now"
cmp -s "$work/volumes-before" "$work/volumes-now" || fail "./ka refused, but a volume appeared"
# Without it (the old stack stopped, or a docker compose that bypasses
# ./ka), Compose starts a second, empty database next to the old one ...
docker compose --progress quiet -p "$old" stop
docker compose --progress quiet up -d --wait postgres
volumes > "$work/volumes-now"
diff "$work/volumes-before" "$work/volumes-now" | grep '^>' > "$work/new-volumes" || true
expect "$work/new-volumes" "^> ${other}_pgdata\$"
[ "$(wc -l < "$work/new-volumes" | tr -d ' ')" -eq 1 ] || fail "new volumes: $(cat "$work/new-volumes")"
[ "$(tables)" = 0 ] || fail "the new database is not empty"
# ... which the start-up guard refuses next to the archive's messages: the
# web server and migrate end with exit code 4 and leave it empty.
in_data "find /data/messages -type f | head -n 1" > "$work/out"
[ -s "$work/out" ] || fail "no message file in the data directory"
status=0
docker compose --progress quiet run --rm --no-deps -T web > "$work/out" 2>&1 || status=$?
[ "$status" -eq 4 ] || { cat "$work/out" >&2; fail "web on the empty database: exit $status, want 4"; }
expect "$work/out" 'this is not the database of this archive'
status=0
./ka migrate > "$work/out" 2>&1 || status=$?
[ "$status" -eq 4 ] || { cat "$work/out" >&2; fail "./ka migrate on the empty database: exit $status, want 4"; }
expect "$work/out" 'Rename the Compose project'
[ "$(tables)" = 0 ] || fail "the guard let a migration into the new database"
docker compose --progress quiet down -v
cp "$work/docker-compose.yml" docker-compose.yml

echo "== the old installation is untouched"
docker compose --progress quiet up -d --wait web
volumes > "$work/volumes-now"
cmp -s "$work/volumes-before" "$work/volumes-now" || fail "the volumes differ after the counter-proof"
./ma status > "$work/after" 2>/dev/null
expect "$work/after" 'unique messages in archive: 4'

echo "upgrade test passed"
