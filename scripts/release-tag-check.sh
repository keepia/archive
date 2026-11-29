#!/bin/sh
# Checks that the tag vVERSION does not exist in REPOSITORY yet. The release
# workflow runs it in "Tag and release do not exist yet", before anything is
# built or pushed. The tag is looked up through the GitHub API with gh and
# the job's token (GH_TOKEN), not with git: the checkout keeps no
# credentials (persist-credentials: false), and the lookup must not depend
# on what git can reach without them (#662). matching-refs is a prefix
# match (v1.7.0
# also finds v1.7.0-rc1 and v1.7.01), so only refs/tags/vVERSION itself
# counts; all pages are read. An API error, an answer that is no array of
# refs, or a ref outside that prefix means the tag could not be checked.
#
# Usage: scripts/release-tag-check.sh REPOSITORY VERSION
#   REPOSITORY  OWNER/NAME, for example keepia/archive
#   VERSION     X.Y.Z
# Exits 0 if the tag does not exist, 1 if it exists or could not be checked
# (the message on stderr says which), 2 on wrong arguments.
set -eu

if [ $# -ne 2 ]; then
	echo "usage: release-tag-check.sh REPOSITORY VERSION" >&2
	exit 2
fi
repo=$1 version=$2
case $repo in
*[!A-Za-z0-9._/-]* | */*/* | /* | */) echo "not a repository: $repo" >&2; exit 2 ;;
*/*) ;;
*) echo "not a repository: $repo" >&2; exit 2 ;;
esac
if ! printf '%s\n' "$version" | grep -qxE '[0-9]+\.[0-9]+\.[0-9]+'; then
	echo "not a release version: $version" >&2
	exit 2
fi
tag=v$version

# gh prints an API error to stderr and exits non-zero; with --jq, an answer
# that is no array of objects also makes it exit non-zero.
if ! refs=$(gh api --paginate "repos/$repo/git/matching-refs/tags/$tag" --jq '.[].ref' 2>&1); then
	echo "could not check for tag $tag: $refs" >&2
	exit 1
fi
[ -n "$refs" ] || exit 0
while IFS= read -r ref; do
	case $ref in
	"refs/tags/$tag")
		echo "tag $tag exists; set the version input" >&2
		exit 1
		;;
	"refs/tags/$tag"?*) ;;
	*)
		echo "could not check for tag $tag: unexpected answer: $refs" >&2
		exit 1
		;;
	esac
done << EOF
$refs
EOF
