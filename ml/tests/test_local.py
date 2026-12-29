from __future__ import annotations

import errno
import hashlib
import io
import json
import struct
import threading
import time
from pathlib import Path
from types import SimpleNamespace
from typing import Any

import huggingface_hub
import pytest

from einsora_ml.ingest import ModelRejectedError, ModelSourceError, sha256_file
from einsora_ml.local import Status, _hf, _s3, failure, fetch_model, safe_name
from einsora_ml.validate import Report
from test_validate import gguf_bytes


def model_files() -> dict[str, bytes]:
    header = json.dumps({"w": {"dtype": "F32", "shape": [1], "data_offsets": [0, 4]}}).encode()
    return {
        "config.json": b'{"model_type":"llama"}',
        "model.safetensors": struct.pack("<Q", len(header)) + header + b"\0" * 4,
        "tokenizer.json": b"{}",
    }


@pytest.fixture
def hf(monkeypatch: pytest.MonkeyPatch) -> tuple[dict[str, bytes], list[str]]:
    files = model_files()
    files["modeling_unsafe.py"] = b"this must never be downloaded"
    revisions: list[str] = []

    def info(*args: Any, **kwargs: Any) -> SimpleNamespace:
        return SimpleNamespace(
            sha="a" * 40,
            siblings=[SimpleNamespace(rfilename=n, size=len(b)) for n, b in files.items()],
        )

    def download(repo: str, name: str, *, revision: str, local_dir: Path) -> str:
        assert not name.endswith(".py")
        revisions.append(revision)
        path = local_dir / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(files[name])
        (local_dir / ".cache").mkdir(exist_ok=True)
        (local_dir / ".cache" / "private-metadata").write_text("not served")
        return str(path)

    monkeypatch.setattr("huggingface_hub.HfApi", lambda: SimpleNamespace(model_info=info))
    monkeypatch.setattr("huggingface_hub.hf_hub_download", download)
    return files, revisions


def test_local_fetch_is_validated_pinned_and_private(tmp_path: Path, hf: Any) -> None:
    _, revisions = hf
    stages: list[str] = []
    dest = tmp_path / "model"
    manifest = fetch_model("hf://org/model", dest, 4096, stage=stages.append)
    assert stages == ["fetching", "validating"]
    assert revisions == ["a" * 40] * 3
    assert manifest["revision"] == "a" * 40
    assert manifest["files"]["model.safetensors"]["sha256"] == sha256_file(
        dest / "model.safetensors"
    )
    assert sorted(p.name for p in dest.iterdir()) == [
        "config.json",
        "einsora-manifest.json",
        "model.safetensors",
        "tokenizer.json",
    ]
    assert sorted(p.name for p in tmp_path.iterdir()) == ["model"]


def test_rejected_models_are_never_published(tmp_path: Path, hf: Any) -> None:
    files, _ = hf
    files["config.json"] = b'{"auto_map":{"AutoModel":"evil.Model"}}'
    with pytest.raises(ModelRejectedError):
        fetch_model("hf://org/model", tmp_path / "model", 4096)
    assert list(tmp_path.iterdir()) == []


def test_size_limit_precedes_download(tmp_path: Path, hf: Any) -> None:
    _, downloads = hf
    with pytest.raises(ValueError, match="size limit"):
        fetch_model("hf://org/model", tmp_path / "model", 8)
    assert not downloads
    assert list(tmp_path.iterdir()) == []


def test_restart_reuses_only_the_verified_snapshot(tmp_path: Path, hf: Any) -> None:
    _, downloads = hf
    dest = tmp_path / "model"
    first = fetch_model("hf://org/model", dest, 4096)
    assert fetch_model("hf://org/model", dest, 4096) == first
    assert len(downloads) == 3


