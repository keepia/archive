#!/bin/sh
# Upgrade smoke test (#585, part 7; #164): an installation of an older
# release, made from that release's bundle, upgraded with a new bundle as
# its docs say, without any change to .env or the scripts. It keeps its
# Compose project, its database volume, its database, its messages and its
# backup names, and no second volume or stack appears. Two starting points
# (UPGRADE_FROM):
#
#   1.6.0   the names until 1.6: MAIL_ARCHIVE_* in .env, ./ma, no
#           COMPOSE_PROJECT_NAME and no database name, so the project
#           mail-archive (name: in docker-compose.yml), the volume
#           mail-archive_pgdata and the database mailarchive.
#           Counter-proof: without the name: mail-archive fallback, the
#           wrapper refuses while the old stack runs, and once it is stopped
#           Compose creates a second, empty database volume, which the
#           start-up guard of the web server and of migrate refuses next to
#           the archive's messages.
#   1.10.0  the names of 1.7 to 1.10: KEEPIA_ARCHIVE_* in .env, ./ka, and
#           COMPOSE_PROJECT_NAME=keepia-archive and
#           KEEPIA_ARCHIVE_DB_NAME=keepia_archive from that .env.example, so
#           the project keepia-archive, the volume keepia-archive_pgdata and
#           the database keepia_archive. Counter-proof: without the
#           KEEPIA_ARCHIVE_DB_NAME fallback in docker-compose.yml, the
#           commands connect to a database mailarchive that does not exist
#           and fail.
#
# Usage: scripts/compose-upgrade-test.sh BUNDLE   (needs Docker)
#   BUNDLE         the bundle the old release's docs name, from
#                  scripts/release-bundle.sh: mail-archive.tar.gz for 1.6.0,
#                  keepia-archive.tar.gz for 1.10.0 (archivum.tar.gz holds
#                  the same files)
#   UPGRADE_FROM   1.6.0 (default) or 1.10.0
#   UPGRADE_IMAGE  the image both releases run, which must exist locally
#                  (default archivum:smoke, from compose-smoke-test.sh): set
#                  in .env under the image variable of the old release
#
# The old bundles are kept in scripts/testdata/: bundle-v1.6.0/mail-archive/
# holds the files of mail-archive.tar.gz as the release script of v1.6.0
# built them from that tag (git archive v1.6.0 scripts/release-bundle.sh
# docker-compose.yml docker-compose.smtp.yml .env.example ma, then
# release-bundle.sh 1.6.0), unchanged but for the example address in the
# usage comment of ma; bundle-v1.10.0/keepia-archive/ the files of
# keepia-archive.tar.gz, built the same way from v1.10.0 (with
# docker-compose.smtp25.yml, ka, LICENSE and NOTICE), unchanged. They are
# kept as files, not taken from the tags, because the public repository
# starts with a fresh history without tags (#672).
#
# The installation directory is named archive-upgrade, not after the old
# project: without name: in docker-compose.yml and without
# COMPOSE_PROJECT_NAME, Compose takes the project name from the directory's
# name, so in a directory named mail-archive the counter-proof would find
# the old project again and prove nothing (plan review of #585). It refuses
# to run while a project or volume of either name exists, because it removes
# them at the end.
set -eu

bundle=${1:?usage: compose-upgrade-test.sh BUNDLE}
image=${UPGRADE_IMAGE:-archivum:smoke}
base=${UPGRADE_FROM:-1.6.0}
repo=$(cd "$(dirname "$0")/.." && pwd)
# Per starting point: the bundle's directory, its wrapper, the prefix of its
# variable names, its Compose project (old) and its database (db).
case $base in
1.6.0) from=$repo/scripts/testdata/bundle-v1.6.0/mail-archive w=./ma p=MAIL_ARCHIVE_ old=mail-archive db=mailarchive
	files_want=".env.example README.txt docker-compose.smtp.yml docker-compose.yml ma " ;;
1.10.0) from=$repo/scripts/testdata/bundle-v1.10.0/keepia-archive w=./ka p=KEEPIA_ARCHIVE_ old=keepia-archive db=keepia_archive
	files_want=".env.example LICENSE NOTICE README.txt docker-compose.smtp.yml docker-compose.smtp25.yml docker-compose.yml ka ma " ;;
*)
	echo "UPGRADE_FROM must be 1.6.0 or 1.10.0" >&2
	exit 2
	;;
esac
bundle=$(cd "$(dirname "$bundle")" && pwd)/$(basename "$bundle")
other=archive-upgrade

