#!/bin/sh
# Builds einsora-vz (ADR-0047), the small Swift program that runs VMs on Macs, into
# ../embedded, from where it's built into einsora for macOS. `make vz-helper` runs this, and so do the
# Homebrew formula and the release workflow's macOS job. The signature is ad hoc: it only has to carry
# Apple's virtualization entitlement, without which macOS refuses to run VMs.
set -eu

here=$(cd "$(dirname "$0")" && pwd)
out="$here/../embedded/einsora-vz"
[ "$(uname -s)" = Darwin ] || { echo "einsora-vz can be built only on a Mac" >&2; exit 2; }
xcode-select -p >/dev/null 2>&1 || { echo "building einsora-vz needs Apple's command line tools: xcode-select --install" >&2; exit 2; }

# What it's built with, for the log: another version of these gives a file with other bytes.
echo "einsora-vz: $(swiftc --version 2>/dev/null | head -n 1), macOS SDK $(xcrun --sdk macosx --show-sdk-version)"

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
swiftc -O -swift-version 5 -target arm64-apple-macos14.0 -module-name einsora_vz -o "$tmp/einsora-vz" "$here/main.swift"
strip "$tmp/einsora-vz"
codesign --sign - --force --options runtime --identifier com.einsora.vz --entitlements "$here/entitlements.plist" "$tmp/einsora-vz"
"$tmp/einsora-vz" check || echo "note: $(uname -n | cut -d. -f1) can't run VMs itself; the helper is built all the same" >&2
mv "$tmp/einsora-vz" "$out"
