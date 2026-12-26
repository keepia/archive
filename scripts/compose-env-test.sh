#!/bin/sh
# Checks how docker-compose.yml resolves the variables of .env under their
# three generations of names: ARCHIVUM_* (from 1.11), KEEPIA_ARCHIVE_* (1.7
# to 1.10; #164) and MAIL_ARCHIVE_* (until 1.6; #585), with
# `docker compose config` only: no image, no container.
#
# - Every service passes each variable an operator sets in .env under its
#   new name, falling back to the old ones (newest first), and under each
#   old name raw, so that the app both works and warns (and refuses two
#   different values): with only old names the new one and that old one
#   carry the old value, with only new names the old ones are empty. Names
#   that do not come from .env (the database URL, the job workers, keygen's
#   key file) have the new name only; the OAuth apps and the Microsoft
#   networks, which came in 1.7 to 1.10, have no MAIL_ARCHIVE_ name.
# - IMAGE, VERSION and PUBLIC_URL (four levels deep) under all names and
#   their defaults.
# - The project, the database volume and the database (#585, part 7; #164):
#   an installation from before 1.7 (no COMPOSE_PROJECT_NAME, no database
#   name in .env, under any generation of names) keeps mail-archive,
#   mail-archive_pgdata and mailarchive; one of 1.7 to 1.10 (its
#   .env.example's lines COMPOSE_PROJECT_NAME=keepia-archive and
#   KEEPIA_ARCHIVE_DB_NAME=keepia_archive) keeps keepia-archive,
#   keepia-archive_pgdata and keepia_archive; a new one from .env.example
#   gets archivum, archivum_pgdata and archivum; the opt-in rename keeps the
#   old volume and database, under the old or the new variable name; -p
#   gives that project's own volume.
# - The old CLI service names (keepia-archive and mail-archive, -keygen,
#   -keys; until 2.0) are the services of the new names (archivum, -keygen,
#   -keys).
#
# Usage: scripts/compose-env-test.sh   (needs docker compose and jq)
# COMPOSE overrides the command, for example to run another Compose
# version: COMPOSE="/path/to/docker-compose" scripts/compose-env-test.sh
set -eu

repo=$(cd "$(dirname "$0")/.." && pwd)
compose=${COMPOSE:-docker compose}
file=$repo/docker-compose.yml

# The variables of this process must not take part.
for name in $(env | awk -F= '/^(ARCHIVUM|KEEPIA_ARCHIVE|MAIL_ARCHIVE|COMPOSE)_[A-Za-z0-9_]*=/ { print $1 }'); do
	unset "$name"
done
unset WEB_PORT 2>/dev/null || true

work=$(mktemp -d "${TMPDIR:-/tmp}/compose-env.XXXXXX")
trap 'rm -rf "$work"' EXIT

fail() {
	echo "FAIL: $*" >&2
	exit 1
}

# config <env file> [option...]: the resolved configuration of every
# service as JSON, with the options (such as -p) before the command.
config() {
	env_file=$1
	shift
	# shellcheck disable=SC2086 # $compose is a command with arguments
	$compose --env-file "$env_file" -f "$file" "$@" --profile cli --profile worker config --format json > "$work/config.json" ||
		fail "docker compose config failed with $env_file $*"
}

# get <jq filter>: one value of the last config.
get() { jq -r "$1" "$work/config.json"; }

expect() { # expect <jq filter> <value>
	got=$(get "$1")
	[ "$got" = "$2" ] || fail "$1 is '$got', want '$2'"
}

