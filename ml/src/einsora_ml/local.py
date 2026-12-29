"""Fetch code-free models into one workload's private directory on its own machine."""

from __future__ import annotations

import contextlib
import errno
import hashlib
import inspect
import json
import os
import re
import shutil
import sys
import tempfile
import threading
from collections.abc import Callable, Iterator
from dataclasses import dataclass
from pathlib import Path, PurePosixPath
from typing import Any

from einsora_ml.ingest import (
    MANIFEST_NAME,
    ModelRejectedError,
    ModelSourceError,
    parse_dest,
    parse_source,
    select_gguf,
    sha256_file,
)
from einsora_ml.validate import (
    ALLOWED_NAMES,
    ALLOWED_SUFFIXES,
    GGUF_ALLOWED_SUFFIXES,
    validate_model_dir,
)

MAX_FILES = 10_000
#: How often a download is measured. The agent reports it about every 20 seconds.
MEASURE_SECONDS = 5.0
_FULL = (errno.ENOSPC, errno.EDQUOT)
_DOWNLOAD, _VALIDATED = "model-download-", "model-validated-"
#: A partial file huggingface_hub names after one attempt, so no other can go on with it. Older
#: versions name it after the file alone, and do go on with it.
_ABANDONED = re.compile(r"\.[0-9a-f]{8}\.incomplete")


class Status:
    """Tells the agent what a worker is doing, in the file it reads."""

    def __init__(self, path: Path) -> None:
        self.path = path

    def stage(self, name: str, code: str = "") -> None:
        self._write({"stage": name, "code": code})

    def downloaded(self, size: int) -> None:
        """How many bytes of the model are here so far, while it's being fetched."""
        self._write({"stage": "fetching", "code": "", "downloaded": size})

    def _write(self, status: dict[str, object]) -> None:
        temporary = self.path.with_suffix(".tmp")
        temporary.write_text(json.dumps(status), encoding="utf-8")
        temporary.replace(self.path)


@dataclass(frozen=True)
class Listing:
    """One model as its source has it now."""

    revision: str
    key: str  #: what a download of exactly these files is kept under
    #: Downloads them into a directory, except those already there, saying how many bytes of the
    #: model have arrived so far.
    fetch: Callable[[Path, Callable[[int], None]], None]


def _key(*parts: object) -> str:
    return hashlib.sha256(json.dumps(parts).encode()).hexdigest()[:16]


def safe_name(name: str) -> str:
    path = PurePosixPath(name)
    if (
        not name
        or path.is_absolute()
        or path.as_posix() != name
        or any(p in {".", ".."} for p in path.parts)
        or "\\" in name
        or any(ord(c) < 32 or ord(c) == 127 for c in name)
    ):
        raise ValueError("model contains an unsafe file name")
    return name


def allowed_name(name: str, model_format: str = "safetensors") -> bool:
    path = PurePosixPath(safe_name(name))
    suffixes = GGUF_ALLOWED_SUFFIXES if model_format == "gguf" else ALLOWED_SUFFIXES
    return (
        not any(p.startswith(".") for p in path.parts)
        and path.name != MANIFEST_NAME
        and (path.suffix.lower() in suffixes or path.name in ALLOWED_NAMES)
    )


def _check_sizes(files: list[tuple[str, int]], limit: int) -> None:
    if not files:
        raise ModelSourceError("the model source has no model files")
    if len(files) > MAX_FILES:
        raise ValueError("model must contain between 1 and 10000 allowed files")
    if any(size < 0 for _, size in files) or sum(size for _, size in files) > limit:
        raise ValueError("model exceeds the workload's model size limit")


def _counting(done: int, arrived: Callable[[int], None]) -> dict[str, Any]:
    """What makes hf_hub_download say how much of a file has arrived, after done bytes of others:
    a progress bar that passes it on. Older versions can't; theirs is seen on disk (disk_used)."""
    from huggingface_hub import hf_hub_download
    from huggingface_hub.utils.tqdm import tqdm

    if "tqdm_class" not in inspect.signature(hf_hub_download).parameters:
        return {}

    class Bar(tqdm):
        arrived_here = 0.0

        def update(self, n: float | None = 1) -> bool | None:
            self.arrived_here += n or 0
            arrived(done + int(self.arrived_here))
            shown: bool | None = super().update(n)
            return shown

    return {"tqdm_class": Bar}


def _hf(source: str, limit: int, model_format: str) -> Listing:
    from huggingface_hub import HfApi, hf_hub_download

    src = parse_source(source)
    if src.tag is not None and model_format != "gguf":
        raise ModelSourceError(
            f"a :{src.tag} tag names a GGUF quantization; this is a {model_format} endpoint"
        )
    info = HfApi().model_info(src.repo_id, revision=src.revision, files_metadata=True)
    if not info.sha or not info.siblings:
        raise ValueError("model has no resolved revision or file metadata")
    revision = info.sha
    sizes = {item.rfilename: item.size for item in info.siblings}
    names = [name for name in sizes if allowed_name(name, model_format)]
    if model_format == "gguf":
        names = select_gguf(names, src.tag, f"hf://{src.repo_id}")
    files = []
    for name in names:
        size = sizes[name]
        if size is None:
            raise ValueError("model file size is unknown")
        files.append((name, size))
    _check_sizes(files, limit)

    def fetch(dest: Path, arrived: Callable[[int], None]) -> None:
        # The library skips a file that it finished here before, from the same revision.
        done = 0
        for name, size in files:
            hf_hub_download(
                src.repo_id, name, revision=revision, local_dir=dest, **_counting(done, arrived)
            )
            done += size
            arrived(done)

    return Listing(revision, _key(source, model_format, revision, files), fetch)


