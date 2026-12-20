# syntax=docker/dockerfile:1
# JupyterLab + PyTorch for notebook workloads (catalog id: pytorch-notebook), for amd64 and arm64, in
# two variants with the same packages and versions:
#   cpu (the default): PyTorch's CPU build;
#   cuda: PyTorch's CUDA 12.8 build, for NVIDIA GPUs. Its wheels bring CUDA's libraries, so the host
#   needs only its NVIDIA driver and the NVIDIA container toolkit.
# Build from the repository root, once per variant:
#   docker build -f images/containers/pytorch-notebook/Dockerfile -t ghcr.io/krishnanand20/einsora-pytorch-notebook:0.2.0 .
#   docker build -f images/containers/pytorch-notebook/Dockerfile --build-arg VARIANT=cuda \
#     -t ghcr.io/krishnanand20/einsora-pytorch-notebook:0.2.0-cuda .
# The docker driver runs JupyterLab itself, as the agent's user, on a private Unix socket, with this
# workload's data at /work and its own token (overriding the command below). Kubernetes runs the
# command below as uid 1000, with the workload's volume at /home/jovyan/work; JUPYTER_TOKEN will be
# injected per workload there (planned). Until then, access goes through the control plane.
ARG VARIANT=cpu

FROM ubuntu:24.04@sha256:b70dd3c4c01054b2d52f59986b17a9b070612a0a8eee1bc8a8dde885bd120e18 AS base
# Ubuntu's own user has uid 1000, which the notebook's user takes. Ubuntu 24.04's Python is 3.12,
# the version the locks are for; a base that changes it fails here. A C compiler and Python's
# headers are for torch.compile and for packages a notebook builds, as Jupyter's own images have.
RUN userdel --remove ubuntu \
 && useradd --create-home --uid 1000 --shell /bin/bash jovyan \
 && mkdir -p /home/jovyan/work && chown -R 1000:1000 /home/jovyan \
 && apt-get update \
 && apt-get install -y --no-install-recommends python3 python3-venv python3-dev build-essential ca-certificates \
 && rm -rf /var/lib/apt/lists/* \
 && python3 -c 'import sys; assert sys.version_info[:2] == (3, 12), sys.version' \
 && python3 -m venv /opt/einsora/venv

FROM base AS variant-cpu

FROM base AS variant-cuda
# What NVIDIA's own CUDA images ask the container toolkit for: CUDA and nvidia-smi.
ENV NVIDIA_DRIVER_CAPABILITIES=compute,utility

# Wheels only, checked against their hashes (requirements-<variant>-<arch>.txt): no build code runs,
# and pip takes nothing it can't match by hash, whichever index offers it. PyTorch's own packages
# come from its index for the variant.
FROM variant-${VARIANT}
ARG VARIANT
ARG TARGETARCH
COPY images/containers/pytorch-notebook/requirements-${VARIANT}-${TARGETARCH}.txt /tmp/requirements.txt
RUN case "${VARIANT}" in cpu) index=cpu ;; cuda) index=cu128 ;; *) echo "VARIANT is cpu or cuda" >&2; exit 1 ;; esac \
 && /opt/einsora/venv/bin/pip install --no-cache-dir --require-hashes --only-binary :all: \
      --extra-index-url "https://download.pytorch.org/whl/${index}" -r /tmp/requirements.txt \
 && rm /tmp/requirements.txt
ENV PATH=/opt/einsora/venv/bin:$PATH
USER 1000
WORKDIR /home/jovyan/work
EXPOSE 8888
CMD ["jupyter", "lab", "--ip=0.0.0.0", "--port=8888", "--no-browser", "--ServerApp.root_dir=/home/jovyan/work"]
