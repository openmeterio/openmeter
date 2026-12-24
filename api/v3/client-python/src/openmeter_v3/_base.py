"""Hand-written runtime used by the generated models, resources and clients."""

from __future__ import annotations

import json
import random
import time
from collections.abc import AsyncIterator, Awaitable, Callable, Iterator, Mapping, Sequence
from contextlib import asynccontextmanager, contextmanager
from functools import cache
from importlib import metadata
from types import TracebackType
from typing import TYPE_CHECKING, Any, TypedDict, TypeVar
from urllib.parse import quote

import anyio
import httpx
from pydantic import (
    BaseModel,
    ConfigDict,
    SerializationInfo,
    SerializerFunctionWrapHandler,
    TypeAdapter,
    ValidationInfo,
    model_serializer,
    model_validator,
)
from pydantic_core import to_jsonable_python
from typing_extensions import Self, Unpack

from .errors import APIError, OpenMeterError

DEFAULT_TIMEOUT = 30.0
MAX_PAGES = 10_000
LIST_ALL_PAGE_SIZE = 100

DEFAULT_MAX_RETRIES = 2
MAX_RETRY_DELAY = 20.0
# The backoff stops doubling here: 0.5 * 2**6 is already past MAX_RETRY_DELAY.
MAX_BACKOFF_EXPONENT = 6
# The Go SDK keeps the same amount of an error body.
MAX_ERROR_BODY = 1 << 20
# The Go SDK holds the same amount of a successful response in memory.
MAX_BUFFERED_RESPONSE = 10 << 20
# A request that only reads can be sent again after any failure that may pass.
READ_METHODS = frozenset({"GET", "HEAD"})
READ_RETRY_STATUS_CODES = frozenset({408, 429, 500, 502, 503, 504})
READ_RETRY_ERRORS = (httpx.TimeoutException, httpx.NetworkError, httpx.RemoteProtocolError)
# A request that writes is only sent again when the server did not act on the first one.
# After a lost response or a 500 it may have: a second DELETE then fails with 404, and a
# second POST creates a second resource.
UNPROCESSED_STATUS_CODES = frozenset({408, 429})
UNSENT_ERRORS = (httpx.ConnectError, httpx.ConnectTimeout, httpx.PoolTimeout)
UNKNOWN_VARIANT = "openmeter_v3.unknown"
# Serialization context that marks a request body.
REQUEST_BODY: dict[str, Any] = {}


@cache
def _aliases(model: type[BaseModel]) -> dict[str, str]:
    return {name: field.alias for name, field in model.model_fields.items() if field.alias}


@cache
def _field_names(model: type[BaseModel]) -> frozenset[str]:
    return frozenset(model.model_fields) | frozenset(_aliases(model).values())


@cache
def _read_only(model: type[BaseModel]) -> frozenset[str]:
    return frozenset(
        name
        for name, field in model.model_fields.items()
        if isinstance(field.json_schema_extra, dict) and field.json_schema_extra.get("readOnly")
    )


class Model(BaseModel):
    """Base class of every generated model."""

    # Models hold credentials such as API keys, so a validation error must not print its input.
    # A NaN or infinity is kept as it is so that sending it fails instead of turning into null.
    model_config = ConfigDict(populate_by_name=True, hide_input_in_errors=True, ser_json_inf_nan="constants")

    @model_validator(mode="before")
    @classmethod
    def _refuse_unknown_fields(cls, data: Any, info: ValidationInfo) -> Any:
        # Unknown fields in JSON are ignored so that a newer server does not break this client.
        # In Python code they are a misspelled name, which would be dropped without a trace.
        if info.mode == "python" and isinstance(data, dict):
            unknown = data.keys() - _field_names(cls)
            if unknown:
                raise ValueError(f"unknown field: {', '.join(sorted(map(str, unknown)))}")
            twice = sorted(name for name, alias in _aliases(cls).items() if name in data and alias in data)
            if twice:
                raise ValueError(f"field given under both of its names: {', '.join(twice)}")
        return data

    @model_serializer(mode="wrap")
    def _omit_unset_nulls(self, handler: SerializerFunctionWrapHandler, info: SerializationInfo) -> dict[str, Any]:
        # The API reads a missing field as "leave unchanged" and an explicit null as "clear",
        # so a None that was never assigned must not reach the wire.
        data: dict[str, Any] = handler(self)
        fields = type(self).model_fields
        # The server fills read-only fields in and refuses a request that carries one, which
        # a model taken from a response and sent back would do.
        read_only = _read_only(type(self)) if info.context is REQUEST_BODY else frozenset()
        for name in (fields.keys() - self.model_fields_set) | read_only:
            field = fields[name]
            key = (field.serialization_alias or field.alias or name) if info.by_alias else name
            if key in data and (data[key] is None or name in read_only):
                del data[key]
        return data


