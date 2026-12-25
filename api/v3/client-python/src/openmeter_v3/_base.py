"""Hand-written runtime used by the generated models, resources and clients."""

from __future__ import annotations

import codecs
import json
import logging
import random
import time
from collections.abc import AsyncIterator, Awaitable, Callable, Iterator, Mapping, Sequence
from contextlib import aclosing, asynccontextmanager, closing, contextmanager
from datetime import datetime
from functools import cache
from importlib import metadata
from typing import TYPE_CHECKING, Any, Generic, TypedDict, TypeVar, get_origin
from urllib.parse import quote

import anyio
import httpx
from pydantic import (
    BaseModel,
    ConfigDict,
    SerializationInfo,
    SerializerFunctionWrapHandler,
    TypeAdapter,
    ValidationError,
    ValidationInfo,
    model_serializer,
    model_validator,
)
from pydantic_core import to_jsonable_python
from typing_extensions import Self, Unpack

from .errors import APIError, OpenMeterError

logger = logging.getLogger("openmeter_v3")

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
READ_RETRY_ERRORS = (httpx.TimeoutException, httpx.NetworkError, httpx.RemoteProtocolError, httpx.ProxyError)
# A request that writes is only sent again when the server did not act on the first one.
# After a lost response or a 500 it may have: a second DELETE then fails with 404, and a
# second POST creates a second resource.
UNPROCESSED_STATUS_CODES = frozenset({408, 429})
# A proxy that refuses to open the tunnel has not passed the request on.
UNSENT_ERRORS = (httpx.ConnectError, httpx.ConnectTimeout, httpx.PoolTimeout, httpx.ProxyError)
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
def _containers(model: type[BaseModel]) -> dict[str, type]:
    # An optional list or map has a union as its origin, so it is left out and keeps its null.
    return {
        field.alias or name: origin
        for name, field in model.model_fields.items()
        if (origin := get_origin(field.annotation)) in (list, dict)
    }


@cache
def _marked(model: type[BaseModel], mark: str) -> frozenset[str]:
    return frozenset(
        name
        for name, field in model.model_fields.items()
        if isinstance(field.json_schema_extra, dict) and field.json_schema_extra.get(mark)
    )


class Model(BaseModel):
    """Base class of every generated model."""

    # Models hold credentials such as API keys, so a validation error must not print its input.
    # A NaN or infinity is kept as it is so that sending it fails instead of turning into null.
    model_config = ConfigDict(populate_by_name=True, hide_input_in_errors=True, ser_json_inf_nan="constants")

    @model_validator(mode="before")
    @classmethod
    def _prepare_input(cls, data: Any, info: ValidationInfo) -> Any:
        if info.mode == "python" and isinstance(data, Mapping):
            # Unknown fields in JSON are ignored so that a newer server does not break this client.
            # In Python code they are a misspelled name, which would be dropped without a trace.
            unknown = data.keys() - _field_names(cls)
            if unknown:
                raise ValueError(f"unknown field: {', '.join(sorted(map(str, unknown)))}")
            twice = sorted(name for name, alias in _aliases(cls).items() if name in data and alias in data)
            if twice:
                raise ValueError(f"field given under both of its names: {', '.join(twice)}")
        elif info.mode == "json" and isinstance(data, dict):
            # The server is written in Go, where a list or a map that was never filled is sent as null.
            for key, empty in _containers(cls).items():
                if key in data and data[key] is None:
                    data[key] = empty()
        return data

    def model_copy(self, *, update: Mapping[str, Any] | None = None, deep: bool = False) -> Self:
        # Pydantic stores `update` unchecked, so a misspelled name, or the wire name `from` in
        # place of `from_`, would be dropped without a trace when the copy is sent.
        unknown = (update or {}).keys() - type(self).model_fields.keys()
        if unknown:
            raise ValueError(f"unknown field: {', '.join(sorted(map(str, unknown)))}")
        return super().model_copy(update=update, deep=deep)

    # Without a return annotation: pydantic would publish it as the JSON schema of every model.
    @model_serializer(mode="wrap")
    def _omit_nulls(self, handler: SerializerFunctionWrapHandler, info: SerializationInfo):
        # A PATCH reads a missing field as "leave unchanged" and a null as "clear". The API
        # refuses a null on a field that cannot be cleared, or reads it as the default, so None
        # there means "not set".
        data: dict[str, Any] = handler(self)
        model = type(self)
        cleared = self.model_fields_set & _marked(model, "nullable")
        # The server fills read-only fields in and refuses a request that carries one, which
        # a model taken from a response and sent back would do.
        read_only = _marked(model, "readOnly") if info.context is REQUEST_BODY else frozenset()
        for name, field in model.model_fields.items():
            key = (field.serialization_alias or field.alias or name) if info.by_alias else name
            if key in data and (name in read_only or (data[key] is None and name not in cleared)):
                del data[key]
        return data


