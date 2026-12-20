#!/bin/sh
# Prints the head of a release's notes, in Markdown: the image line, new
# installation and upgrade. The release workflow passes it to `gh release
# create --notes-file`, which appends the notes generated from the pull
# requests (.github/release.yml). For the first release from a repository
# without vX.Y.Z tags (the public repository with a fresh history, #672) it
# adds a paragraph on the move and the licence.
#
# Usage: scripts/release-notes.sh VERSION IMAGE LAST BASE
#   VERSION  X.Y.Z, for example 1.7.2
#   IMAGE    for example ghcr.io/pklnx/archivum
#   LAST     the last version (scripts/next-version.sh last)
#   BASE     the tag the notes start from (scripts/next-version.sh base);
#            the move paragraph is printed when it is not a vX.Y.Z tag
set -eu

if [ $# -ne 4 ]; then
	echo "usage: release-notes.sh VERSION IMAGE LAST BASE" >&2
	exit 2
fi
version=$1 image=$2 last=$3 base=$4
minor=${version%.*} major=${version%%.*}
ops=https://github.com/pklnx/archivum/blob/main/docs/guide/operations.md
download=https://github.com/pklnx/archivum/releases/download/v$version

# BASE is a vX.Y.Z tag: the repository has released from here before. The
# case rejects newlines, which grep would treat as separate lines.
first=yes
case $base in
'' | *[!v0-9.]*) ;;
*)
	if printf '%s\n' "$base" | grep -Eq '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'; then
		first=
	fi
	;;
esac
if [ -n "$first" ] && [ -z "$last" ]; then
	echo "release-notes: no vX.Y.Z tag and no last version; .github/previous-release names it" >&2
	exit 2
fi

cat << EOF
Image: \`$image:$version\` (linux/amd64, linux/arm64), also tagged \`$minor\`, \`$major\` and \`latest\`.

**New installation:** the image is private, so log in once with \`docker login ghcr.io\` ([Log in to ghcr.io]($ops#log-in-to-ghcrio)); download the bundle without an account with \`curl -fsSL --remote-name-all $download/archivum.tar.gz $download/SHA256SUMS\`, or with GitHub CLI with \`gh release download v$version --repo pklnx/archivum --pattern archivum.tar.gz --pattern SHA256SUMS\`; check it with \`sha256sum -c --ignore-missing SHA256SUMS\` (it also lists \`keepia-archive.tar.gz\` and \`mail-archive.tar.gz\`, the same bundle under its old names), extract it and follow \`README.txt\` or the [getting started guide](https://github.com/pklnx/archivum/blob/main/docs/guide/getting-started.md).

**Upgrade:** back up, log in to ghcr.io if this machine has no login yet, and in your installation directory download the bundle as above (\`gh release download\` with \`--clobber\`), check it the same way and extract it there with \`tar -xzf archivum.tar.gz --strip-components=1\` (it keeps \`.env\` and \`data/\`), then \`./archivum migrate\` and \`docker compose up -d web\`. Read the database migrations and breaking changes below first; see [Upgrades]($ops#upgrades). An installation of 1.10 or older (keepia Archive) reads [Upgrading from keepia Archive]($ops#upgrading-from-keepia-archive) first; among other things, the image is now \`$image\`, and the login to ghcr.io needs an account that may read it.
EOF

[ -n "$first" ] || exit 0

# The first release from a repository without vX.Y.Z tags: where the older
# releases are, and the licence from this version on (NOTICE).
cat << EOF

**First release from the public repository.** The source code moved to a new public repository with a fresh history, so the releases up to and including $last are not on this releases page; their images stay on ghcr.io (\`ghcr.io/keepia/archive\` 1.7.0 and 1.7.1, \`ghcr.io/pklnx/mail-archive\` up to 1.6.3). From this version on, keepia Archive is licensed under the PolyForm Strict License 1.0.0 (see \`LICENSE\` and \`NOTICE\`, also in the bundle). Versions up to and including 1.7.1 were released under the MIT License, and whoever received them under it keeps those rights. An upgrade as above needs no other change: the image is still \`$image\` and still private, so the login to ghcr.io stays.
EOF