# The suffixes of the variables an operator sets in .env: those Compose
# passes under their old names too. MAIL_ARCHIVE_ (until 1.6): 43 of the 49
# names the app read then, not DATABASE_URL and JOB_WORKERS (Compose sets
# them), DATA_DIR (the image's default), COMMAND, OPERATOR and KEYRING_COPY
# (the wrapper sets them). KEEPIA_ARCHIVE_ (1.7 to 1.10): those 43 and the
# five OAuth names and SMTP_MICROSOFT_NETWORKS, which came after 1.6.
suffixes=$(sed -n 's/^ *MAIL_ARCHIVE_\([A-Z0-9_]*\): \${MAIL_ARCHIVE_\1:-}$/\1/p' "$file" | sort -u)
count=$(printf '%s\n' "$suffixes" | wc -l | tr -d ' ')
[ "$count" -eq 43 ] || fail "$count variables with a MAIL_ARCHIVE_ name in $file, want 43"
ksuffixes=$(sed -n 's/^ *KEEPIA_ARCHIVE_\([A-Z0-9_]*\): \${KEEPIA_ARCHIVE_\1:-}$/\1/p' "$file" | sort -u)
count=$(printf '%s\n' "$ksuffixes" | wc -l | tr -d ' ')
[ "$count" -eq 49 ] || fail "$count variables with a KEEPIA_ARCHIVE_ name in $file, want 49"
for suffix in $suffixes; do
	printf '%s\n' "$ksuffixes" | grep -qx "$suffix" || fail "MAIL_ARCHIVE_$suffix has no KEEPIA_ARCHIVE_$suffix in $file"
done

# The names a service may have under the new name only: those Compose
# sets, ARCHIVUM_OCR, which came in 1.12 (pklnx/archivum#23),
# ARCHIVUM_DEVICE_OFFLINE_DAYS, which came in 1.16 (pklnx/archivum#247), and
# ARCHIVUM_IMAP_ALLOWED_NETWORKS, which came in 1.16.1.
new_only='ARCHIVUM_DATABASE_URL ARCHIVUM_JOB_WORKERS ARCHIVUM_OCR ARCHIVUM_DEVICE_OFFLINE_DAYS ARCHIVUM_IMAP_ALLOWED_NETWORKS'
# The suffixes without a MAIL_ARCHIVE_ name: the OAuth apps (#6) and the
# Microsoft networks (pklnx/archivum#21), which came after 1.6.
keepia_only='SMTP_MICROSOFT_NETWORKS'
for app in MICROSOFT_CLIENT_ID MICROSOFT_CLIENT_SECRET MICROSOFT_TENANT GOOGLE_CLIENT_ID GOOGLE_CLIENT_SECRET; do
	keepia_only="$keepia_only OAUTH_$app"
done

# value <env json> <name>: the variable's value, or <missing>.
value() { printf '%s' "$1" | jq -r --arg k "$2" '.[$k] // "<missing>"'; }

# check <service> <name> <got> <value prefix or empty> <suffix> <env file>:
# with a prefix the value is <prefix><suffix>, without one it is empty.
check() {
	[ "$3" != "<missing>" ] || fail "$1: $2 is missing ($6)"
	if [ -n "$4" ]; then
		[ "$3" = "$4$5" ] || fail "$1: $2 is '$3', want '$4$5' ($6)"
	else
		[ -z "$3" ] || fail "$1: $2 is '$3', want empty ($6)"
	fi
}