class UnknownVariant(BaseModel):
    """A member of a union that this version of the SDK does not know.

    The API can add variants at any time, for example a new app type. Such an
    object is kept with every field it came with, so a list that contains one
    still parses and the object can be sent back unchanged.
    """

    model_config = ConfigDict(extra="allow", hide_input_in_errors=True)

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

    # Pydantic prints this name when the tag is missing.
    tag.__name__ = repr(field)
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
    for key, value in query.items():
        # The API refuses a time without an offset. A model checks its own fields for that.
        if isinstance(value, datetime) and value.tzinfo is None:
            raise ValueError(f"{key} needs a timezone, for example datetime.now(timezone.utc)")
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
    # Pydantic takes hide_input_in_errors from the outermost type only, and a union or a list has none.
    return TypeAdapter(tp, config=ConfigDict(hide_input_in_errors=True))


def parse(tp: Any, content: bytes) -> Any:
    try:
        # A model hides the input itself, and pydantic refuses to make its TypeAdapter with a config.
        if isinstance(tp, type(BaseModel)):
            return tp.model_validate_json(content)
        return _adapter(tp).validate_json(content)
    except ValidationError as error:
        # A response can hold credentials, and some tools print or send the variables of every
        # frame of a traceback. This frame and the frames of pydantic below it hold the body.
        del content
        raise OpenMeterError(f"cannot read the response body: {error}") from error.with_traceback(None)


def _retry_delay(
    method: str, path: str, attempt: int, max_retries: int, failure: httpx.Response | httpx.TransportError
) -> float | None:
    """Return how long to wait before sending the request again, or None when it must not be sent again."""
    if attempt >= max_retries:
        return None
    # A query is a POST only because it has a body. It changes nothing on the server.
    reads = method in READ_METHODS or path.endswith("/query")
    if isinstance(failure, httpx.Response):
        if failure.status_code not in (READ_RETRY_STATUS_CODES if reads else UNPROCESSED_STATUS_CODES):
            return None
        retry_after = failure.headers.get("Retry-After", "")
        # A wait of zero gets the usual backoff: without one, every attempt would go out at once.
        if retry_after.isascii() and retry_after.isdigit() and (seconds := float(retry_after)):
            # A wait the server asks for is not cut short, because an earlier attempt would fail
            # the same way. When it is too long to sit out, the error goes to the caller.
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


def _not_a_web_page(content: bytes) -> bytes:
    # The API answers with JSON, CSV or nothing. A website or the sign-in page of a proxy
    # also answers 200, and its page must not pass for a success.
    if content[:1024].removeprefix(codecs.BOM_UTF8).lstrip().startswith(b"<"):
        raise OpenMeterError("the server answered with a web page, not with the API: check base_url")
    return content


_T = TypeVar("_T")
_HttpT = TypeVar("_HttpT", httpx.Client, httpx.AsyncClient)


