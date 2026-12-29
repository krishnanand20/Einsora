# 0048. Publish the container images, and pin them by digest

- **Status:** Proposed (roadmap Phase 1; the workflow is built and rehearsed against a local registry, and nothing is published yet)
- **Date:** 2026-12-29
- **Deciders:** Krishnanand
- **Builds on:** ADR-0018 (the `docker` driver), ADR-0022 (llama.cpp), ADR-0023 (releases and their signatures)

> **Amended by [ADR-0049](0049-downloads-dont-count-as-being-stuck.md) (2026-12-29):** a download no longer fails for taking
> longer than 30 minutes, so vLLM's image needn't be downloaded beforehand on a slow line.

## Context

On Linux, notebooks and endpoints run in containers from images that this repository defines
(`images/containers/`). The catalog names them at `ghcr.io/krishnanand20/…`, but they've never been
published: whoever installs Einsora on Linux has to clone the repository and build them first. Without that,
the first notebook fails, so "install to first notebook in 10 minutes" isn't true there. On a Mac nothing's missing.

What we know:

- The `docker` driver already pulls an image that isn't on the machine, and shows that in the timeline.
- Both notebook variants and both llama.cpp ones build for amd64 and arm64, from bases pinned by digest and Python
  packages pinned by hash. GitHub has free runners of both kinds for public repositories.
- vLLM's own image is a 12.5 GB download. Ours added one Python package to it, `boto3`, for models on S3, which vLLM's
  has by itself since at least v0.11.0.

## Decision

**A workflow of its own publishes them to GitHub's registry (GHCR).** `images.yml` builds each image on a runner of its
own architecture, so nothing is emulated. A change to them is built and checked, for all variants, and publishes nothing.
Publishing is started by hand, on `main` only. Each image goes to the registry without a name first; that very copy
is started and checked; and once all are, they get their names, one for both architectures.

**A published version never changes.** Each image has its version in a `VERSION` file beside its Dockerfile. The workflow
publishes versions that aren't there yet, and refuses to replace one that is, or that it can't tell about.

**The catalog names only what's published, by version and digest** (`…:0.2.0@sha256:…`). So a machine runs exactly
the image that was tested, whatever happens to the name later. Changing an image takes two commits: its new version,
and, once that's published, the catalog. A check asks
the registries, without signing in, for every image the catalog names by digest. Until the first are published, the catalog names ours without a digest.

**They're signed as releases are:** with Sigstore, by the workflow's own identity, so there's no key to
leak. Each has a list of its contents (SBOM) and a record of how it was built.

**vLLM's image is used as it is, by digest,** instead of a copy of 12.5 GB. Ours is gone.

## Consequences

- A fresh Linux machine needs Docker and `einsora`, and nothing from this repository.
- The first notebook on a machine downloads its image: 0.4 GB for CPUs (measured on arm64), and several GB for
  NVIDIA. The timeline says that it's downloading.
- vLLM's is 12.5 GB. A start that isn't ready within 30 minutes fails, so on a line slower than about 60 Mbit/s it has to be
  downloaded beforehand, until downloads stop counting against that limit (roadmap).
- GHCR makes a new package private. Making each public is one step by the repository's owner, once. Until then, only
  those who sign in as the owner can pull it.
- Old images don't get security fixes. A new version is a build, a publish, and a catalog change; how often is up to
  whoever maintains them.
- vLLM's image comes from Docker Hub, which limits anonymous downloads (enough for a person, but a lab behind one address
  may hit it), and what's in it is up to vLLM. The digest keeps it from changing under us.
- GitHub could limit or charge for GHCR one day. The names are in one file, so moving means publishing elsewhere and
  changing the catalog.

## Alternatives considered

- **Build on the user's machine at first use:** slow, needs the network for hundreds of packages, and fails in many
  more ways than a download.
- **Publish with each release:** most releases change no image, and each would add gigabytes that differ in nothing.
- **Docker Hub for ours too:** limits anonymous downloads, and needs an account and a token to guard.
- **Tags without digests:** shorter, but whoever can publish could change what every machine runs.
- **Jupyter's own images for notebooks:** larger, and their packages differ from the pinned ones on Macs, so the
  same notebook could behave differently on each.
