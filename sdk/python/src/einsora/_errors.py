"""Errors the SDK raises. Every one is an EinsoraError."""

from __future__ import annotations

import unicodedata
from typing import TYPE_CHECKING

if TYPE_CHECKING:
    from .types import Workload


def printable(text: str) -> str:
    """Server-supplied text made safe to print: control characters, which could carry terminal
    escape sequences, become spaces (as the CLI shows them)."""
    return "".join(" " if unicodedata.category(c) == "Cc" else c for c in text)


class EinsoraError(Exception):
    """The base of every error this SDK raises."""


class APIConnectionError(EinsoraError):
    """The API couldn't be reached, or the connection was lost or timed out."""


class APIError(EinsoraError):
    """An error response from the API.

    ``code`` is the API's error code (``not_found``, ``quota_exceeded``, ``invalid_request``, …),
    ``message`` says what went wrong for a person to read, and ``request_id`` is what to give an
    operator, who finds it in the server's log. ``retry_after`` is how many seconds the server asked
    to wait before trying again, when it said.
    """

    status: int
    code: str
    message: str
    request_id: str
    retry_after: float | None

    def __init__(
        self,
        status: int,
        code: str,
        message: str,
        request_id: str = "",
        retry_after: float | None = None,
    ) -> None:
        self.status = status
        self.code = code
        self.message = message
        self.request_id = request_id
        self.retry_after = retry_after
        text = f"{printable(message)} (HTTP {status}, {printable(code)})"
        if request_id:
            text += f", request ID {printable(request_id)}"
        if retry_after is not None:
            text += f"; the server asked to wait {retry_after:g}s before trying again"
        super().__init__(text)


class BadRequestError(APIError):
    """400: the request isn't valid (``invalid_request``, ``invalid_transition``, …)."""


class AuthenticationError(APIError):
    """401: no token, or one that isn't valid any more."""


class PermissionDeniedError(APIError):
    """403: the account may not do this (for one, a member managing the team)."""


class NotFoundError(APIError):
    """404: there's no such thing, or it's another team's or another member's, which the API never
    tells apart."""


class ConflictError(APIError):
    """409: the request conflicts with the current state, such as a name in use."""


class UnprocessableEntityError(APIError):
    """422: for one, an Idempotency-Key sent again with a different request."""


class RateLimitError(APIError):
    """429: too many requests; ``retry_after`` says how long to wait."""


class InternalServerError(APIError):
    """5xx: the server failed or is unavailable; ``request_id`` finds it in the server's log."""


_BY_STATUS: dict[int, type[APIError]] = {
    400: BadRequestError,
    401: AuthenticationError,
    403: PermissionDeniedError,
    404: NotFoundError,
    409: ConflictError,
    422: UnprocessableEntityError,
    429: RateLimitError,
}


def api_error(
    status: int, code: str, message: str, request_id: str, retry_after: float | None
) -> APIError:
    """The APIError subclass for status."""
    cls = _BY_STATUS.get(status, InternalServerError if status >= 500 else APIError)
    return cls(status, code, message, request_id, retry_after)


class WaitTimeoutError(EinsoraError, TimeoutError):
    """A workload didn't reach the state waited for in time; it may still."""


class WorkloadFailedError(EinsoraError):
    """A workload that was waited for failed, or was deleted, instead. ``reason`` is the last entry
    in its timeline, which says why."""

    workload: Workload
    reason: str

    def __init__(self, workload: Workload, reason: str) -> None:
        self.workload = workload
        self.reason = reason
        what = f"workload {workload.name} ({workload.id}) is {workload.state}"
        super().__init__(f"{what}: {printable(reason)}" if reason else what)
