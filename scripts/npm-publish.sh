#!/bin/sh
# Publishes the npm packages that `make dist` laid out, in the order of
# publish-order.txt (platforms, then sub2agent, then the alias), skipping
# any NAME@VERSION npm already has, so a failed run can simply be repeated.
#
#   scripts/npm-publish.sh dist/npm [dist-tag]     # dist-tag: latest
#
# The release workflow runs it with npm trusted publishing and adds build
# provenance. The very first release must run it from a maintainer's machine
# after `npm login`: npm trusts a workflow only for packages that exist.
set -eu

dir=${1:?usage: scripts/npm-publish.sh DIST_NPM_DIR [dist-tag]}
tag=${2:-latest}
order="$dir/publish-order.txt"
[ -f "$order" ] || { echo "npm-publish: $order not found (run make dist)" >&2; exit 1; }

# npm can only attest provenance from a CI provider it recognises.
provenance=
[ "${GITHUB_ACTIONS:-}" = true ] && provenance=--provenance

# The list comes in on fd 3: stdin stays the terminal, where npm asks for
# the one-time password of an account with two-factor authentication.
while read -r pkg <&3; do
  [ -n "$pkg" ] || continue
  json="$dir/$pkg/package.json"
  name=$(sed -n 's/^  "name": "\(.*\)",$/\1/p' "$json")
  version=$(sed -n 's/^  "version": "\(.*\)",$/\1/p' "$json")
  [ -n "$name" ] && [ -n "$version" ] || { echo "npm-publish: cannot read name/version from $json" >&2; exit 1; }
  if npm view "$name@$version" version >/dev/null 2>&1; then
    echo "$name@$version is already published"
    continue
  fi
  echo "publishing $name@$version ($tag)"
  (cd "$dir/$pkg" && npm publish --access public --tag "$tag" $provenance)
done 3< "$order"
