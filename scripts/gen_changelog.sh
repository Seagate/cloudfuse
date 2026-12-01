#!/bin/sh
set -eu

# Generate a deterministic chglog-format changelog.yml for the Linux packages.
# Only commits since the previous release tag are included; the full history is
# published in the GitHub release notes.
#
# Usage: gen_changelog.sh <version> [previous-tag]

version="$1"
previous_tag="${2:-}"

# Match the version-release nFPM writes into the rpm header (prerelease uses
# "~" with "-" replaced by "_", and the release defaults to 1) so the changelog
# version agrees with the package version.
base="${version%%-*}"
prerelease=""
if [ "$base" != "$version" ]; then
	prerelease="~$(printf '%s' "${version#*-}" | tr '-' '_')"
fi
package_version="${base}${prerelease}-1"

if [ -n "$previous_tag" ]; then
	set -- "${previous_tag}..HEAD"
else
	set -- --max-count=1 HEAD
fi

date=$(TZ=UTC0 git log -1 --format=%cd --date=format-local:%Y-%m-%dT%H:%M:%SZ HEAD)

# JSON is valid YAML, and jq handles escaping of arbitrary commit subjects.
git log --no-merges --format='%H%x1f%s' "$@" |
	jq -Rn \
		--arg version "$package_version" \
		--arg date "$date" \
		--arg packager "Seagate Technology <cloudfuse@seagate.com>" \
		--arg fallback "Release $version" \
		'def clip: if length > 72 then .[0:69] + "..." else . end;
		[inputs | split("\u001f") | {commit: .[0], note: (.[1] | clip)}]
		| if length == 0 then [{note: $fallback}] else . end
		| [{
			semver: $version,
			date: $date,
			packager: $packager,
			deb: {urgency: "medium", distributions: ["stable"]},
			changes: .
		}]' \
		>changelog.yml