# pairs <env file> <mail prefix> <keepia prefix> <new prefix>: in every
# service, each variable from .env under any of its names has all of them
# (ARCHIVUM_X, KEEPIA_ARCHIVE_X and, but for $keepia_only, MAIL_ARCHIVE_X);
# the old names carry their value prefix, or are empty for an empty prefix;
# the new name carries its prefix (empty: not checked, its default), but
# for $keepia_only without the new name in the file the keepia prefix.
pairs() {
	config "$1"
	for service in $(get '.services | keys[]'); do
		env_json=$(jq -c --arg s "$service" '.services[$s].environment // {}' "$work/config.json")
		for key in $(printf '%s' "$env_json" | jq -r 'keys[] | select(startswith("ARCHIVUM_") or startswith("KEEPIA_ARCHIVE_") or startswith("MAIL_ARCHIVE_"))'); do
			case " $new_only " in
			*" $key "*) continue ;;
			esac
			suffix=${key#ARCHIVUM_}
			suffix=${suffix#KEEPIA_ARCHIVE_}
			suffix=${suffix#MAIL_ARCHIVE_}
			case $service in
			*-keygen) [ "$suffix" != ARCHIVE_KEY_FILE ] || continue ;;
			esac
			mail=$(value "$env_json" "MAIL_ARCHIVE_$suffix")
			case " $keepia_only " in
			*" $suffix "*)
				[ "$mail" = "<missing>" ] || fail "$service: MAIL_ARCHIVE_$suffix, a name that never existed ($1)"
				;;
			*) check "$service" "MAIL_ARCHIVE_$suffix" "$mail" "$2" "$suffix" "$1" ;;
			esac
			check "$service" "KEEPIA_ARCHIVE_$suffix" "$(value "$env_json" "KEEPIA_ARCHIVE_$suffix")" "$3" "$suffix" "$1"
			new=$(value "$env_json" "ARCHIVUM_$suffix")
			[ "$new" != "<missing>" ] || fail "$service: ARCHIVUM_$suffix is missing ($1)"
			want=$4
			case " $keepia_only " in
			*" $suffix "*)
				# No MAIL_ARCHIVE_ fallback: without its new name in the
				# file, the new name carries the KEEPIA_ARCHIVE_ value
				# (empty in a 1.6 .env).
				grep -q "^ARCHIVUM_$suffix=" "$1" || want=$3
				;;
			esac
			if [ -n "$4" ]; then
				check "$service" "ARCHIVUM_$suffix" "$new" "$want" "$suffix" "$1"
			fi
		done
	done
}

# envfile <file> <prefix> <value prefix> <suffixes>: .env with every
# variable of <suffixes> under <prefix>, each set to <value prefix><suffix>.
envfile() {
	echo POSTGRES_PASSWORD=pw > "$1"
	for suffix in $4; do
		echo "$2$suffix=$3$suffix" >> "$1"
	done
}

# All services that run the binary, under their new and their old names.
services='web worker archivum archivum-keygen archivum-keys keepia-archive keepia-archive-keygen keepia-archive-keys mail-archive mail-archive-keygen mail-archive-keys'

echo "== project name"
echo POSTGRES_PASSWORD=pw > "$work/none.env"
config "$work/none.env"
expect '.name' mail-archive

