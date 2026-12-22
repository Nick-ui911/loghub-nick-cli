"""clickhouse-connect: one CLIENT span "clickhouse.<method>" per public client call.

Public methods are wrapped on every client class that defines them (0.7.x: Client,
HttpClient; 1.x also SyncBackendClient and the native AsyncClient). Public methods
call each other (query_df -> query, insert -> query for the column types), so a flag in
the OpenTelemetry context marks "already inside a clickhouse span": inner calls add no
span. The flag travels wherever the context does, including into executor threads.
"""

import functools
import inspect
from urllib.parse import urlsplit

import wrapt
from opentelemetry import context
from opentelemetry.trace import SpanKind

from . import safe, tracer

CLASSES = {
    "clickhouse_connect.driver.client": "Client",
    "clickhouse_connect.driver._backendclient": "SyncBackendClient",
    "clickhouse_connect.driver.httpclient": "HttpClient",
    "clickhouse_connect.driver.asyncclient": "AsyncClient",
}

METHODS = (
    "query", "query_np", "query_df", "query_arrow", "query_df_arrow", "raw_query", "command",
    "query_column_block_stream", "query_row_block_stream", "query_rows_stream", "query_np_stream",
    "query_df_stream", "query_arrow_stream", "query_df_arrow_stream", "raw_stream",
    "insert", "insert_df", "insert_arrow", "insert_df_arrow", "raw_insert",
)

MAX_STATEMENT = 2000

_INSIDE = context.create_key("loghub-clickhouse")


def install():
    for mod, cls in CLASSES.items():
        wrapt.register_post_import_hook(safe(f"clickhouse-connect {cls}", functools.partial(_patch, cls)), mod)


def _patch(cls_name, module):
    cls = getattr(module, cls_name, None)
    if cls is None:
        return
    for name in METHODS:
        fn = cls.__dict__.get(name)
        if fn is None or getattr(fn, "_loghub_traced", False):
            continue
        setattr(cls, name, _wrap(name, fn))


def _attributes(client, method, args, kwargs):
    try:
        attrs = {"db.system": "clickhouse"}
        if getattr(client, "database", None):
            attrs["db.name"] = str(client.database)
        url = urlsplit(getattr(client, "url", None) or getattr(client, "uri", None) or "")
        if url.hostname:
            attrs["server.address"] = url.hostname
        if url.port:
            attrs["server.port"] = url.port
        first = args[0] if args else kwargs.get("query", kwargs.get("cmd", kwargs.get("table")))
        if first is None and kwargs.get("context") is not None:
            ctx = kwargs["context"]
            first = getattr(ctx, "query", None) or getattr(ctx, "table", None)
        if isinstance(first, str):
            # inserts take a table name; the driver builds the INSERT itself
            stmt = f"INSERT INTO {first}" if "insert" in method else first
            attrs["db.statement"] = stmt[:MAX_STATEMENT]
        return attrs
    except Exception:  # noqa: BLE001
        return {"db.system": "clickhouse"}


def _wrap(method, fn):
    name = "clickhouse." + method

    if inspect.iscoroutinefunction(fn):

        @functools.wraps(fn)
        async def traced(self, *args, **kwargs):
            if context.get_value(_INSIDE):
                return await fn(self, *args, **kwargs)
            with tracer.start_as_current_span(name, kind=SpanKind.CLIENT, attributes=_attributes(self, method, args, kwargs)):
                token = context.attach(context.set_value(_INSIDE, True))
                try:
                    return await fn(self, *args, **kwargs)
                finally:
                    context.detach(token)

    else:

        @functools.wraps(fn)
        def traced(self, *args, **kwargs):
            if context.get_value(_INSIDE):
                return fn(self, *args, **kwargs)
            with tracer.start_as_current_span(name, kind=SpanKind.CLIENT, attributes=_attributes(self, method, args, kwargs)):
                token = context.attach(context.set_value(_INSIDE, True))
                try:
                    return fn(self, *args, **kwargs)
                finally:
                    context.detach(token)

    traced._loghub_traced = True
    return traced