class _Transport(Generic[_HttpT]):
    _http_class: type[_HttpT]

    def __init__(
        self,
        base_url: str | httpx.URL,
        *,
        token: str | None = None,
        http_client: _HttpT | None = None,
        user_agent: str | None = None,
        timeout: float | httpx.Timeout | None = None,
        max_retries: int = DEFAULT_MAX_RETRIES,
    ) -> None:
        """Create a client.

        Args:
            base_url: API root, for example ``https://openmeter.cloud/api/v3``.
                It must not hold a user name or a password. A query on it
                is sent with every request, and httpx writes it to its log
                at INFO level, so do not put a key there.
            token: API key, sent as a bearer token with every request. It
                cannot be combined with an ``http_client`` that has ``auth``.
            http_client: An ``httpx.Client``, or an ``httpx.AsyncClient`` for
                the asynchronous client, to send requests with. It owns
                proxies, TLS and connection limits, and is not closed by
                this client.
            user_agent: Replaces the default ``User-Agent`` header.
            timeout: Seconds allowed for each step of an attempt (connect,
                send, read, wait for a connection), or an ``httpx.Timeout``.
                Left out, the ``http_client`` decides: the default client
                allows 30 seconds, and a client you pass in allows httpx's
                5 seconds unless it has a timeout of its own. ``None`` is the
                same as leaving it out: for no limit, pass
                ``httpx.Timeout(None)``.
            max_retries: How often a failed request is sent again. A GET, a
                HEAD or a query is repeated after a network failure, a
                timeout or a 408, 429, 500, 502, 503 or 504 response. Any
                other request is only repeated when the server did not act
                on it: the connection could not be opened, or the response
                is 408 or 429.
        """
        try:
            self._base_url = httpx.URL(str(base_url))
        except httpx.InvalidURL:
            self._base_url = httpx.URL()
        if self._base_url.scheme not in ("http", "https") or not self._base_url.host:
            # The value is left out: a base URL that is refused can still carry credentials.
            raise ValueError("base_url must be an absolute http(s) URL")
        if self._base_url.userinfo:
            # httpx writes the URL of every request to its log, credentials included.
            raise ValueError(
                "base_url must not hold a user name or a password: pass token, or an http_client that has auth"
            )
        if not isinstance(max_retries, int) or max_retries < 0:
            raise ValueError(f"max_retries must be a whole number that is not negative: got {max_retries!r}")
        if timeout is not None and not isinstance(timeout, (int, float, httpx.Timeout)):
            raise TypeError(f"timeout must be a number of seconds or an httpx.Timeout: got {type(timeout).__name__}")
        if isinstance(timeout, (int, float)) and not 0 < timeout < float("inf"):
            raise ValueError(f"timeout must be more than 0, or httpx.Timeout(None) for no limit: got {timeout!r}")
        if token is not None and not isinstance(token, str):
            raise TypeError(f"token must be a str: got {type(token).__name__}")
        if token and not (token.isascii() and token.isprintable() and token == token.strip()):
            # httpx would refuse the header at the first request and print the token in its error.
            raise ValueError("token must be printable ASCII without a space or a line break at either end")
        if http_client is not None:
            if not isinstance(http_client, self._http_class):
                raise TypeError(f"{type(self).__name__} needs an httpx.{self._http_class.__name__} as http_client")
            # httpx sends its own auth in the Authorization header, in place of the token.
            if token and http_client.auth is not None:
                raise ValueError("token cannot be combined with an http_client that has auth")
        self._token = token
        self._user_agent = user_agent or _user_agent()
        self._timeout = timeout
        self._max_retries = max_retries
        self._owns_http = http_client is None
        self._http: _HttpT = self._http_class(timeout=DEFAULT_TIMEOUT) if http_client is None else http_client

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
            # quote() also takes bytes, and b".." is not equal to "..".
            if not isinstance(value, str):
                raise TypeError(f"{name} must be a str: got {type(value).__name__}")
            # httpx resolves dot segments, so "." or ".." would address another resource.
            if value in ("", ".", ".."):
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

        timeout = httpx.USE_CLIENT_DEFAULT if self._timeout is None else self._timeout
        return self._http.build_request(method, url, params=params, headers=headers, content=content, timeout=timeout)

    def _follow_redirects(self, method: str) -> bool:
        # A write that was redirected has already been carried out. If the redirect target then
        # failed, sending the write again would repeat it, so a redirect is reported instead.
        return method in READ_METHODS and self._http.follow_redirects

    def _retry_in(
        self, method: str, path: str, attempt: int, failure: httpx.Response | httpx.TransportError
    ) -> float | None:
        delay = _retry_delay(method, path, attempt, self._max_retries, failure)
        if delay is not None:
            reason = failure.status_code if isinstance(failure, httpx.Response) else type(failure).__name__
            # The path is the template of the operation, so the log line holds no ID.
            logger.info(
                "%s %s failed with %s: retry %d of %d in %.1f seconds",
                method,
                path,
                reason,
                attempt + 1,
                self._max_retries,
                delay,
            )
        return delay


