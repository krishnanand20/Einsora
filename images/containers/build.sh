#!/bin/sh
# Builds one of the container images for this machine's own architecture, and checks it (ADR-0048):
#   sh images/containers/build.sh pytorch-notebook cpu
#   sh images/containers/build.sh llama-endpoint cuda
# It's tagged with its version, as in images/catalog.yaml, on this machine only.
#
# Publishing is for .github/workflows/images.yml, which adds "push": the image goes to the registry without
# a tag, so nobody gets it yet, that very copy is checked, and its digest is the last line printed.
set -eu
image=$1 variant=$2 push=${3:-}
cd "$(dirname "$0")/../.."
dir=images/containers/$image
[ -f "$dir/Dockerfile" ] || { echo "there's no image $image" >&2; exit 1; }
case $variant in
cpu) suffix='' ;;
cuda) suffix=-cuda ;;
*) echo "the variant is cpu or cuda" >&2; exit 1 ;;
esac
version=$(cat "$dir/VERSION")
revision=$(git rev-parse HEAD)
docker buildx version > /dev/null 2>&1 ||
	{ echo "building needs Docker's buildx: install docker-buildx (Ubuntu's Docker) or docker-buildx-plugin (Docker's own packages)" >&2; exit 1; }
name=${EINSORA_IMAGE_REPO:-ghcr.io/krishnanand20}/einsora-$image

set -- -f "$dir/Dockerfile" --build-arg "VARIANT=$variant" \
	--label "org.opencontainers.image.title=einsora-$image" \
	--label "org.opencontainers.image.version=$version$suffix" \
	--label "org.opencontainers.image.revision=$revision" \
	--label org.opencontainers.image.source=https://github.com/krishnanand20/Einsora \
	--label org.opencontainers.image.documentation=https://github.com/krishnanand20/Einsora/blob/main/images/README.md
if [ "$push" != push ]; then
	docker build "$@" -t "$name:$version$suffix" .
	exec sh images/containers/check.sh "$name:$version$suffix" "$image" "$variant"
fi

# A builder of a pinned version. It adds a list of what's in the image, and a record of how it was built.
buildkit=moby/buildkit:v0.35.2@sha256:806a47f64ca083ba5729962932a9a5221cce2caf09948e20e671161835091f0c
scanner=docker/buildkit-syft-scanner:1.13.0@sha256:a190379321cf51fba8c284a1834555b55e7bf58d577d574db23370461defc430
docker buildx create --name einsora --driver docker-container --driver-opt "image=$buildkit" >&2
result=$(mktemp)
docker buildx build --builder einsora "$@" --sbom="generator=$scanner" --provenance=mode=max \
	--output "type=image,name=$name,push-by-digest=true,name-canonical=true,push=true" --metadata-file "$result" . >&2
digest=$(jq -er '."containerimage.digest"' "$result")
docker buildx rm einsora >&2 # its copy of the image takes up as much disk as the one that's checked next
sh images/containers/check.sh "$name@$digest" "$image" "$variant" >&2
echo "$digest"