# Only the files' own settings: nothing of this process's environment may
# choose the project, the files or the variables.
for name in $(env | awk -F= '/^(ARCHIVUM|KEEPIA_ARCHIVE|MAIL_ARCHIVE|COMPOSE|DOCKER_DEFAULT)_[A-Za-z0-9_]*=/ { print $1 }'); do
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
	docker compose --progress quiet exec -T postgres psql -U "$1" -d "$1" -Atc \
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
# files and no other (1.6.0: no ./ka, which came with 1.7; neither has
# ./archivum).
files=$(ls -A "$from" | LC_ALL=C sort | tr '\n' ' ')
[ "$files" = "$files_want" ] || fail "the $base bundle in scripts/testdata holds '$files'"
cp -Rp "$from" "$install"
test -x "$install/$w" || fail "the $base bundle's $w is not executable"
cd "$install"
# .env from the bundle's .env.example, as its README says: the names of
# $base (1.6.0: no COMPOSE_PROJECT_NAME, no database name; 1.10.0: both,
# keepia-archive and keepia_archive). Random host ports and the image to
# test; a test instance without encryption at rest.
sed -e 's/^POSTGRES_PASSWORD=.*/POSTGRES_PASSWORD=upgrade-test/' \
	-e "s|^${p}SECRET_KEY=.*|${p}SECRET_KEY=$(openssl rand -base64 32)|" .env.example > .env
cat >> .env <<ENV
${p}IMAGE=$image
POSTGRES_PORT=0
WEB_PORT=0
SMTP_PORT=0
${p}PUBLIC_URL=http://localhost
${p}ENCRYPTION_AT_SETUP=off
ENV
if grep -q '^ARCHIVUM_' .env; then
	fail "the $base .env has a name of 1.11"
fi
case $base in
1.6.0)
	if grep -Eq '^(COMPOSE_PROJECT_NAME|KEEPIA_ARCHIVE_DB_NAME|KEEPIA_ARCHIVE_PGDATA_VOLUME)=' .env; then
		fail "the $base .env sets a name"
	fi
	;;
1.10.0)
	grep -qx 'COMPOSE_PROJECT_NAME=keepia-archive' .env || fail "the $base .env lacks COMPOSE_PROJECT_NAME=keepia-archive"
	grep -qx 'KEEPIA_ARCHIVE_DB_NAME=keepia_archive' .env || fail "the $base .env lacks KEEPIA_ARCHIVE_DB_NAME=keepia_archive"
	;;
esac
mkdir import
cp -R "$repo/internal/archive/testdata/import/thunderbird" import/
chmod -R a+rX import

"$w" migrate > "$work/out" 2>&1 || { cat "$work/out" >&2; exit 1; }
expect "$work/out" 'applied 00001_initial.sql'
"$w" import old --from /import/thunderbird --format mbox > "$work/out" 2>&1 || { cat "$work/out" >&2; exit 1; }
expect "$work/out" 'added 4'
echo 'upgrade test password' | "$w" user add upgrade --password-stdin > "$work/out" 2>&1 || { cat "$work/out" >&2; exit 1; }
docker compose --progress quiet up -d --wait web
"$w" status > "$work/before" 2>/dev/null
expect "$work/before" 'unique messages in archive: 4'
[ "$(projects)" = "$old " ] || fail "the $base installation runs the projects '$(projects)', want $old"
volumes > "$work/volumes-before"
grep -qx "${old}_pgdata" "$work/volumes-before" || fail "no volume ${old}_pgdata"

echo "== upgrade with the new bundle, as the docs say"
# In the installation directory, over its files; .env, data/ and the rest
# stay. Then the commands of the bundle's README, the scripts unchanged
# ($w, now a wrapper of ./archivum).
cp .env "$work/env-before"
tar -xzf "$bundle" --strip-components=1
test -x ./archivum || fail "the bundle has no ./archivum"
cmp -s .env "$work/env-before" || fail "the upgrade changed .env"
"$w" migrate > "$work/out" 2> "$work/err" || { cat "$work/out" "$work/err" >&2; exit 1; }
expect "$work/out" 'database schema is up to date'
expect "$work/err" "^note: \\$w is now \\./archivum; \\$w keeps working until 2\\.0\$"
expect "$work/err" "old environment variable names in use: .*${p}SECRET_KEY \\(now ARCHIVUM_SECRET_KEY\\)"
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
expect "$work/out" "^$db\$"
"$w" status > "$work/after" 2>/dev/null
expect "$work/after" 'unique messages in archive: 4'
# ./archivum itself runs the same installation, without a note.
./archivum status > "$work/after" 2> "$work/err"
expect "$work/after" 'unique messages in archive: 4'
if grep -q '^note: ' "$work/err"; then cat "$work/err" >&2; fail "./archivum printed a note"; fi
docker compose --progress quiet logs web > "$work/out" 2>&1
expect "$work/out" "level=WARN msg=\"old environment variable names in use: .*${p}SECRET_KEY \\(now ARCHIVUM_SECRET_KEY\\)"
WEB_PORT=$(docker compose port web 8080 | sed 's/.*://')
status=$(curl -s -o /dev/null -w '%{http_code}' --retry 10 --retry-delay 1 --retry-all-errors "http://localhost:$WEB_PORT/api/status")
[ "$status" = 401 ] || fail "the web server answers $status without a login, want 401"
# The old CLI service names, as scripts of 1.6 and of 1.10 use them.
for service in mail-archive keepia-archive; do
	docker compose --progress quiet run --rm --no-deps -T "$service" --version > "$work/out"
	expect "$work/out" '^archivum version '