echo "== old CLI service names"
# Each old name resolves to exactly the service of its new name, so that
# `docker compose run --rm keepia-archive ...` and `... mail-archive ...`
# keep working (until 2.0).
for service in archivum archivum-keygen archivum-keys; do
	new_json=$(jq -S -c --arg s "$service" '.services[$s] // "missing"' "$work/config.json")
	[ "$new_json" != '"missing"' ] || fail "no service $service"
	for old in keepia-archive mail-archive; do
		alias=$old${service#archivum}
		old_json=$(jq -S -c --arg s "$alias" '.services[$s] // "missing"' "$work/config.json")
		[ "$old_json" = "$new_json" ] || fail "$alias differs from $service"
	done
done
expect '.services.archivum.profiles[0]' cli
expect '.services."keepia-archive".profiles[0]' cli
expect '.services."mail-archive".profiles[0]' cli

echo "== no name: defaults"
expect '.services.web.environment.ARCHIVUM_SYNC_INTERVAL' 6h
expect '.services.web.environment.KEEPIA_ARCHIVE_SYNC_INTERVAL' ''
expect '.services.web.environment.MAIL_ARCHIVE_SYNC_INTERVAL' ''
expect '.services.web.environment.ARCHIVUM_PUBLIC_URL' 'http://localhost:8080'
expect '.services.web.image' 'archivum:local'
expect '.services.web.build.args.VERSION' dev
expect '.services.web.environment.ARCHIVUM_JOB_WORKERS' 1
expect '.services.worker.environment.ARCHIVUM_JOB_WORKERS' 1
# OCR (pklnx/archivum#23): on by default in web, worker and the CLI, which
# reads it for its status line; no old names.
for service in web worker archivum; do
	expect ".services.$service.environment.ARCHIVUM_OCR" on
	expect ".services.$service.environment.KEEPIA_ARCHIVE_OCR" null
done
# The lease of offline copies (pklnx/archivum#247): only the web server
# answers devices; no old names.
expect '.services.web.environment.ARCHIVUM_DEVICE_OFFLINE_DAYS' 30
expect '.services.web.environment.KEEPIA_ARCHIVE_DEVICE_OFFLINE_DAYS' null
expect '.services.worker.environment.ARCHIVUM_DEVICE_OFFLINE_DAYS' null
# The internal networks of IMAP servers (1.16.1): web and the CLI connect to
# them, empty unless set; the worker does not; no old names.
for service in web archivum; do
	expect ".services.$service.environment.ARCHIVUM_IMAP_ALLOWED_NETWORKS" ''
	expect ".services.$service.environment.KEEPIA_ARCHIVE_IMAP_ALLOWED_NETWORKS" null
done
expect '.services.worker.environment.ARCHIVUM_IMAP_ALLOWED_NETWORKS' null
expect '.services.worker.environment.GOMEMLIMIT' 384MiB
expect '.services."archivum-keygen".environment.ARCHIVUM_ARCHIVE_KEY_FILE' /keys/archive.key
# The OAuth apps (#6): web and the CLI get them, empty unless set; the CLI
# also gets the public URL (the redirect URI); the worker gets neither.
for app in MICROSOFT_CLIENT_ID MICROSOFT_CLIENT_SECRET MICROSOFT_TENANT GOOGLE_CLIENT_ID GOOGLE_CLIENT_SECRET; do
	expect ".services.web.environment.ARCHIVUM_OAUTH_$app" ''
	expect ".services.archivum.environment.ARCHIVUM_OAUTH_$app" ''
	expect ".services.worker.environment.ARCHIVUM_OAUTH_$app" null
	expect ".services.worker.environment.KEEPIA_ARCHIVE_OAUTH_$app" null
done
expect '.services.archivum.environment.ARCHIVUM_PUBLIC_URL' 'http://localhost:8080'
printf 'POSTGRES_PASSWORD=pw\nARCHIVUM_IMAP_ALLOWED_NETWORKS=192.168.1.20, fd00:1234::/64\n' > "$work/imap.env"
config "$work/imap.env"
for service in web archivum; do
	expect ".services.$service.environment.ARCHIVUM_IMAP_ALLOWED_NETWORKS" '192.168.1.20, fd00:1234::/64'
done
for prefix in ARCHIVUM_ KEEPIA_ARCHIVE_; do
	printf 'POSTGRES_PASSWORD=pw\n%sOAUTH_GOOGLE_CLIENT_ID=gid\n%sOAUTH_MICROSOFT_TENANT=organizations\n' "$prefix" "$prefix" > "$work/oauth.env"
	config "$work/oauth.env"
	for service in web archivum; do
		expect ".services.\"$service\".environment.ARCHIVUM_OAUTH_GOOGLE_CLIENT_ID" gid
		expect ".services.\"$service\".environment.ARCHIVUM_OAUTH_MICROSOFT_TENANT" organizations
	done
done
config "$work/none.env"
expect '.services.web.environment.ARCHIVUM_DATABASE_URL' 'postgres://mailarchive:pw@postgres:5432/mailarchive?sslmode=disable'
# The fourth level of PUBLIC_URL.
printf 'POSTGRES_PASSWORD=pw\nWEB_PORT=9090\n' > "$work/port.env"
config "$work/port.env"
expect '.services.web.environment.ARCHIVUM_PUBLIC_URL' 'http://localhost:9090'
pairs "$work/none.env" '' '' ''

echo "== names until 1.6 only (a 1.6 .env)"
envfile "$work/old.env" MAIL_ARCHIVE_ old- "$suffixes"
printf 'MAIL_ARCHIVE_IMAGE=img:old\nMAIL_ARCHIVE_VERSION=1.6.0\n' >> "$work/old.env"
pairs "$work/old.env" old- '' old-
for service in $services; do
	expect ".services.\"$service\".image" img:old
done
expect '.services.web.build.args.VERSION' 1.6.0
expect '.services.web.environment.ARCHIVUM_PUBLIC_URL' old-PUBLIC_URL
expect '.services.web.environment.MAIL_ARCHIVE_PUBLIC_URL' old-PUBLIC_URL
expect '.name' mail-archive

echo "== names of 1.7 to 1.10 only (a 1.10 .env)"
envfile "$work/keepia.env" KEEPIA_ARCHIVE_ keepia- "$ksuffixes"
printf 'KEEPIA_ARCHIVE_IMAGE=img:keepia\nKEEPIA_ARCHIVE_VERSION=1.10.0\n' >> "$work/keepia.env"
pairs "$work/keepia.env" '' keepia- keepia-
for service in $services; do
	expect ".services.\"$service\".image" img:keepia
done
expect '.services.web.build.args.VERSION' 1.10.0
expect '.services.web.environment.ARCHIVUM_PUBLIC_URL' keepia-PUBLIC_URL
expect '.services.web.environment.ARCHIVUM_SMTP_MICROSOFT_NETWORKS' keepia-SMTP_MICROSOFT_NETWORKS
expect '.name' mail-archive

echo "== new names only"
envfile "$work/new.env" ARCHIVUM_ new- "$ksuffixes"
printf 'ARCHIVUM_IMAGE=img:new\nARCHIVUM_VERSION=1.11.0\n' >> "$work/new.env"
pairs "$work/new.env" '' '' new-
for service in $services; do
	expect ".services.\"$service\".image" img:new
done
expect '.services.web.build.args.VERSION' 1.11.0
expect '.services.web.environment.ARCHIVUM_PUBLIC_URL' new-PUBLIC_URL

echo "== all three names, different values"
# Compose passes all of them; the app refuses to start
# (compose-smoke-test.sh).
envfile "$work/all.env" MAIL_ARCHIVE_ old- "$suffixes"
envfile "$work/all-keepia.env" KEEPIA_ARCHIVE_ keepia- "$ksuffixes"
envfile "$work/all-new.env" ARCHIVUM_ new- "$ksuffixes"
grep -hv '^POSTGRES_PASSWORD=' "$work/all-keepia.env" "$work/all-new.env" >> "$work/all.env"
printf 'MAIL_ARCHIVE_IMAGE=img:old\nKEEPIA_ARCHIVE_IMAGE=img:keepia\nARCHIVUM_IMAGE=img:new\n' >> "$work/all.env"
printf 'MAIL_ARCHIVE_VERSION=1.6.0\nKEEPIA_ARCHIVE_VERSION=1.10.0\nARCHIVUM_VERSION=1.11.0\n' >> "$work/all.env"
pairs "$work/all.env" old- keepia- new-
expect '.services.web.image' img:new
expect '.services.web.build.args.VERSION' 1.11.0

echo "== the two old generations, different values"
# The newer old name wins as the effective value; both are passed raw.
envfile "$work/two.env" MAIL_ARCHIVE_ old- "$suffixes"
grep -v '^POSTGRES_PASSWORD=' "$work/all-keepia.env" >> "$work/two.env"
printf 'MAIL_ARCHIVE_IMAGE=img:old\nKEEPIA_ARCHIVE_IMAGE=img:keepia\n' >> "$work/two.env"
pairs "$work/two.env" old- keepia- keepia-
expect '.services.web.image' img:keepia

echo "== the worker gets no secret key"
for env in old keepia new; do
	config "$work/$env.env"
	get '.services.worker.environment | keys[]' > "$work/keys"
	if grep -Eq '^(ARCHIVUM|KEEPIA_ARCHIVE|MAIL_ARCHIVE)_SECRET_KEY' "$work/keys"; then
		fail "the worker gets the secret key ($env): $(grep -E '_SECRET_KEY' "$work/keys" | tr '\n' ' ')"
	fi
done

# names <project> <volume> <database>: the project, the database volume, the
# database and its role of the last config, in the postgres service and in
# every database URL; the healthcheck asks the container for its names.
names() {
	expect '.name' "$1"
	expect '.volumes.pgdata.name' "$2"
	expect '.services.postgres.environment.POSTGRES_DB' "$3"
	expect '.services.postgres.environment.POSTGRES_USER' "$3"
	for service in web worker archivum archivum-keys keepia-archive keepia-archive-keys mail-archive mail-archive-keys; do
		expect ".services.\"$service\".environment.ARCHIVUM_DATABASE_URL" "postgres://$3:pw@postgres:5432/$3?sslmode=disable"
	done
	# shellcheck disable=SC2016 # the container's variables, not the shell's
	expect '.services.postgres.healthcheck.test[1]' 'pg_isready -U "$${POSTGRES_USER}" -d "$${POSTGRES_DB}"'
}

echo "== project, volume and database names"
# An installation from before 1.7: its .env has neither line, under any
# generation of variable names.
for env in old keepia new; do
	config "$work/$env.env"
	names mail-archive mail-archive_pgdata mailarchive
done
# An installation of 1.7 to 1.10: the two name lines of that .env.example,
# with the variables of 1.10 or renamed to the new ones.
for prefix in KEEPIA_ARCHIVE_ ARCHIVUM_; do
	cp "$work/keepia.env" "$work/keepia-names.env"
	printf 'COMPOSE_PROJECT_NAME=keepia-archive\n%sDB_NAME=keepia_archive\n' "$prefix" >> "$work/keepia-names.env"
	config "$work/keepia-names.env"
	names keepia-archive keepia-archive_pgdata keepia_archive
done
# The .env.example of 1.10.0, as the bundle in scripts/testdata has it.
sed 's/^POSTGRES_PASSWORD=.*/POSTGRES_PASSWORD=pw/' "$repo/scripts/testdata/bundle-v1.10.0/keepia-archive/.env.example" > "$work/example110.env"
config "$work/example110.env"
names keepia-archive keepia-archive_pgdata keepia_archive
# A new installation: .env.example as it is, with its two name lines.
grep -qx 'COMPOSE_PROJECT_NAME=archivum' "$repo/.env.example" || fail ".env.example does not set COMPOSE_PROJECT_NAME=archivum"
grep -qx 'ARCHIVUM_DB_NAME=archivum' "$repo/.env.example" || fail ".env.example does not set ARCHIVUM_DB_NAME=archivum"
sed 's/^POSTGRES_PASSWORD=.*/POSTGRES_PASSWORD=pw/' "$repo/.env.example" > "$work/example.env"
config "$work/example.env"
names archivum archivum_pgdata archivum
# Both database names set: the new one wins (as for every variable).
printf 'POSTGRES_PASSWORD=pw\nKEEPIA_ARCHIVE_DB_NAME=keepia_archive\nARCHIVUM_DB_NAME=archivum\nCOMPOSE_PROJECT_NAME=archivum\n' > "$work/dbboth.env"
config "$work/dbboth.env"
names archivum archivum_pgdata archivum
# The opt-in of "Rename the Compose project" (docs/guide/operations.md): the
# new project with the old volume and the old database, the volume under its
# new or its old variable name.
for prefix in ARCHIVUM_ KEEPIA_ARCHIVE_; do
	cp "$work/old.env" "$work/optin.env"
	printf 'COMPOSE_PROJECT_NAME=archivum\n%sPGDATA_VOLUME=mail-archive_pgdata\n' "$prefix" >> "$work/optin.env"
	config "$work/optin.env"
	names archivum mail-archive_pgdata mailarchive
	cp "$work/keepia.env" "$work/optin.env"
	printf 'COMPOSE_PROJECT_NAME=archivum\n%sPGDATA_VOLUME=keepia-archive_pgdata\n%sDB_NAME=keepia_archive\n' "$prefix" "$prefix" >> "$work/optin.env"
	config "$work/optin.env"
	names archivum keepia-archive_pgdata keepia_archive
done
# -p names the project and with it the volume: another, empty database,
# which the start-up guard refuses next to the archive's messages.
config "$work/old.env" -p other
names other other_pgdata mailarchive

echo "compose env test passed"