class UnknownVariant(BaseModel):
    """A member of a union that this version of the SDK does not know.

    The API can add variants at any time, for example a new app type. Such an
    object is kept with every field it came with, so a list that contains one
    still parses and the object can be sent back unchanged.
    """

    model_config = ConfigDict(extra="allow")

    def __repr_args__(self) -> Iterator[tuple[str | None, Any]]:
        # Any field of an object this SDK does not know may be a credential, so only names are printed.
        yield "fields", sorted(self.model_extra or {})

    if TYPE_CHECKING:
        # The fields are only known at runtime. Declared here so that a field every known
        # variant has, such as `id`, can be read from the union without narrowing it first.
        def __getattr__(self, name: str) -> Any: ...


def variant_tag(field: str, *known: str) -> Callable[[Any], str | None]:
    """Build the discriminator of a union whose variants are told apart by ``field``."""

    def tag(value: Any) -> str | None:
        found = value.get(field) if isinstance(value, Mapping) else getattr(value, field, None)
        if found in known:
            return str(found)
        # No tag at all is a malformed object, so it is refused instead of kept as unknown.
        return UNKNOWN_VARIANT if isinstance(found, str) else None

    return tag


class PageParams(Model):
    """Selects a page of a page-number paginated list."""

    size: int | None = None
    number: int | None = None


class RequestOptions(TypedDict, total=False):
    path_params: Mapping[str, str]
    query: Mapping[str, Any]
    body: Any
    content_type: str
    accept: str


def _user_agent() -> str:
    try:
        version = metadata.version("openmeter-v3")
    except metadata.PackageNotFoundError:
        version = "0.0.0-dev"
    return f"openmeter-python-sdk/{version}"


def _as_list(value: Any) -> list[Any]:
    # A parameter typed Sequence takes any sequence, for example a collections.UserList.
    if isinstance(value, Sequence):
        return list(value)
    raise TypeError(f"cannot send a value of type {type(value).__name__}")


def _scalar(value: Any) -> str:
    if isinstance(value, bool):
        return "true" if value else "false"
    return str(value)


def encode_query(query: Mapping[str, Any]) -> dict[str, str]:
    """Encode query parameters the way the API reads them.

    Objects use the deepObject style (``filter[key][eq]=x``), lists are
    comma-joined into one value, and parameters that are None or an empty
    list are left out.
    """
    encoded: dict[str, str] = {}

    def add(key: str, value: Any) -> None:
        if value is None:
            return
        if isinstance(value, dict):
            for name, item in value.items():
                add(f"{key}[{name}]", item)
        elif isinstance(value, list):
            if value:
                encoded[key] = ",".join(map(_scalar, value))
        else:
            encoded[key] = _scalar(value)

    for key, value in to_jsonable_python(query, by_alias=True, fallback=_as_list).items():
        add(key, value)
    return encoded


@cache
def _adapter(tp: Any) -> TypeAdapter[Any]:
    # Pydantic takes hide_input_in_errors from the outermost type only. A model class
    # has it in its own config and refuses a second one; a union or a list has none.
    if isinstance(tp, type) and issubclass(tp, BaseModel):
        return TypeAdapter(tp)
    return TypeAdapter(tp, config=ConfigDict(hide_input_in_errors=True))


def parse(tp: Any, content: bytes) -> Any:
    return _adapter(tp).validate_json(content)


def _retry_delay(
    method: str, attempt: int, max_retries: int, failure: httpx.Response | httpx.TransportError
) -> float | None:
    """Return how long to wait before sending the request again, or None when it must not be sent again."""
    if attempt >= max_retries:
        return None
    reads = method in READ_METHODS
    if isinstance(failure, httpx.Response):
        if failure.status_code not in (READ_RETRY_STATUS_CODES if reads else UNPROCESSED_STATUS_CODES):
            return None
        retry_after = failure.headers.get("Retry-After", "")
        if retry_after.isascii() and retry_after.isdigit():
            # A wait the server asks for is not cut short, because an earlier attempt would fail
            # the same way. When it is too long to sit out, the error goes to the caller.
            seconds = float(retry_after)
            return seconds if seconds <= MAX_RETRY_DELAY else None
    elif not isinstance(failure, READ_RETRY_ERRORS if reads else UNSENT_ERRORS):
        return None
    backoff = min(0.5 * 2 ** min(attempt, MAX_BACKOFF_EXPONENT), MAX_RETRY_DELAY)
    # Clients that failed together must not come back together.
    return backoff * random.uniform(0.5, 1)


