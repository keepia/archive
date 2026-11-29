#!/bin/sh
# Checks that IMAGE:VERSION can be pulled with the current Docker login and
# resolves to DIGEST, the digest "Build and push" reported. The image is
# private (also after the move to the public repository, #672), so
# operators pull it after a `docker login ghcr.io`; the release
# workflow runs this after its own `docker login ghcr.io` with the job's
# GITHUB_TOKEN, after "Build and push" and before "Create the release", so a
# release is published only once the registry serves its build under X.Y.Z.
#
# Usage: scripts/release-image-pull.sh IMAGE VERSION DIGEST
#   IMAGE    REGISTRY/REPOSITORY, for example ghcr.io/keepia/archive
#   VERSION  X.Y.Z
#   DIGEST   sha256:<64 hex digits>
# Exits 0 if the registry answers with DIGEST, 1 if it cannot be read or
# answers with another digest (the message says which), 2 on wrong arguments.
set -eu

if [ $# -ne 3 ]; then
	echo "usage: release-image-pull.sh IMAGE VERSION DIGEST" >&2
	exit 2
fi
image=$1 version=$2 digest=$3
case $image in
*[!a-z0-9./_-]* | */ | /* | *//* | [!a-z0-9]*) echo "not an image name: $image" >&2; exit 2 ;;
*/*) ;;
*) echo "not an image name: $image" >&2; exit 2 ;;
esac
if ! printf '%s\n' "$version" | grep -qxE '[0-9]+\.[0-9]+\.[0-9]+'; then
	echo "not a release version: $version" >&2
	exit 2
fi
if ! printf '%s\n' "$digest" | grep -qxE 'sha256:[0-9a-f]{64}'; then
	echo "not an image digest: '$digest'" >&2
	exit 2
fi

# The manifest (an image index for two platforms) with the login's
# credentials, the way `docker compose pull` reads it first.
if ! out=$(docker buildx imagetools inspect "$image:$version" --format '{{json .Manifest}}' 2>&1); then
	echo "cannot pull $image:$version with the workflow's login: $out" >&2
	exit 1
fi
got=$(printf '%s\n' "$out" | jq -r '.digest // empty' 2>/dev/null) || got=
if [ -z "$got" ]; then
	echo "no digest in the manifest of $image:$version: $out" >&2
	exit 1
fi
if [ "$got" != "$digest" ]; then
	echo "$image:$version has digest $got, not the pushed $digest" >&2
	exit 1
fi
echo "$image:$version can be pulled with the login and has digest $digest"
