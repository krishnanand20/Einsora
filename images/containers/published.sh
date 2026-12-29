#!/bin/sh
# Says whether an image name, with its version, is in its registry:
#   yes
#   no
#   denied   the registry won't say, as GitHub's doesn't for a package that isn't there yet
#   unknown  the registry didn't answer, in three tries
#   sh images/containers/published.sh ghcr.io/krishnanand20/einsora-pytorch-notebook:0.2.0
set -eu
for pause in 2 5 0; do
	if said=$(docker buildx imagetools inspect --raw "$1" 2>&1); then
		echo yes
		exit
	elif echo "$said" | grep -q ': not found$'; then
		echo no
		exit
	elif echo "$said" | grep -Eq '40[13] (Unauthorized|Forbidden)|: denied|insufficient_scope'; then
		echo "$said" >&2
		echo denied
		exit
	fi
	sleep "$pause"
done
echo "$said" >&2
echo unknown