def _api_error(response: httpx.Response, body: bytes) -> APIError:
    return APIError(response.status_code, body[:MAX_ERROR_BODY], response.headers)


def _too_large() -> OpenMeterError:
    return OpenMeterError(
        f"response body exceeds the limit of {MAX_BUFFERED_RESPONSE} bytes: "
        "ask for a smaller page, or use the stream method where the operation has one"
    )


_T = TypeVar("_T")


class _Transport:
    _http: httpx.Client | httpx.AsyncClient

    def __init__(
        self,
        base_url: str,
        token: str | None,
        user_agent: str | None,
        max_retries: int,
        http_client: httpx.Client | httpx.AsyncClient | None,
    ) -> None:
        self._base_url = httpx.URL(base_url)
        if self._base_url.scheme not in ("http", "https") or not self._base_url.host:
            # The value is left out: a base URL can carry credentials.
            raise ValueError("base_url must be an absolute http(s) URL")
        if not isinstance(max_retries, int) or max_retries < 0:
            raise ValueError(f"max_retries must be a whole number that is not negative: got {max_retries!r}")
        # httpx sends such credentials in the Authorization header, in place of the token.
        if token and (self._base_url.userinfo or (http_client is not None and http_client.auth is not None)):
            raise ValueError("token cannot be combined with credentials in base_url or an http_client that has auth")
        self._token = token
        self._user_agent = user_agent or _user_agent()
        self._max_retries = max_retries

    def _build_request(
        self,
        method: str,
        path: str,
        *,
        path_params: Mapping[str, str] | None = None,
        query: Mapping[str, Any] | None = None,
        body: Any = None,
        content_type: str = "application/json",
        accept: str | None = None,
    ) -> httpx.Request:
        escaped = {}
        for name, value in (path_params or {}).items():
            # httpx resolves dot segments, so "." or ".." would address another resource.
            if not value or value in (".", ".."):
                raise ValueError(f"{name} must not be empty, '.' or '..': got {value!r}")
            escaped[name] = quote(value, safe="")
        base_path = self._base_url.raw_path.split(b"?", 1)[0].rstrip(b"/")
        url = self._base_url.copy_with(raw_path=base_path + path.format(**escaped).encode())
        # A query on the base URL is kept, and a request parameter of the same name wins.
        params = self._base_url.params.merge(encode_query(query or {}))

        headers = {"User-Agent": self._user_agent}
        if self._token:
            headers["Authorization"] = f"Bearer {self._token}"
        if accept:
            headers["Accept"] = accept
        content = None
        if body is not None:
            headers["Content-Type"] = content_type
            # json.dumps refuses NaN and infinity, which are not JSON and would otherwise be sent as null.
            plain = to_jsonable_python(body, by_alias=True, fallback=_as_list, context=REQUEST_BODY)
            content = json.dumps(plain, allow_nan=False, separators=(",", ":")).encode()

        return self._http.build_request(method, url, params=params, headers=headers, content=content)

    def _follow_redirects(self, method: str) -> bool:
        # A write that was redirected has already been carried out. If the redirect target then
        # failed, sending the write again would repeat it, so a redirect is reported instead.
        return method in READ_METHODS and self._http.follow_redirects