def download_hf(source: str, dest: Path, limit: int, model_format: str = "safetensors") -> str:
    """Download a Hugging Face model's allowed files, pinned to the revision resolved first, after
    checking their sizes. A GGUF source gets only the files of the one model it names; a
    quantization tag is for GGUF only. Returns the revision."""
    listing = _hf(source, limit, model_format)
    listing.fetch(dest, lambda _: None)
    return listing.revision


def _s3(source: str, limit: int, model_format: str = "safetensors") -> Listing:
    import boto3

    src = parse_dest(source)
    prefix = src.prefix + "/" if src.prefix else ""
    client = boto3.client("s3")
    files: list[tuple[str, int]] = []
    etags: dict[str, str] = {}
    for page in client.get_paginator("list_objects_v2").paginate(Bucket=src.bucket, Prefix=prefix):
        for item in page.get("Contents", []):
            key = item["Key"]
            if not key.startswith(prefix) or key.endswith("/"):
                continue
            name = key[len(prefix) :]
            if allowed_name(name, model_format):
                files.append((name, item["Size"]))
                etags[name] = item.get("ETag", "")
                if len(files) > MAX_FILES:
                    raise ValueError("too many model files")
    _check_sizes(files, limit)

    def fetch(dest: Path, arrived: Callable[[int], None]) -> None:
        done = 0
        partial = dest / ".cache" / "partial"  # never part of the model
        partial.parent.mkdir(parents=True, exist_ok=True)
        for name, size in files:
            path = dest / name
            if path.is_file() and path.stat().st_size == size:
                done += size  # a file has its name only once it's complete
                continue
            path.parent.mkdir(parents=True, exist_ok=True)
            # Only the object that was listed: what's kept of a download is all of one model.
            same = {"IfMatch": etags[name]} if etags[name] else {}
            result = client.get_object(Bucket=src.bucket, Key=prefix + name, **same)
            body = result["Body"]
            try:
                with partial.open("wb") as out:
                    remaining = size
                    while chunk := body.read(min(1 << 20, remaining + 1)):
                        remaining -= len(chunk)
                        if remaining < 0:
                            raise ValueError("model file grew while it was downloaded")
                        out.write(chunk)
                        arrived(done + size - remaining)
                    if remaining:
                        raise ValueError("model file was truncated while it was downloaded")
            finally:
                body.close()
            partial.replace(path)
            done += size

    # S3 has no repository revision; the manifest records every file's checksum.
    return Listing("", _key(source, model_format, files, etags), fetch)


def disk_used(directory: Path) -> int:
    """The bytes that the files in directory take on disk, also of a file whose whole size was set
    aside first. It can be far behind what has arrived: hf-xet keeps a lot of it in memory."""
    total = 0
    for root, _, names in os.walk(directory):
        for name in names:
            with contextlib.suppress(OSError):  # it was finished and renamed meanwhile
                total += os.lstat(os.path.join(root, name)).st_blocks * 512
    return total


@contextlib.contextmanager
def _measured(
    directory: Path, downloaded: Callable[[int], None] | None
) -> Iterator[Callable[[int], None]]:
    """Report how much of the model has arrived, for as long as the block runs and no longer: what
    the block says, or what's in its download directory if that's more."""
    most = 0

    def arrived(size: int) -> None:
        nonlocal most
        most = max(most, size)

    if downloaded is None:
        yield arrived
        return
    done = threading.Event()

    def watch() -> None:
        while not done.wait(MEASURE_SECONDS):
            with contextlib.suppress(OSError):  # the next one may get through
                downloaded(max(most, disk_used(directory)))

    thread = threading.Thread(target=watch, name="download-progress", daemon=True)
    thread.start()
    try:
        yield arrived
    finally:
        done.set()
        thread.join()


def _remove(path: Path) -> None:
    if path.is_dir() and not path.is_symlink():
        shutil.rmtree(path)
    else:
        path.unlink(missing_ok=True)


def _note(message: str) -> None:
    print(json.dumps({"stage": "fetching", "message": message}), file=sys.stderr, flush=True)


