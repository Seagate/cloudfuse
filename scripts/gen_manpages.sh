#!/bin/sh
set -e
rm -rf manpages
mkdir manpages
go run . man --output-location="manpages"

# cfusemon uses the standard flag package, so generate its page from --help.
# It runs via PATH so the usage text shows "cfusemon" rather than a temp path,
# and SOURCE_DATE_EPOCH keeps the page date reproducible.
tmpdir=$(mktemp -d)
trap 'rm -rf "$tmpdir"' EXIT
go build -o "$tmpdir/cfusemon" ./tools/health-monitor
version=$("$tmpdir/cfusemon" --version | sed 's/^health-monitor version /cfusemon /')
PATH="$tmpdir:$PATH" SOURCE_DATE_EPOCH=$(git log -1 --format=%ct HEAD) help2man \
	--no-info --no-discard-stderr \
	--name="monitor cloudfuse health and resource usage" \
	--version-string="$version" \
	--output=manpages/cfusemon.1 \
	cfusemon

find manpages -name "*.1" -exec gzip -9n {} \;
find manpages -name "*.1" -exec touch -t 197001010000 {} \;
