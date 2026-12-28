#!/bin/sh
# Checks the einsora-vz that build.sh made: it's for Apple Silicon, and its signature is valid and
# carries the entitlement to run VMs, and no other. CI and the release workflow run this.
set -eu

helper=$(cd "$(dirname "$0")/../embedded" && pwd)/einsora-vz
[ -s "$helper" ] || { echo "there's no $helper: run make vz-helper" >&2; exit 1; }
[ "$(lipo -archs "$helper")" = arm64 ] || { echo "einsora-vz isn't for Apple Silicon" >&2; exit 1; }
codesign --verify --strict "$helper"
has=$(codesign --display --entitlements - --xml "$helper" 2>/dev/null | plutil -convert json -o - -)
[ "$has" = '{"com.apple.security.virtualization":true}' ] || { echo "einsora-vz has other entitlements than it should: $has" >&2; exit 1; }
echo "einsora-vz is built and signed: $(shasum -a 256 "$helper" | cut -d ' ' -f 1)"
