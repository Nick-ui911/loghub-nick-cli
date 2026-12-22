"""APScheduler 3.x: one INTERNAL span "job <id>" per job run.

The 3.x executors import run_job / run_coroutine_job by name, so the binding in each
executor module is replaced. The definitions in apscheduler.executors.base(_py3) stay
untouched: the replacements below look the originals up there, which keeps them
picklable for ProcessPoolExecutor and correct in any process.
"""

import importlib.metadata

import wrapt
from opentelemetry.trace import Status, StatusCode

from . import log, safe, tracer

# Executor modules that call run_job / run_coroutine_job (checked in 3.10.4 and 3.11.x).
EXECUTORS = ("pool", "asyncio", "debug", "gevent", "tornado", "twisted")

_skip = False


def install():
    wrapt.register_post_import_hook(safe("APScheduler", _check_version), "apscheduler")
    for name in EXECUTORS:
        mod = "apscheduler.executors." + name
        wrapt.register_post_import_hook(safe(mod, _patch), mod)


def _check_version(_module):
    global _skip
    version = importlib.metadata.version("apscheduler")
    if version.split(".")[0] != "3":
        _skip = True
        log.warning("LogHub: APScheduler %s is not supported (3.x only); jobs run untraced", version)


def _patch(module):
    if _skip:
        return
    if getattr(module, "run_job", None) not in (None, run_job):
        module.run_job = run_job
    if getattr(module, "run_coroutine_job", None) not in (None, run_coroutine_job):
        module.run_coroutine_job = run_coroutine_job


def _original(name):
    base = importlib.import_module("apscheduler.executors.base")
    if hasattr(base, name):
        return getattr(base, name)
    return getattr(importlib.import_module("apscheduler.executors.base_py3"), name)  # 3.10 and older


def _attributes(job, run_times):
    try:
        attrs = {"job.id": str(job.id), "job.name": str(job.name), "job.func": str(getattr(job, "func_ref", None) or job.func)}
        if run_times:
            attrs["job.scheduled_run_time"] = run_times[0].isoformat()
        return attrs
    except Exception:  # noqa: BLE001
        return {}


def _record(span, events):
    # run_job catches the job's exception and reports it as an event instead of raising.
    for event in events or ():
        exc = getattr(event, "exception", None)
        if exc is not None:
            span.record_exception(exc)
            span.set_status(Status(StatusCode.ERROR, f"{type(exc).__name__}: {exc}"))


def run_job(job, jobstore_alias, run_times, logger_name):
    with tracer.start_as_current_span(f"job {job.id}", attributes=_attributes(job, run_times)) as span:
        events = _original("run_job")(job, jobstore_alias, run_times, logger_name)
        _record(span, events)
        return events


async def run_coroutine_job(job, jobstore_alias, run_times, logger_name):
    with tracer.start_as_current_span(f"job {job.id}", attributes=_attributes(job, run_times)) as span:
        events = await _original("run_coroutine_job")(job, jobstore_alias, run_times, logger_name)
        _record(span, events)
        return events
