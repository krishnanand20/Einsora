"""Python SDK for Einsora, the free, self-hosted GPU cloud.

from einsora import Einsora

with Einsora() as client:  # EINSORA_API_URL and EINSORA_TOKEN, as for the CLI
    nb = client.workloads.launch(
        name="scratch", kind="notebook", image_id="pytorch-notebook", gpu_class="apple-silicon-16gb"
    )
    nb = client.workloads.wait(nb)
    print(client.workloads.access(nb).url)
"""

from . import types
from ._client import Einsora
from ._errors import (
    APIConnectionError,
    APIError,
    AuthenticationError,
    BadRequestError,
    ConflictError,
    EinsoraError,
    InternalServerError,
    NotFoundError,
    PermissionDeniedError,
    RateLimitError,
    UnprocessableEntityError,
    WaitTimeoutError,
    WorkloadFailedError,
)
from ._parse import ResponseError
from ._resources import UNCHANGED, LogStream
from ._version import __version__

__all__ = [
    "UNCHANGED",
    "APIConnectionError",
    "APIError",
    "AuthenticationError",
    "BadRequestError",
    "ConflictError",
    "Einsora",
    "EinsoraError",
    "InternalServerError",
    "LogStream",
    "NotFoundError",
    "PermissionDeniedError",
    "RateLimitError",
    "ResponseError",
    "UnprocessableEntityError",
    "WaitTimeoutError",
    "WorkloadFailedError",
    "__version__",
    "types",
]