@pytest.mark.parametrize(
    "damage",
    [
        lambda d: (d / "config.json").write_text('{"model_type":"llama","changed":true}'),
        lambda d: (d / "model.safetensors").write_bytes(b"torn"),
        lambda d: (d / "tokenizer.json").unlink(),
        lambda d: (d / "extra.json").write_text("{}"),
        lambda d: (d / "einsora-manifest.json").unlink(),
        lambda d: (d / "einsora-manifest.json").write_text("[]"),
        lambda d: (d / "einsora-manifest.json").write_text("{torn"),
    ],
)
def test_a_damaged_model_is_downloaded_again(
    tmp_path: Path, hf: Any, damage: Any, capsys: pytest.CaptureFixture[str]
) -> None:
    # It's kept for restarts now, so refusing it would fail every one of them (ADR-0049).
    _, downloads = hf
    dest = tmp_path / "model"
    first = fetch_model("hf://org/model", dest, 4096)
    damage(dest)
    stages: list[str] = []
    assert fetch_model("hf://org/model", dest, 4096, stage=stages.append) == first
    assert stages == ["validating", "fetching", "validating"]
    assert len(downloads) == 6
    assert "downloading it again" in capsys.readouterr().err  # rule 14
    assert fetch_model("hf://org/model", dest, 4096) == first
    assert len(downloads) == 6


def test_a_link_is_never_the_destination(tmp_path: Path, hf: Any) -> None:
    elsewhere = tmp_path / "elsewhere"
    elsewhere.mkdir()
    dest = tmp_path / "model"
    dest.symlink_to(elsewhere)
    with pytest.raises(ValueError, match="symlink"):
        fetch_model("hf://org/model", dest, 4096)
    assert dest.is_symlink() and elsewhere.is_dir()


@pytest.mark.parametrize(
    "name",
    [
        "../escape.json",
        "/absolute.json",
        "a/../x.json",
        "a//b.json",
        "a/./b.json",
        "a\\b.json",
        "a\n.json",
    ],
)
def test_unsafe_model_paths_are_rejected(name: str) -> None:
    with pytest.raises(ValueError, match="unsafe"):
        safe_name(name)


@pytest.mark.parametrize("actual", [b"123", b"12345"])
def test_s3_download_rechecks_object_size(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, actual: bytes
) -> None:
    client = SimpleNamespace(
        get_paginator=lambda _: SimpleNamespace(
            paginate=lambda **_: [{"Contents": [{"Key": "tiny/config.json", "Size": 4}]}]
        ),
        get_object=lambda **_: {"Body": io.BytesIO(actual)},
    )
    monkeypatch.setattr("boto3.client", lambda _: client)
    with pytest.raises(ValueError, match=r"grew|truncated"):
        _s3("s3://models/tiny", 4096).fetch(tmp_path, lambda _: None)
    assert not (tmp_path / "config.json").exists()