class BaseClient(_Transport[httpx.Client]):
    _http_class = httpx.Client

    def _send(self, method: str, path: str, options: RequestOptions, on_success: Callable[[httpx.Response], _T]) -> _T:
        # Built once, so every attempt sends the same bytes even if the caller changes its objects.
        request = self._build_request(method, path, **options)
        attempt = 0
        while True:
            try:
                # The body is read after the status is known: a rejected request is sent again
                # without waiting for its body, and a huge error body is not loaded whole.
                response = self._http.send(request, stream=True, follow_redirects=self._follow_redirects(method))
                delay = self._retry_in(method, path, attempt, response)
                if delay is None:
                    return self._finish(response, on_success)
                response.close()
            except httpx.TransportError as error:
                delay = self._retry_in(method, path, attempt, error)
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
        return _not_a_web_page(b"".join(chunks))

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
        with closing(self._send(method, path, options, self._leave_open)) as response:
            yield response

    def close(self) -> None:
        if self._owns_http:
            self._http.close()

    def __enter__(self) -> Self:
        return self

    def __exit__(self, *exc_info: object) -> None:
        self.close()


class AsyncBaseClient(_Transport[httpx.AsyncClient]):
    _http_class = httpx.AsyncClient

    async def _send(
        self, method: str, path: str, options: RequestOptions, on_success: Callable[[httpx.Response], Awaitable[_T]]
    ) -> _T:
        request = self._build_request(method, path, **options)
        attempt = 0
        while True:
            try:
                response = await self._http.send(request, stream=True, follow_redirects=self._follow_redirects(method))
                delay = self._retry_in(method, path, attempt, response)
                if delay is None:
                    return await self._finish(response, on_success)
                await response.aclose()
            except httpx.TransportError as error:
                delay = self._retry_in(method, path, attempt, error)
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
        return _not_a_web_page(b"".join(chunks))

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
        async with aclosing(await self._send(method, path, options, self._leave_open)) as response:
            yield response

    async def aclose(self) -> None:
        if self._owns_http:
            await self._http.aclose()

    async def __aenter__(self) -> Self:
        return self

    async def __aexit__(self, *exc_info: object) -> None:
        await self.aclose()


class Resource:
    def __init__(self, client: BaseClient) -> None:
        self._client = client


class AsyncResource:
    def __init__(self, client: AsyncBaseClient) -> None:
        self._client = client


_PageT = TypeVar("_PageT", bound=BaseModel)


def _first_page(page: _PageT | None, page_class: type[_PageT]) -> _PageT:
    if page is None:
        return page_class(size=LIST_ALL_PAGE_SIZE)
    # A numbered page given to a list that is paged by cursor would only fail once the
    # list has a second page.
    if not isinstance(page, page_class):
        raise TypeError(f"page must be a {page_class.__name__}: got {type(page).__name__}")
    if getattr(page, "after", None) is not None and getattr(page, "before", None) is not None:
        raise ValueError("cursor pagination cannot use both after and before")
    # A page number only means something together with the size it was counted in.
    if getattr(page, "size", None) is None and getattr(page, "number", None) is None:
        return page.model_copy(update={"size": LIST_ALL_PAGE_SIZE})
    return page


def _next_page(page: _PageT, response: Any) -> _PageT | None:
    """Return the page to request after ``response``, or None when the list is exhausted."""
    meta = response.meta.page
    if not response.data:
        return None
    if isinstance(page, PageParams):
        if len(response.data) < meta.size or meta.number * meta.size >= meta.total:
            return None
        return page.model_copy(update={"number": meta.number + 1})
    # A cursor walk keeps the direction the caller started with: `before` walks backward.
    backward = getattr(page, "before", None) is not None
    direction, cursor = ("before", meta.previous) if backward else ("after", meta.next)
    if not cursor:
        return None
    if cursor == getattr(page, direction, None):
        raise OpenMeterError(f"pagination did not advance: the server answered cursor {cursor!r} with itself")
    return page.model_copy(update={direction: cursor})


def paginate(fetch: Callable[[_PageT], Any], page: _PageT | None, page_class: type[_PageT]) -> Iterator[Any]:
    page = _first_page(page, page_class)
    for _ in range(MAX_PAGES):
        response = fetch(page)
        yield from response.data
        next_page = _next_page(page, response)
        if next_page is None:
            return
        page = next_page
    raise OpenMeterError(f"pagination did not end within {MAX_PAGES} pages")


async def paginate_async(
    fetch: Callable[[_PageT], Awaitable[Any]], page: _PageT | None, page_class: type[_PageT]
) -> AsyncIterator[Any]:
    page = _first_page(page, page_class)
    for _ in range(MAX_PAGES):
        response = await fetch(page)
        for item in response.data:
            yield item
        next_page = _next_page(page, response)
        if next_page is None:
            return
        page = next_page
    raise OpenMeterError(f"pagination did not end within {MAX_PAGES} pages")
