#!/bin/sh
# Checks that anyone can download every container image that the catalogs name by digest, for amd64 and arm64:
# that the digest is right, and that the image isn't private (ADR-0048). It only asks the registries; nothing is
# downloaded. Run it signed out of them, or a private image passes.
#   sh images/containers/pullable.sh [catalog...]
set -eu
if [ $# = 0 ]; then
	cd "$(dirname "$0")/../.."
	set -- images/catalog.yaml deploy/catalog.yaml
fi

# With a digest, a registry ignores the version beside it, so both have to be complete to be checked at all.
refs=$(cat "$@" | grep -Eo '[^ "]*@sha256[^ "]*' | sort -u)
[ -n "$refs" ] || { echo "no image is named by digest in $*" >&2; exit 1; }

# ask <arguments of imagetools inspect> prints the answer, after three tries at most.
ask() {
	for pause in 2 5 0; do
		if docker buildx imagetools inspect "$@"; then
			return
		fi
		sleep "$pause"
	done
	return 1
}

failed=0
wrong() {
	echo "$1" >&2
	failed=1
}
for ref in $refs; do
	if ! echo "$ref" | grep -Eqx '[a-z0-9][a-z0-9./_-]*:[A-Za-z0-9._-]+@sha256:[0-9a-f]{64}'; then
		wrong "$ref isn't a name, a version, and a whole digest"
		continue
	fi
	platforms=$(ask --raw "$ref" | jq -r '.manifests[]?.platform | "\(.os)/\(.architecture)"') || platforms=''
	if ! echo "$platforms" | grep -qx linux/amd64 || ! echo "$platforms" | grep -qx linux/arm64; then
		wrong "$ref can't be downloaded for both amd64 and arm64"
		continue
	fi
	# Our versions never change, so each has one digest. Others may publish theirs again.
	case $ref in
	*/einsora-*)
		digest=$(ask --format '{{json .Manifest}}' "${ref%@*}" | jq -r .digest) || digest=''
		if [ "$digest" != "${ref#*@}" ]; then
			wrong "$ref has the wrong digest: that version's is ${digest:-unknown}"
			continue
		fi
		;;
	esac
	echo "$ref is there"
done
exit "$failed"
