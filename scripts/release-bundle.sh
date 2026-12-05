#!/bin/sh
# Builds the Docker Compose bundle of a release: docker-compose.yml with the
# image of this version instead of a local build, .env.example, the ./ka
# wrapper (and ./ma, its old name), LICENSE, NOTICE and a README, in
# keepia-archive/ inside OUTDIR/keepia-archive.tar.gz. The same files go into
# mail-archive/ inside OUTDIR/mail-archive.tar.gz, the bundle's old name
# (until 2.0), so that an upgrade as documented before 1.7 keeps working.
# OUTDIR/SHA256SUMS covers both.
#
# Usage: scripts/release-bundle.sh VERSION OUTDIR [IMAGE]
#   VERSION  X.Y.Z, for example 1.0.0
#   IMAGE    default ghcr.io/keepia/archive
set -eu

version=${1:?usage: release-bundle.sh VERSION OUTDIR [IMAGE]}
out=${2:?usage: release-bundle.sh VERSION OUTDIR [IMAGE]}
image=${3:-ghcr.io/keepia/archive}
# The case rejects newlines, which grep would treat as separate lines.
case $version in
'' | *[!0-9.]*) bad=1 ;;
*) bad= ;;
esac
if [ -n "$bad" ] || ! printf '%s\n' "$version" | grep -Eq '^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'; then
	echo "not a release version (X.Y.Z): $version" >&2
	exit 2
fi

repo=$(cd "$(dirname "$0")/.." && pwd)
mkdir -p "$out"
out=$(cd "$out" && pwd)
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
dir=$stage/keepia-archive
mkdir "$dir"

# The services pull the released image; the build sections go. A build
# section is the "build:" line of a service and the lines indented deeper.
# The top-level secrets section (the build secret) goes with them: it is the
# "secrets:" line and the lines indented below it. A blank line is printed
# only before a kept line, so the removed section leaves none at the end.
{
	echo "# keepia-archive $version: https://github.com/keepia/archive/releases/tag/v$version"
	echo "# Upgrade: in this directory, extract a newer release's keepia-archive.tar.gz"
	echo "# with --strip-components=1 (it keeps .env and data/), then ./ka migrate and"
	echo "# docker compose up -d web (web worker with the worker profile on)."
	echo "#"
	awk '
		/^    build:/ { skip = 1; next }
		skip && /^      / { next }
		/^secrets:/ { top = 1; next }
		top && /^[ #]/ { next }
		{ skip = 0; top = 0 }
		/^$/ { blank++; next }
		{ for (; blank > 0; blank--) print ""; print }
	' "$repo/docker-compose.yml" |
		sed -e "s|\${KEEPIA_ARCHIVE_IMAGE:-\${MAIL_ARCHIVE_IMAGE:-keepia-archive:local}}|\${KEEPIA_ARCHIVE_IMAGE:-\${MAIL_ARCHIVE_IMAGE:-$image:$version}}|" \
			-e 's| (image built by ./ka)||'
} > "$dir/docker-compose.yml"
# Every image line names the released image, under the new variable with
# the old one (until 1.6) as its fallback.
if grep -q 'build:' "$dir/docker-compose.yml" || grep -q 'keepia-archive:local' "$dir/docker-compose.yml" ||
	grep -q 'secrets:\|NODE_AUTH_TOKEN' "$dir/docker-compose.yml" ||
	! grep -qF "image: \${KEEPIA_ARCHIVE_IMAGE:-\${MAIL_ARCHIVE_IMAGE:-$image:$version}}" "$dir/docker-compose.yml"; then
	echo "could not rewrite docker-compose.yml" >&2
	exit 1
fi

cp "$repo/.env.example" "$dir/.env.example"
cp "$repo/docker-compose.smtp.yml" "$dir/docker-compose.smtp.yml"
cp "$repo/docker-compose.smtp25.yml" "$dir/docker-compose.smtp25.yml"
cp "$repo/ka" "$dir/ka"
cp "$repo/ma" "$dir/ma"
cp "$repo/LICENSE" "$dir/LICENSE"
cp "$repo/NOTICE" "$dir/NOTICE"
chmod 0755 "$dir/ka" "$dir/ma"
cat > "$dir/README.txt" <<EOF
keepia Archive $version

Image:   $image:$version (linux/amd64, linux/arm64)
Docs:    https://github.com/keepia/archive/tree/main/docs
Release: https://github.com/keepia/archive/releases/tag/v$version

The image is private. Log in to ghcr.io once on this machine, with a GitHub
personal access token (classic) with only the scope read:packages as the
password; never put the token into .env or another file here:
  docker login ghcr.io -u <github-user>

First start:
  cp .env.example .env     # set POSTGRES_PASSWORD and KEEPIA_ARCHIVE_SECRET_KEY
  ./ka migrate             # also makes data/ writable for the container
  ./ka user add NAME --admin
  docker compose up -d web # http://localhost:8080

Upgrade: back up first, then, in this directory, download the newer bundle
and extract it over these files; it keeps .env and data/. The download needs
no account:
  curl -fsSLO https://github.com/keepia/archive/releases/latest/download/keepia-archive.tar.gz
  curl -fsSLO https://github.com/keepia/archive/releases/latest/download/SHA256SUMS
or, with GitHub CLI (logged in with gh auth login):
  gh release download --repo keepia/archive --pattern keepia-archive.tar.gz --pattern SHA256SUMS --clobber
Then check and extract it (SHA256SUMS also lists mail-archive.tar.gz, the
same bundle under its old name, hence --ignore-missing):
  sha256sum -c --ignore-missing SHA256SUMS && tar -xzf keepia-archive.tar.gz --strip-components=1
  ./ka migrate
  docker compose up -d web          # web worker with COMPOSE_PROFILES=worker

Optional worker service for background jobs (attachment text) with its own
memory limit: COMPOSE_PROFILES=worker and WEB_JOB_WORKERS=0 in .env.

Journaling over SMTP with login (KEEPIA_ARCHIVE_SMTP_AUTH=required): the
certificate is mounted by docker-compose.smtp.yml; set
COMPOSE_FILE=docker-compose.yml:docker-compose.smtp.yml in .env.
Exchange Online journal reports (KEEPIA_ARCHIVE_SMTP_MICROSOFT_NETWORKS)
arrive on port 25, published by docker-compose.smtp25.yml.
EOF

# The bundle under its old name: the same files in mail-archive/.
cp -Rp "$dir" "$stage/mail-archive"

# Numeric owner 0/0, not the build machine's user.
for name in keepia-archive mail-archive; do
	tar -C "$stage" --owner=0 --group=0 --numeric-owner -czf "$out/$name.tar.gz" "$name"
done
(cd "$out" && sha256sum keepia-archive.tar.gz mail-archive.tar.gz > SHA256SUMS)
echo "$out/keepia-archive.tar.gz"
echo "$out/mail-archive.tar.gz"