class BaseClient(_Transport):
    _http: httpx.Client

    def __init__(
        self,
        base_url: str,
        *,
        token: str | None = None,
        http_client: httpx.Client | None = None,
        user_agent: str | None = None,
        max_retries: int = DEFAULT_MAX_RETRIES,
    ) -> None:
        """Create a client.

        Args:
            base_url: API root, for example ``https://openmeter.cloud/api/v3``.
            token: API key, sent as a bearer token with every request. It
                cannot be combined with an ``http_client`` that has ``auth``
                or with credentials in ``base_url``.
            http_client: An ``httpx.Client`` to send requests with. It owns
                timeouts, proxies and TLS, and is not closed by this client.
                The default client allows 30 seconds for each step of an
                attempt (connect, send, read, wait for a connection).
            user_agent: Replaces the default ``User-Agent`` header.
            max_retries: How often a failed request is sent again. A GET or
                HEAD request is repeated after a network failure, a timeout or
                a 408, 429, 500, 502, 503 or 504 response. Any other request
                is only repeated when the server did not act on it: the
                connection could not be opened, or the response is 408 or 429.
        """
        super().__init__(base_url, token, user_agent, max_retries, http_client)
        self._owns_http = http_client is None
        self._http = httpx.Client(timeout=DEFAULT_TIMEOUT) if http_client is None else http_client

    def _send(self, method: str, path: str, options: RequestOptions, on_success: Callable[[httpx.Response], _T]) -> _T:
        # Built once, so every attempt sends the same bytes even if the caller changes its objects.
        request = self._build_request(method, path, **options)
        attempt = 0
        while True:
            try:
                # The body is read after the status is known: a rejected request is sent again
                # without waiting for its body, and a huge error body is not loaded whole.
                response = self._http.send(request, stream=True, follow_redirects=self._follow_redirects(method))
                delay = _retry_delay(method, attempt, self._max_retries, response)
                if delay is None:
                    return self._finish(response, on_success)
                response.close()
            except httpx.TransportError as error:
                delay = _retry_delay(method, attempt, self._max_retries, error)
                if delay is None:
                    raise
            time.sleep(delay)
            attempt += 1

    def _finish(self, response: httpx.Response, on_success: Callable[[httpx.Response], _T]) -> _T:
        try:
            if not response.is_success:
                raise _api_error(response, self._error_body(response))
            return on_success(response)
        except BaseException:
            response.close()
            raise

    def _content(self, response: httpx.Response) -> bytes:
        chunks, size = [], 0
        for chunk in response.iter_bytes():
            size += len(chunk)
            if size > MAX_BUFFERED_RESPONSE:
                raise _too_large()
            chunks.append(chunk)
        return b"".join(chunks)

    def _leave_open(self, response: httpx.Response) -> httpx.Response:
        return response

    def _error_body(self, response: httpx.Response) -> bytes:
        body = b""
        try:
            for chunk in response.iter_bytes():
                body += chunk
                if len(body) >= MAX_ERROR_BODY:
                    break
        except (httpx.TransportError, httpx.DecodingError):
            # The status is the error to report. A body that fails to arrive or decode must not replace it.
            pass
        return body

    def _request(self, method: str, path: str, **options: Unpack[RequestOptions]) -> bytes:
        return self._send(method, path, options, self._content)

    @contextmanager
    def _stream(self, method: str, path: str, **options: Unpack[RequestOptions]) -> Iterator[httpx.Response]:
        response = self._send(method, path, options, self._leave_open)
        try:
            yield response
        finally:
            response.close()

    def close(self) -> None:
        if self._owns_http:
            self._http.close()

    def __enter__(self) -> Self:
        return self

    def __exit__(
        self, exc_type: type[BaseException] | None, exc: BaseException | None, tb: TracebackType | None
    ) -> None:
        self.close()


