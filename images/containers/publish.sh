#!/bin/sh
# Gives the images that .github/workflows/images.yml built their names and versions, for both architectures
# at once, and signs them (ADR-0048). It never replaces a version that's there: only one with the very same
# images, left unsigned by a run that failed, is taken up again.
#   sh images/containers/publish.sh <directory with <image>-<variant>-<arch>/<arch>, each holding a digest>
set -eu
mkdir -p "$1" # there's none if every version was there already
built=$(cd "$1" && pwd)
cd "$(dirname "$0")/../.."
repo=${EINSORA_IMAGE_REPO:-ghcr.io/krishnanand20}
summary=${GITHUB_STEP_SUMMARY:-/dev/stdout}
us=https://github.com/krishnanand20/Einsora/.github/workflows/images.yml@refs/heads/main
fail() {
	echo "$1" >&2
	exit 1
}
for image in pytorch-notebook llama-endpoint; do
	version=$(cat "images/containers/$image/VERSION")
	for variant in cpu cuda; do
		name=$repo/einsora-$image tag=$version
		[ "$variant" = cpu ] || tag=$tag-$variant
		one=$built/$image-$variant-amd64/amd64 other=$built/$image-$variant-arm64/arm64
		if [ ! -e "$one" ] && [ ! -e "$other" ]; then
			cosign verify --certificate-identity "$us" --certificate-oidc-issuer https://token.actions.githubusercontent.com "$name:$tag" > /dev/null ||
				fail "couldn't check that this workflow signed $name:$tag, which this run didn't build. If it's published without a signature, re-run the failed jobs of the run that published it, or give it a new VERSION"
			echo "- \`$name:$tag\` was there already" >> "$summary"
			continue
		fi
		if [ ! -e "$one" ] || [ ! -e "$other" ]; then
			fail "$name:$tag was built for one architecture only: start a new run"
		fi
		amd64=$(cat "$one")
		arm64=$(cat "$other")
		create() { docker buildx imagetools create -t "$name:$tag" "$@" "$name@$amd64" "$name@$arm64"; }
		ours=$(create --dry-run | jq -eS .manifests)

		case $(sh images/containers/published.sh "$name:$tag") in
		no) create ;;
		yes) ;; # by an earlier try of this run, or it's another image, which is refused below
		*) fail "can't tell whether $name:$tag is published, so it's left alone: re-run the failed jobs" ;;
		esac

		# What's signed is what was built and checked, whatever the name stands for by now.
		digest=$(docker buildx imagetools inspect --format '{{json .Manifest}}' "$name:$tag" | jq -er .digest)
		theirs=$(docker buildx imagetools inspect --raw "$name@$digest" | jq -eS .manifests)
		[ "$theirs" = "$ours" ] || fail "$name:$tag is published, and it's another image. If this one has changed, give it a new VERSION; if not, start a new run"
		cosign sign --yes "$name@$digest"
		echo "- \`$name:$tag@$digest\` is new" >> "$summary"
	done
done
