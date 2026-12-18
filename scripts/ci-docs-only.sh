#!/bin/sh
# Reads changed paths on stdin, one per line. Exits 0 only if there is at
# least one path and every path is documentation: docs/*, .claude/* or *.md
# (a case pattern, so `*` also matches across `/`). Docs files that tests read
# are not documentation here: docs/public/*, docs/package.json, BRAND-ASSETS.md
# and README.md (web/src/brandAssets.test.ts), docs/guide/journaling.md
# (web/src/journalSetup.test.ts) and docs/guide/audit-log.md
# (web/src/auditLog.test.ts, internal/store/groups_test.go); scripts/ci-docs-only-test.sh fails when a
# test names another such file. An empty list or any other path exits 1, so
# the caller fails closed and runs every job.
set -eu

n=0
while IFS= read -r path; do
	[ -n "$path" ] || continue
	case $path in
	docs/public/* | docs/package.json | docs/guide/journaling.md | docs/guide/audit-log.md | BRAND-ASSETS.md | README.md) exit 1 ;;
	docs/* | .claude/* | *.md) n=$((n + 1)) ;;
	*) exit 1 ;;
	esac
done
[ "$n" -gt 0 ]
