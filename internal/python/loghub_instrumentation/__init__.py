"""LogHub's own OpenTelemetry instrumentation, loaded by opentelemetry-instrument.

Adds spans for code that has no OpenTelemetry instrumentor, without service code:
APScheduler 3.x job runs, clickhouse-connect calls, and the functions named in
LOGHUB_TRACE_FUNCTIONS. Exports the app's log records over OTLP with their trace context. Every patch is fail-safe: an error while patching logs one
warning on the "loghub.instrumentation" logger and leaves the original in place.
"""

import importlib
import logging

from opentelemetry import trace
from opentelemetry.instrumentation.instrumentor import BaseInstrumentor

log = logging.getLogger("loghub.instrumentation")
tracer = trace.get_tracer("loghub.instrumentation")

_PARTS = ("_logs", "_apscheduler", "_clickhouse", "_functions")


def safe(what, hook):
    """Wrap a post-import hook so a failure never breaks the import that triggered it."""

    def run(module):
        try:
            hook(module)
        except Exception as e:  # noqa: BLE001 - must never reach the app
            log.warning("LogHub: could not instrument %s (%s: %s); it runs untraced", what, type(e).__name__, e)

    return run


class LogHubInstrumentor(BaseInstrumentor):
    def instrumentation_dependencies(self):
        return []  # always load; each part patches only libraries that get imported

    def _instrument(self, **kwargs):
        for part in _PARTS:
            try:
                importlib.import_module(__name__ + "." + part).install()
            except Exception as e:  # noqa: BLE001
                log.warning("LogHub: %s setup failed (%s: %s); continuing without it", part.lstrip("_"), type(e).__name__, e)

    def _uninstrument(self, **kwargs):
        pass  # opentelemetry-instrument never uninstruments; wrappers stay for the process lifetime
