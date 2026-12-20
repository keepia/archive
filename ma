#!/bin/sh
# ma: the old name of ./archivum (until 1.6), kept until 2.0 so that scripts
# and cron jobs keep working.
echo "note: ./ma is now ./archivum; ./ma keeps working until 2.0" >&2
exec "$(dirname "$0")/archivum" "$@"