def test_s3_prefix_cannot_write_outside_model(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    client = SimpleNamespace(
        get_paginator=lambda _: SimpleNamespace(
            paginate=lambda **_: [{"Contents": [{"Key": "tiny/../escape.json", "Size": 4}]}]
        )
    )
    monkeypatch.setattr("boto3.client", lambda _: client)
    with pytest.raises(ValueError, match="unsafe"):
        _s3("s3://models/tiny", 4096)


@pytest.fixture
def gguf_repo(hf: Any) -> tuple[dict[str, bytes], list[str]]:
    files, revisions = hf
    files.clear()
    files.update(
        {
            "README.md": b"# A GGUF repository",
            "model-Q4_K_M.gguf": gguf_bytes(),
            "model-Q8_0.gguf": gguf_bytes(),
            "mmproj-model-F16.gguf": gguf_bytes(architecture="clip"),
            "config.json": b"{}",
        }
    )
    return files, revisions


def test_gguf_fetch_takes_only_the_named_quantization(tmp_path: Path, gguf_repo: Any) -> None:
    _, downloads = gguf_repo
    dest = tmp_path / "model"
    manifest = fetch_model("hf://org/model-GGUF:q4_k_m", dest, 4096, model_format="gguf")
    assert manifest["model_file"] == "model-Q4_K_M.gguf"
    assert manifest["model_format"] == "gguf"
    assert len(downloads) == 1
    assert sorted(p.name for p in dest.iterdir()) == ["einsora-manifest.json", "model-Q4_K_M.gguf"]
    # A restart re-validates the snapshot, with its manifest beside the model, and downloads
    # nothing; the file a server loads comes from that validation.
    assert fetch_model("hf://org/model-GGUF:q4_k_m", dest, 4096, model_format="gguf") == manifest
    assert len(downloads) == 1
    with pytest.raises(ModelSourceError, match="names a GGUF quantization"):
        fetch_model("hf://org/model-GGUF:q4_k_m", dest, 4096)  # another format: never reused


@pytest.mark.parametrize(
    ("source", "model_format", "error"),
    [
        ("hf://org/model-GGUF", "gguf", "has 2 GGUF models"),
        ("hf://org/model-GGUF:Q2_K", "gguf", "matches Q2_K"),
        ("hf://org/model:Q4_K_M", "safetensors", "names a GGUF quantization"),
    ],
)
def test_gguf_source_must_name_one_model(
    tmp_path: Path, gguf_repo: Any, source: str, model_format: str, error: str
) -> None:
    _, downloads = gguf_repo
    with pytest.raises(ModelSourceError, match=error):
        fetch_model(source, tmp_path / "model", 4096, model_format=model_format)
    assert not downloads
    assert list(tmp_path.iterdir()) == []


def test_gguf_from_s3_must_be_one_model(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    objects = {"m/a-Q4_K_M.gguf": gguf_bytes(), "m/b-Q8_0.gguf": gguf_bytes(), "m/x.json": b"{}"}
    client = SimpleNamespace(
        get_paginator=lambda _: SimpleNamespace(
            paginate=lambda **_: [
                {"Contents": [{"Key": k, "Size": len(v)} for k, v in objects.items()]}
            ]
        ),
        get_object=lambda Bucket, Key: {"Body": io.BytesIO(objects[Key])},
    )
    monkeypatch.setattr("boto3.client", lambda _: client)
    with pytest.raises(ModelRejectedError, match="more than one GGUF model"):
        fetch_model("s3://models/m", tmp_path / "model", 4096, model_format="gguf")
    del objects["m/b-Q8_0.gguf"]
    manifest = fetch_model("s3://models/m", tmp_path / "model", 4096, model_format="gguf")
    assert manifest["model_file"] == "a-Q4_K_M.gguf"
    assert sorted(manifest["files"]) == ["a-Q4_K_M.gguf"]  # never the .json


class Bucket:
    """An S3 bucket whose connection breaks off after a number of bytes."""

    def __init__(self, monkeypatch: pytest.MonkeyPatch, objects: dict[str, bytes]) -> None:
        self.objects, self.reads, self.breaks_after = objects, [], 1 << 30
        monkeypatch.setattr("boto3.client", lambda _: self)

    def etag(self, key: str) -> str:
        return f'"{hashlib.md5(self.objects[key], usedforsecurity=False).hexdigest()}"'

    def get_paginator(self, _: str) -> Any:
        listed = [{"Key": k, "Size": len(v), "ETag": self.etag(k)} for k, v in self.objects.items()]
        return SimpleNamespace(paginate=lambda **_: [{"Contents": listed}])

    def get_object(self, Bucket: str, Key: str, IfMatch: str) -> dict[str, Any]:
        assert IfMatch == self.etag(Key)
        self.reads.append(Key)
        data = self.objects[Key]
        whole = len(data) <= self.breaks_after
        self.breaks_after -= len(data)
        return {"Body": io.BytesIO(data if whole else data[:5])}


def test_the_next_attempt_goes_on_with_a_download(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    files = {f"m/{name}": data for name, data in model_files().items()}
    bucket = Bucket(monkeypatch, files)
    bucket.breaks_after = len(files["m/config.json"])
    dest = tmp_path / "data" / "model"
    with pytest.raises(ValueError, match="truncated"):
        fetch_model("s3://models/m", dest, 4096)
    (kept,) = dest.parent.iterdir()  # nothing to serve, only what the next attempt needs
    assert kept.name.startswith("model-download-") and kept.stat().st_mode & 0o777 == 0o700
    assert (kept / "config.json").is_file() and not (kept / "model.safetensors").exists()

    bucket.reads, bucket.breaks_after = [], 1 << 30
    manifest = fetch_model("s3://models/m", dest, 4096)
    assert bucket.reads == ["m/model.safetensors", "m/tokenizer.json"]
    assert sorted(manifest["files"]) == ["config.json", "model.safetensors", "tokenizer.json"]
    assert [p.name for p in dest.parent.iterdir()] == ["model"]


def test_a_download_of_other_files_is_not_gone_on_with(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    files = {f"m/{name}": data for name, data in model_files().items()}
    bucket = Bucket(monkeypatch, files)
    bucket.breaks_after = len(files["m/config.json"])
    dest = tmp_path / "model"
    with pytest.raises(ValueError, match="truncated"):
        fetch_model("s3://models/m", dest, 4096)
    (tmp_path / "model-validated-cutoff").mkdir()  # an attempt killed while it published
    (tmp_path / "home").mkdir()  # not the downloader's
    files["m/config.json"] = b'{"model_type":"qwen2"}'  # the same size, replaced at its source
    bucket.reads, bucket.breaks_after = [], 1 << 30
    fetch_model("s3://models/m", dest, 4096)
    assert len(bucket.reads) == 3
    assert (dest / "config.json").read_bytes() == b'{"model_type":"qwen2"}'
    assert sorted(p.name for p in tmp_path.iterdir()) == ["home", "model"]


@pytest.mark.parametrize(
    "error",
    [
        OSError(errno.ENOSPC, "No space left on device"),
        OSError(errno.EDQUOT, "Disk quota exceeded"),
        RuntimeError("Data processing error: I/O error: No space left on device (os error 28)"),
    ],
)
def test_a_full_disk_keeps_nothing(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, hf: Any, error: Exception
) -> None:
    def full(repo: str, name: str, *, revision: str, local_dir: Path) -> str:
        (local_dir / name).write_bytes(b"x")
        raise error

    monkeypatch.setattr("huggingface_hub.hf_hub_download", full)
    with pytest.raises(type(error)):
        fetch_model("hf://org/model", tmp_path / "model", 4096)
    assert list(tmp_path.iterdir()) == []


def test_partial_files_nobody_can_go_on_with_are_removed(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, hf: Any
) -> None:
    def broken(repo: str, name: str, *, revision: str, local_dir: Path) -> str:
        raise ConnectionError("reset")

    working = huggingface_hub.hf_hub_download
    monkeypatch.setattr("huggingface_hub.hf_hub_download", broken)
    with pytest.raises(ConnectionError):
        fetch_model("hf://org/model", tmp_path / "model", 4096)
    (kept,) = tmp_path.iterdir()
    abandoned = kept / ".cache" / f"hash.{'e' * 64}.0123abcd.incomplete"
    resumable = kept / ".cache" / f"hash.{'e' * 64}.incomplete"  # as older versions name it
    abandoned.parent.mkdir()
    abandoned.write_bytes(b"x")
    resumable.write_bytes(b"x")

    def check(repo: str, name: str, *, revision: str, local_dir: Path) -> str:
        assert local_dir == kept and resumable.exists() and not abandoned.exists()
        return str(working(repo, name, revision=revision, local_dir=local_dir))

    monkeypatch.setattr("huggingface_hub.hf_hub_download", check)
    fetch_model("hf://org/model", tmp_path / "model", 4096)
    assert [p.name for p in tmp_path.iterdir()] == ["model"]


def test_a_download_says_how_far_it_is(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, hf: Any
) -> None:
    monkeypatch.setattr("einsora_ml.local.MEASURE_SECONDS", 0.01)
    working = huggingface_hub.hf_hub_download
    status = Status(tmp_path / "status.json")
    said: list[dict[str, Any]] = []
    big = threading.Event()

    def downloaded(size: int) -> None:
        status.downloaded(size)
        said.append(json.loads(status.path.read_text()))
        if size >= 1 << 20:
            big.set()

    def slow(repo: str, name: str, *, revision: str, local_dir: Path) -> str:
        if name == "config.json":
            partial = local_dir / ".cache" / "partial"
            partial.parent.mkdir()
            partial.write_bytes(b"x" * (1 << 20))
            assert big.wait(10), "the bytes written so far were never reported"
        return str(working(repo, name, revision=revision, local_dir=local_dir))

    monkeypatch.setattr("huggingface_hub.hf_hub_download", slow)
    dest = tmp_path / "data" / "model"
    fetch_model("hf://org/model", dest, 4096, stage=status.stage, downloaded=downloaded)
    assert said[-1]["downloaded"] >= 1 << 20 and said[-1]["stage"] == "fetching"
    # Nothing is reported once it's done: the next stage is the last thing the agent reads.
    count = len(said)
    time.sleep(0.1)
    assert len(said) == count
    assert json.loads(status.path.read_text()) == {"stage": "validating", "code": ""}


def test_what_arrived_counts_before_its_written(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, hf: Any
) -> None:
    # hf-xet keeps what it has in memory for minutes on a slow line, and its progress bar says how
    # much that is (ADR-0049). It shows two, the other for what's written.
    files, _ = hf
    working = huggingface_hub.hf_hub_download
    sizes = {n: len(files[n]) for n in ("config.json", "model.safetensors", "tokenizer.json")}
    arrived: list[int] = []

    def buffered(
        repo: str, name: str, *, revision: str, local_dir: Path, tqdm_class: type[Any]
    ) -> str:
        with (
            tqdm_class(total=sizes[name], disable=True) as transfer,
            tqdm_class(total=sizes[name], disable=True) as written,
        ):
            transfer.update(1)
            transfer.update(sizes[name] - 1)
            written.update(sizes[name])
        return str(working(repo, name, revision=revision, local_dir=local_dir))

    monkeypatch.setattr("huggingface_hub.hf_hub_download", buffered)
    _hf("hf://org/model", 4096, "safetensors").fetch(tmp_path, arrived.append)
    a, b, c = sizes.values()
    assert arrived == [
        *(1, a, a, a),
        *(a + 1, a + b, a + b, a + b),
        *(a + b + 1, a + b + c, a + b + c, a + b + c),
    ]


def test_s3_says_what_arrived(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    Bucket(monkeypatch, {"m/a.json": b"x" * 10, "m/b.json": b"x" * 20, "m/c.json": b"x" * 5})
    (tmp_path / "b.json").write_bytes(b"x" * 20)  # from an earlier attempt
    arrived: list[int] = []
    _s3("s3://models/m", 4096).fetch(tmp_path, arrived.append)
    assert arrived == [10, 35]


def test_failures_have_fixed_codes() -> None:
    rejected = ModelRejectedError(Report(root=Path("/m"), problems=["x.bin: pickle"]))
    assert failure(rejected, "validating") == (
        "model-rejected",
        {"stage": "validating", "error_type": "ModelRejectedError", "problems": ["x.bin: pickle"]},
    )
    code, detail = failure(ModelSourceError("no GGUF model matches Q2_K"), "fetching")
    assert (code, detail["message"]) == ("model-not-found", "no GGUF model matches Q2_K")
    # Anything else logs only its type: its text could carry a URL with credentials.
    code, detail = failure(OSError("https://user:secret@host/x"), "fetching")
    assert code == "image-unavailable" and "secret" not in json.dumps(detail)
    assert failure(RuntimeError(), "loading")[0] == "driver-problem"
