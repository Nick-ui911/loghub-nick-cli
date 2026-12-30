"""App log records over OTLP, with the trace and span they were logged in.

Wraps logging.Logger.callHandlers, which every logger runs once per record after its
level check, whatever its handlers and its propagate setting. The record goes to the
OpenTelemetry LoggingHandler first, then to the app's own handlers unchanged, so the
app's output stays as it was. The SDK's batch processor exports it from a background
thread; its queue is bounded and drops records when full, so a slow or unreachable
collector never blocks the app. Records from opentelemetry.* and loghub.* loggers are
not exported, and nothing logged during an export reaches any handler, so there is no
recursion and no new output.

On unless OTEL_LOGS_EXPORTER is none (`loghub run python` sets it from LOGHUB_LOGS).
"""

import logging
import os
import threading

from . import log

# Records from these loggers are not exported: the exporter's own errors would loop back.
_SKIP = ("opentelemetry", "loghub")


def install():
    if not {e.strip() for e in os.environ.get("OTEL_LOGS_EXPORTER", "").split(",")} - {"", "none"}:
        return
    original = logging.Logger.callHandlers
    if getattr(original, "_loghub_logs", False):
        return
    from opentelemetry.instrumentation.logging.handler import LoggingHandler

    handler = LoggingHandler(log_code_attributes=True)
    busy = threading.local()

    def callHandlers(self, record):  # noqa: N802 - the name logging calls
        if getattr(busy, "on", False):
            # Logged while a record is being exported, such as the SDK's "Invalid type for
            # attribute" for an extra= object: LogHub's noise, which the app never had.
            return None
        if str(record.name).split(".", 1)[0] not in _SKIP:
            failure = None
            busy.on = True
            try:
                handler.emit(record)
            except Exception as e:  # noqa: BLE001 - never reaches the app
                failure = e
            finally:
                busy.on = False
            if failure:
                _warn_once(failure)
        return original(self, record)

    callHandlers._loghub_logs = True
    logging.Logger.callHandlers = callHandlers


_warned = []


def _warn_once(e):
    if not _warned:
        _warned.append(True)
        log.warning("LogHub: could not export a log record (%s: %s); further failures are silent", type(e).__name__, e)
