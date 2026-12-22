"""LOGHUB_TRACE_FUNCTIONS: one INTERNAL span per call of each listed function.

Entries are "module:qualname" (qualname may be "Class.method"), separated by commas
or whitespace. Each is wrapped right after its module finishes importing, so later
`from module import func` statements get the wrapper. Limits: a reference the module
stored during its own import (a dict, a registry) keeps the original, and spans carry
name and timing, not arguments.
"""

import functools
import importlib.util
import inspect
import os
import re

import wrapt

from . import log, safe, tracer

ENV = "LOGHUB_TRACE_FUNCTIONS"


def install():
    for entry in re.split(r"[\s,]+", os.environ.get(ENV, "").strip()):
        if not entry:
            continue
        module, sep, qualname = entry.partition(":")
        if not (sep and _dotted(module) and _dotted(qualname)):
            log.warning("LogHub: %s: ignoring malformed entry %r (want module:function or module:Class.method)", ENV, entry)
            continue
        _warn_if_missing(module, entry)
        wrapt.register_post_import_hook(safe(entry, functools.partial(_patch, entry, qualname)), module)


def _dotted(s):
    return bool(s) and all(p.isidentifier() for p in s.split("."))


def _warn_if_missing(module, entry):
    parts = module.split(".")
    top = parts[0]
    try:
        found = importlib.util.find_spec(top) is not None
    except Exception:  # noqa: BLE001 - unusual finders: assume it exists
        found = True
    # Servers such as gunicorn add the app directory to sys.path later, so also look in the cwd.
    if not found and not (os.path.exists(top + ".py") or os.path.isdir(top)):
        log.warning("LogHub: %s: module %r not found for entry %r; it is traced only if it gets imported later", ENV, top, entry)
    # Submodules are checked once their parent is imported, which avoids importing anything here.
    for i in range(1, len(parts)):
        parent, child = ".".join(parts[:i]), ".".join(parts[: i + 1])
        wrapt.register_post_import_hook(safe(entry, functools.partial(_check_child, child, entry)), parent)


def _check_child(child, entry, _parent):
    if importlib.util.find_spec(child) is None:
        log.warning("LogHub: %s: module %r not found for entry %r", ENV, child, entry)


def _patch(entry, qualname, module):
    *path, name = qualname.split(".")
    owner = module
    for attr in path:
        owner = getattr(owner, attr)
    raw = inspect.getattr_static(owner, name)
    kind = type(raw) if isinstance(raw, (staticmethod, classmethod)) else None
    fn = raw.__func__ if kind else raw
    if getattr(fn, "_loghub_traced", False):
        return
    if isinstance(fn, type) or not callable(fn):
        raise TypeError(f"{qualname} is not a function")
    if inspect.isgeneratorfunction(fn) or inspect.isasyncgenfunction(fn):
        log.warning("LogHub: %s: skipping %r: generators are not traced", ENV, entry)
        return
    namespace = ".".join([module.__name__, *path])
    traced = _wrap(fn, f"{module.__name__}.{qualname}", {"code.namespace": namespace, "code.function": name})
    setattr(owner, name, kind(traced) if kind else traced)


def _wrap(fn, span_name, attributes):
    # start_as_current_span records an exception, sets status ERROR and re-raises it unchanged.
    if inspect.iscoroutinefunction(fn):

        @functools.wraps(fn)
        async def traced(*args, **kwargs):
            with tracer.start_as_current_span(span_name, attributes=attributes):
                return await fn(*args, **kwargs)

    else:

        @functools.wraps(fn)
        def traced(*args, **kwargs):
            with tracer.start_as_current_span(span_name, attributes=attributes):
                return fn(*args, **kwargs)

    traced._loghub_traced = True
    return traced