done
# Backups keep their names, so cleanup jobs keep matching.
"$w" backup "$work/backups" > "$work/out" 2>/dev/null || { cat "$work/out" >&2; exit 1; }
expect "$work/out" "wrote .*/$db-[0-9TZ]+\\.dump and"
ls "$work/backups/$db"-*.dump >/dev/null

if [ "$base" = 1.10.0 ]; then
	echo "== counter-proof: without the KEEPIA_ARCHIVE_DB_NAME fallback"
	cp docker-compose.yml "$work/docker-compose.yml"
	sed 's/\${KEEPIA_ARCHIVE_DB_NAME:-mailarchive}/mailarchive/g' "$work/docker-compose.yml" > docker-compose.yml
	! grep -q 'KEEPIA_ARCHIVE_DB_NAME:-' docker-compose.yml || fail "the counter-proof left a fallback"
	docker compose config > "$work/config"
	expect "$work/config" "postgres://mailarchive:"
	# The same project and volume, but the commands ask for a database and a
	# role that the volume does not hold.
	status=0
	./archivum status > "$work/out" 2>&1 || status=$?
	[ "$status" -ne 0 ] || { cat "$work/out" >&2; fail "./archivum status without the fallback: exit 0"; }
	expect "$work/out" 'mailarchive'
	volumes > "$work/volumes-now"
	cmp -s "$work/volumes-before" "$work/volumes-now" || fail "the counter-proof changed the volumes"
	cp "$work/docker-compose.yml" docker-compose.yml
	docker compose --progress quiet up -d --wait web
	"$w" status > "$work/after" 2>/dev/null
	expect "$work/after" 'unique messages in archive: 4'
	echo "upgrade test passed"
	exit 0
fi

echo "== counter-proof: without the name: fallback"
cp docker-compose.yml "$work/docker-compose.yml"
sed "/^name: $old\$/d" "$work/docker-compose.yml" > docker-compose.yml
docker compose config > "$work/config"
expect "$work/config" "^name: $other\$"
# While the old stack runs, ./archivum refuses before any Compose command.
status=0
./archivum status > "$work/out" 2>&1 || status=$?
[ "$status" -eq 1 ] || { cat "$work/out" >&2; fail "./archivum with another project running: exit $status, want 1"; }
expect "$work/out" "containers of the Compose project $old run from this directory, but the commands here would use the project $other"
volumes > "$work/volumes-now"
cmp -s "$work/volumes-before" "$work/volumes-now" || fail "./archivum refused, but a volume appeared"
# Without it (the old stack stopped, or a docker compose that bypasses
# ./archivum), Compose starts a second, empty database next to the old one ...
docker compose --progress quiet -p "$old" stop
docker compose --progress quiet up -d --wait postgres
volumes > "$work/volumes-now"
diff "$work/volumes-before" "$work/volumes-now" | grep '^>' > "$work/new-volumes" || true
expect "$work/new-volumes" "^> ${other}_pgdata\$"
[ "$(wc -l < "$work/new-volumes" | tr -d ' ')" -eq 1 ] || fail "new volumes: $(cat "$work/new-volumes")"
[ "$(tables "$db")" = 0 ] || fail "the new database is not empty"
# ... which the start-up guard refuses next to the archive's messages: the
# web server and migrate end with exit code 4 and leave it empty.
in_data "find /data/messages -type f | head -n 1" > "$work/out"
[ -s "$work/out" ] || fail "no message file in the data directory"
status=0
docker compose --progress quiet run --rm --no-deps -T web > "$work/out" 2>&1 || status=$?
[ "$status" -eq 4 ] || { cat "$work/out" >&2; fail "web on the empty database: exit $status, want 4"; }
expect "$work/out" 'this is not the database of this archive'
status=0
./archivum migrate > "$work/out" 2>&1 || status=$?
[ "$status" -eq 4 ] || { cat "$work/out" >&2; fail "./archivum migrate on the empty database: exit $status, want 4"; }
expect "$work/out" 'Rename the Compose project'
[ "$(tables "$db")" = 0 ] || fail "the guard let a migration into the new database"
docker compose --progress quiet down -v
cp "$work/docker-compose.yml" docker-compose.yml

echo "== the old installation is untouched"
docker compose --progress quiet up -d --wait web
volumes > "$work/volumes-now"
cmp -s "$work/volumes-before" "$work/volumes-now" || fail "the volumes differ after the counter-proof"
"$w" status > "$work/after" 2>/dev/null
expect "$work/after" 'unique messages in archive: 4'

echo "upgrade test passed"
