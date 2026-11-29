#!/bin/sh
# ma: the old name of ./ka, kept until 2.0 so that scripts and cron jobs keep working.
echo "note: ./ma is now ./ka; ./ma keeps working until 2.0" >&2
exec "$(dirname "$0")/ka" "$@"