class AsyncBaseClient(_Transport):
    _http: httpx.AsyncClient

    def __init__(
        self,
        base_url: str,
        *,
        token: str | None = None,
        http_client: httpx.AsyncClient | None = None,
        user_agent: str | None = None,
        max_retries: int = DEFAULT_MAX_RETRIES,
    ) -> None:
        """Create a client.

        Args:
            base_url: API root, for example ``https://openmeter.cloud/api/v3``.
            token: API key, sent as a bearer token with every request. It
                cannot be combined with an ``http_client`` that has ``auth``
                or with credentials in ``base_url``.
            http_client: An ``httpx.AsyncClient`` to send requests with. It
                owns timeouts, proxies and TLS, and is not closed by this
                client. The default client allows 30 seconds for each step of
                an attempt (connect, send, read, wait for a connection).
            user_agent: Replaces the default ``User-Agent`` header.
            max_retries: How often a failed request is sent again. A GET or
                HEAD request is repeated after a network failure, a timeout or
                a 408, 429, 500, 502, 503 or 504 response. Any other request
                is only repeated when the server did not act on it: the
                connection could not be opened, or the response is 408 or 429.
        """
        super().__init__(base_url, token, user_agent, max_retries, http_client)
        self._owns_http = http_client is None
        self._http = httpx.AsyncClient(timeout=DEFAULT_TIMEOUT) if http_client is None else http_client

    async def _send(
        self, method: str, path: str, options: RequestOptions, on_success: Callable[[httpx.Response], Awaitable[_T]]
    ) -> _T:
        request = self._build_request(method, path, **options)
        attempt = 0
        while True:
            try:
                response = await self._http.send(request, stream=True, follow_redirects=self._follow_redirects(method))
                delay = _retry_delay(method, attempt, self._max_retries, response)
                if delay is None:
                    return await self._finish(response, on_success)
                await response.aclose()
            except httpx.TransportError as error:
                delay = _retry_delay(method, attempt, self._max_retries, error)
                if delay is None:
                    raise
            await anyio.sleep(delay)
            attempt += 1

    async def _finish(self, response: httpx.Response, on_success: Callable[[httpx.Response], Awaitable[_T]]) -> _T:
        try:
            if not response.is_success:
                raise _api_error(response, await self._error_body(response))
            return await on_success(response)
        except BaseException:
            await response.aclose()
            raise

    async def _content(self, response: httpx.Response) -> bytes:
        chunks, size = [], 0
        async for chunk in response.aiter_bytes():
            size += len(chunk)
            if size > MAX_BUFFERED_RESPONSE:
                raise _too_large()
            chunks.append(chunk)
        return b"".join(chunks)

    async def _leave_open(self, response: httpx.Response) -> httpx.Response:
        return response

    async def _error_body(self, response: httpx.Response) -> bytes:
        body = b""
        try:
            async for chunk in response.aiter_bytes():
                body += chunk
                if len(body) >= MAX_ERROR_BODY:
                    break
        except (httpx.TransportError, httpx.DecodingError):
            pass
        return body

    async def _request(self, method: str, path: str, **options: Unpack[RequestOptions]) -> bytes:
        return await self._send(method, path, options, self._content)

    @asynccontextmanager
    async def _stream(self, method: str, path: str, **options: Unpack[RequestOptions]) -> AsyncIterator[httpx.Response]:
        response = await self._send(method, path, options, self._leave_open)
        try:
            yield response
        finally:
            await response.aclose()

    async def aclose(self) -> None:
        if self._owns_http:
            await self._http.aclose()

    async def __aenter__(self) -> Self:
        return self

    async def __aexit__(
        self, exc_type: type[BaseException] | None, exc: BaseException | None, tb: TracebackType | None
    ) -> None:
        await self.aclose()


class Resource:
    def __init__(self, client: BaseClient) -> None:
        self._client = client


class AsyncResource:
    def __init__(self, client: AsyncBaseClient) -> None:
        self._client = client


_PageT = TypeVar("_PageT", bound=BaseModel)


def _check_cursors(page: BaseModel) -> None:
    if getattr(page, "after", None) is not None and getattr(page, "before", None) is not None:
        raise ValueError("cursor pagination cannot use both after and before")


def _next_page(page: _PageT, response: Any) -> _PageT | None:
    """Return the page to request after ``response``, or None when the list is exhausted."""
    meta = response.meta.page
    if not response.data:
        return None
    if isinstance(page, PageParams):
        if len(response.data) < meta.size or meta.number * meta.size >= meta.total:
            return None
        return page.model_copy(update={"number": int(meta.number) + 1})
    # A cursor walk keeps the direction the caller started with: `before` walks backward.
    backward = getattr(page, "before", None) is not None
    direction, cursor = ("before", meta.previous) if backward else ("after", meta.next)
    if not cursor:
        return None
    if cursor == getattr(page, direction, None):
        raise OpenMeterError(f"pagination did not advance: the server answered cursor {cursor!r} with itself")
    return page.model_copy(update={direction: cursor})


def paginate(fetch: Callable[[_PageT], Any], page: _PageT) -> Iterator[Any]:
    _check_cursors(page)
    for _ in range(MAX_PAGES):
        response = fetch(page)
        yield from response.data
        next_page = _next_page(page, response)
        if next_page is None:
            return
        page = next_page
    raise OpenMeterError(f"pagination did not end within {MAX_PAGES} pages")


async def paginate_async(fetch: Callable[[_PageT], Awaitable[Any]], page: _PageT) -> AsyncIterator[Any]:
    _check_cursors(page)
    for _ in range(MAX_PAGES):
        response = await fetch(page)
        for item in response.data:
            yield item
        next_page = _next_page(page, response)
        if next_page is None:
            return
        page = next_page
    raise OpenMeterError(f"pagination did not end within {MAX_PAGES} pages")