def _saved(dest: Path, source: str, limit: int, model_format: str) -> dict[str, Any]:
    """The manifest of the validated model at dest, if it's still exactly that and source's."""
    manifest_path = dest / MANIFEST_NAME
    if manifest_path.is_symlink() or manifest_path.stat().st_size > 4 * 1024**2:
        raise ValueError("saved model manifest is invalid")
    saved = json.loads(manifest_path.read_text(encoding="utf-8"))
    if saved.get("source") != source or saved.get("model_format", "safetensors") != model_format:
        raise ValueError("saved model does not match its source and manifest")
    # Our manifest is metadata beside the model, not part of it, in any format.
    report = validate_model_dir(dest, limit, model_format, exclude=frozenset({MANIFEST_NAME}))
    if not report.ok:
        raise ModelRejectedError(report)
    names = set(report.files)
    if set(saved.get("files", {})) != names:
        raise ValueError("saved model does not match its source and manifest")
    for name in names:
        path = dest / name
        if saved["files"][name] != {"sha256": sha256_file(path), "bytes": path.stat().st_size}:
            raise ValueError("saved model checksum does not match its manifest")
    return {**saved, "model_file": report.model_file}


def fetch_model(
    source: str,
    dest: Path,
    max_total_bytes: int,
    *,
    model_format: str = "safetensors",
    stage: Callable[[str], None] = lambda _: None,
    downloaded: Callable[[int], None] | None = None,
) -> dict[str, Any]:
    """Download allowed files, validate without loading weights, and publish a checksum manifest.

    Nothing is shared between workloads. Interrupted downloads never become a usable model, but what
    they finished is kept beside it, for the workload's next attempt to go on from (ADR-0049).
    Credentials are supplied by the worker's environment, never a URI or argument. The manifest's
    model_file is the file a GGUF server loads, from this validation, never from a cached file.
    downloaded is called every few seconds with the bytes fetched so far.
    """
    if max_total_bytes <= 0:
        raise ValueError("model size limit must be positive")
    if dest.is_symlink():
        raise ValueError("model destination must not be a symlink")
    if dest.exists():
        # The workload ran before on this machine. Only the exact validated snapshot is used again;
        # one that was damaged since would fail every restart, so it's downloaded again instead.
        stage("validating")
        try:
            return _saved(dest, source, max_total_bytes, model_format)
        except (ValueError, OSError, AttributeError, TypeError, ModelRejectedError):
            _note("the model saved here isn't what was downloaded; downloading it again")
            _remove(dest)
    stage("fetching")
    if source.startswith("hf://"):
        listing = _hf(source, max_total_bytes, model_format)
    elif source.startswith("s3://"):
        listing = _s3(source, max_total_bytes, model_format)
    else:
        raise ValueError("model source must use hf:// or s3://")
    dest.parent.mkdir(parents=True, exist_ok=True)
    download = dest.parent / (_DOWNLOAD + listing.key)
    for old in list(dest.parent.iterdir()):
        # An earlier attempt's: of other files than the source has now, or cut off while published.
        kept = old == download and old.is_dir() and not old.is_symlink()
        if old.name.startswith((_DOWNLOAD, _VALIDATED)) and not kept:
            _remove(old)
    download.mkdir(mode=0o700, exist_ok=True)
    for old in list(download.rglob("*.incomplete")):
        if _ABANDONED.search(old.name):
            _remove(old)
    if (here := disk_used(download)) >= 1e8:
        _note(f"going on with an earlier download: {here / 1e9:.1f} GB is here already")
    try:
        with _measured(download, downloaded) as arrived:
            listing.fetch(download, arrived)
    except Exception as exc:
        # hf-xet, which is Rust, reports a full disk in its own error's text.
        if getattr(exc, "errno", None) in _FULL or os.strerror(errno.ENOSPC) in str(exc):
            _remove(download)  # keeping it would keep the disk full
        raise
    stage("validating")
    report = validate_model_dir(download, max_total_bytes, model_format)
    if not report.ok:
        _remove(download)
        raise ModelRejectedError(report)
    manifest: dict[str, Any] = {
        "source": source,
        "revision": listing.revision,
        "model_format": model_format,
        "files": {
            name: {
                "sha256": sha256_file(download / name),
                "bytes": (download / name).stat().st_size,
            }
            for name in report.files
        },
    }
    with tempfile.TemporaryDirectory(dir=dest.parent, prefix=_VALIDATED) as checked:
        # Discard download-tool metadata. Only files accepted by the validator are served.
        ready = Path(checked)
        for name in report.files:
            target = ready / name
            target.parent.mkdir(parents=True, exist_ok=True)
            (download / name).rename(target)
        (ready / MANIFEST_NAME).write_text(json.dumps(manifest, indent=2), encoding="utf-8")
        ready.rename(dest)
    _remove(download)
    return {**manifest, "model_file": report.model_file}


def failure(exc: BaseException, phase: str) -> tuple[str, dict[str, object]]:
    """The fixed status code for a worker that failed in phase (rule 14), and the line it logs.
    The log carries our own messages, which name only the source and its files, but only the
    type of any other error: its text could include a URL with credentials in it."""
    detail: dict[str, object] = {"stage": phase, "error_type": type(exc).__name__}
    if isinstance(exc, ModelRejectedError):
        detail["problems"] = exc.report.problems
        return "model-rejected", detail
    if isinstance(exc, ModelSourceError):
        detail["message"] = str(exc)
        return "model-not-found", detail
    return ("image-unavailable" if phase == "fetching" else "driver-problem"), detail
