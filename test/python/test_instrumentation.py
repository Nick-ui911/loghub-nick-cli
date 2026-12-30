"""Tests for LogHub's Python package (internal/python/loghub_instrumentation).

Run by test/python/run.sh in a container where `loghub install python` installed the
package next to APScheduler and clickhouse-connect. Spans go to an in-memory exporter.
"""

import asyncio
import concurrent.futures
import functools
import http.server
import io
import logging
import os
import subprocess
import sys
import tempfile
import textwrap
import threading
import types
import unittest
from unittest import mock

from opentelemetry import trace
from opentelemetry._logs import set_logger_provider
from opentelemetry.sdk.logs import LoggerProvider
from opentelemetry.sdk.logs.export import InMemoryLogRecordExporter, SimpleLogRecordProcessor
from opentelemetry.sdk.trace import TracerProvider
from opentelemetry.sdk.trace.export import SimpleSpanProcessor
from opentelemetry.sdk.trace.export.in_memory_span_exporter import InMemorySpanExporter
from opentelemetry.trace import SpanKind, StatusCode

TMP = tempfile.mkdtemp()
sys.path.insert(0, TMP)


def write(name, src):
    path = os.path.join(TMP, name)
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w") as f:
        f.write(textwrap.dedent(src))


write("samplemod.py", """\
    CONST = 5

    def sync_fn(x):
        return x * 2

    async def async_fn(x):
        return x + 1

    def failing():
        raise ValueError("boom")

    def gen():
        yield 1

    class K:
        def method(self):
            return "m"

        @staticmethod
        def smethod():
            return "s"

        @classmethod
        def cmethod(cls):
            return cls.__name__
""")
write("sampleuser.py", "from samplemod import sync_fn\n\ndef call():\n    return sync_fn(21)\n")
write("samplepkg/__init__.py", "")

os.environ["LOGHUB_TRACE_FUNCTIONS"] = (
    "samplemod:sync_fn, samplemod:async_fn samplemod:failing samplemod:K.method samplemod:K.smethod "
    "samplemod:K.cmethod samplemod:gen samplemod:CONST samplemod:missing badentry nosuchmodule_xyz:f samplepkg.nosuch:f"
)


class Capture(logging.Handler):
    def __init__(self):
        super().__init__()
        self.messages = []

    def emit(self, record):
        self.messages.append(record.getMessage())


warnings = Capture()
logging.getLogger("loghub.instrumentation").addHandler(warnings)

exporter = InMemorySpanExporter()
provider = TracerProvider()
provider.add_span_processor(SimpleSpanProcessor(exporter))
trace.set_tracer_provider(provider)

from opentelemetry.instrumentation.requests import RequestsInstrumentor  # noqa: E402
from opentelemetry.instrumentation.threading import ThreadingInstrumentor  # noqa: E402
from opentelemetry.instrumentation.urllib3 import URLLib3Instrumentor  # noqa: E402

ThreadingInstrumentor().instrument()
RequestsInstrumentor().instrument()
URLLib3Instrumentor().instrument()

import loghub_instrumentation  # noqa: E402
from loghub_instrumentation import LogHubInstrumentor, _functions, _logs  # noqa: E402

LogHubInstrumentor().instrument()


def spans(prefix=""):
    return [s for s in exporter.get_finished_spans() if s.name.startswith(prefix)]


def one(test, name):
    found = [s for s in exporter.get_finished_spans() if s.name == name]
    test.assertEqual(len(found), 1, f"spans named {name!r}: {[s.name for s in exporter.get_finished_spans()]}")
    return found[0]


class Functions(unittest.TestCase):
    def setUp(self):
        exporter.clear()

    def test_plain_function(self):
        import samplemod

        self.assertEqual(samplemod.sync_fn(2), 4)
        s = one(self, "samplemod.sync_fn")
        self.assertEqual(s.kind, SpanKind.INTERNAL)
        self.assertEqual(dict(s.attributes), {"code.namespace": "samplemod", "code.function": "sync_fn"})

    def test_from_import_after_module_import(self):
        import sampleuser

        self.assertEqual(sampleuser.call(), 42)
        one(self, "samplemod.sync_fn")

    def test_async_function(self):
        import samplemod

        self.assertEqual(asyncio.run(samplemod.async_fn(1)), 2)
        one(self, "samplemod.async_fn")

    def test_exception_is_recorded_and_reraised_unchanged(self):
        import samplemod

        with self.assertRaises(ValueError) as cm:
            samplemod.failing()
        self.assertEqual(str(cm.exception), "boom")
        s = one(self, "samplemod.failing")
        self.assertEqual(s.status.status_code, StatusCode.ERROR)
        self.assertEqual(s.events[0].attributes["exception.type"], "ValueError")

    def test_methods(self):
        import samplemod

        k = samplemod.K()
        self.assertEqual((k.method(), samplemod.K.smethod(), k.smethod(), samplemod.K.cmethod(), k.cmethod()), ("m", "s", "s", "K", "K"))
        self.assertEqual(sorted(s.name for s in spans("samplemod.K.")),
                         ["samplemod.K.cmethod", "samplemod.K.cmethod", "samplemod.K.method", "samplemod.K.smethod", "samplemod.K.smethod"])
        self.assertEqual(one(self, "samplemod.K.method").attributes["code.namespace"], "samplemod.K")

    def test_skipped_and_bad_entries_warn_and_change_nothing(self):
        import samplemod
        import samplepkg  # noqa: F401 - triggers the check for samplepkg.nosuch

        self.assertEqual(list(samplemod.gen()), [1])
        self.assertEqual(samplemod.CONST, 5)
        self.assertEqual(spans("samplemod.gen"), [])
        text = "\n".join(warnings.messages)
        for want in ("malformed entry 'badentry'", "module 'nosuchmodule_xyz' not found", "skipping 'samplemod:gen'",
                     "samplemod:CONST", "samplemod:missing", "module 'samplepkg.nosuch' not found"):
            self.assertIn(want, text)

    def test_failure_while_wrapping_leaves_the_original(self):
        mod = types.ModuleType("failmod")
        mod.f = lambda: 1
        original = mod.f
        with mock.patch.object(_functions, "_wrap", side_effect=RuntimeError("broken")):
            loghub_instrumentation.safe("failmod:f", functools.partial(_functions._patch, "failmod:f", "f"))(mod)
        self.assertIs(mod.f, original)
        self.assertEqual(mod.f(), 1)
        self.assertIn("could not instrument failmod:f (RuntimeError: broken)", "\n".join(warnings.messages))


class EntryPoint(unittest.TestCase):
    def test_opentelemetry_instrument_loads_the_package(self):
        env = dict(os.environ, PYTHONPATH=TMP, LOGHUB_TRACE_FUNCTIONS="samplemod:sync_fn", OTEL_SERVICE_NAME="t",
                   OTEL_TRACES_EXPORTER="console", OTEL_METRICS_EXPORTER="none", OTEL_LOGS_EXPORTER="none")
        out = subprocess.run(["opentelemetry-instrument", sys.executable, "-c", "import samplemod; samplemod.sync_fn(1)"],
                             env=env, capture_output=True, text=True, timeout=60, check=True)
        self.assertIn('"name": "samplemod.sync_fn"', out.stdout)


class Logs(unittest.TestCase):
    """Every logger's records go over OTLP with their trace context; the app's output stays as it was."""

    @classmethod
    def setUpClass(cls):
        cls.exported = InMemoryLogRecordExporter()
        logger_provider = LoggerProvider()
        logger_provider.add_log_record_processor(SimpleLogRecordProcessor(cls.exported))
        set_logger_provider(logger_provider)
        with mock.patch.dict(os.environ, OTEL_LOGS_EXPORTER="otlp"):
            _logs.install()
            _logs.install()  # a second install must not export twice
        # Like a dictConfig logger with its own handler and propagate: false.
        cls.out = io.StringIO()
        handler = logging.StreamHandler(cls.out)
        handler.setFormatter(logging.Formatter("%(levelname)s %(name)s: %(message)s"))
        cls.app = logging.getLogger("collectors")
        cls.app.addHandler(handler)
        cls.app.setLevel(logging.INFO)
        cls.app.propagate = False

    def setUp(self):
        self.exported.clear()
        self.out.seek(0)
        self.out.truncate()

    def records(self):
        return [(r.instrumentation_scope.name, r.log_record.body) for r in self.exported.get_finished_logs()]

    def test_propagate_false_logger_and_root_in_a_span(self):
        with tracer().start_as_current_span("request") as span:
            self.app.info("lag %dms", 250)
            logging.getLogger().warning("root says hi")
        self.assertEqual(self.records(), [("collectors", "lag 250ms"), ("root", "root says hi")])
        ctx = span.get_span_context()
        for r in self.exported.get_finished_logs():
            self.assertEqual((r.log_record.trace_id, r.log_record.span_id), (ctx.trace_id, ctx.span_id))
        first = self.exported.get_finished_logs()[0].log_record
        self.assertEqual((first.severity_text, first.attributes["code.function.name"]), ("INFO", "test_propagate_false_logger_and_root_in_a_span"))
        self.assertEqual(self.out.getvalue(), "INFO collectors: lag 250ms\n")

    def test_below_level_own_and_opentelemetry_loggers_are_not_exported(self):
        self.app.debug("below the logger's level")
        logging.getLogger("opentelemetry.sdk.test").warning("sdk noise")
        logging.getLogger("loghub.instrumentation").warning("loghub noise")
        self.assertEqual(self.records(), [])

    def test_exception(self):
        try:
            {}["missing"]
        except KeyError:
            self.app.exception("lookup failed")
        a = self.exported.get_finished_logs()[0].log_record.attributes
        self.assertEqual((a["exception.type"], a["exception.message"]), ("KeyError", "missing"))
        self.assertIn("Traceback", a["exception.stacktrace"])

    def test_object_extra_adds_no_output(self):
        class Obj:
            def __repr__(self):
                return "<Obj>"

        with mock.patch.object(sys, "stderr", io.StringIO()) as err:  # where the SDK's "Invalid type" warning would go
            self.app.info("with extra", extra={"obj": Obj()})
        self.assertEqual(self.exported.get_finished_logs()[0].log_record.attributes["obj"], "<Obj>")
        self.assertEqual((self.out.getvalue(), err.getvalue()), ("INFO collectors: with extra\n", ""))

    def test_export_failure_never_reaches_the_app(self):
        with mock.patch("opentelemetry.instrumentation.logging.handler.LoggingHandler.emit", side_effect=RuntimeError("broken")):
            self.app.info("still logged")
            self.app.info("again")
        self.assertEqual(self.out.getvalue(), "INFO collectors: still logged\nINFO collectors: again\n")
        self.assertEqual(sum("could not export a log record (RuntimeError: broken)" in m for m in warnings.messages), 1)


def tracer():
    return trace.get_tracer("test")


class LogsEntryPoint(unittest.TestCase):
    """Under opentelemetry-instrument with the settings `loghub run python` gives."""

    SCRIPT = textwrap.dedent("""\
        import logging, os
        from opentelemetry._logs import get_logger_provider
        print("wrapped", getattr(logging.Logger.callHandlers, "_loghub_logs", False))
        print("root handlers", logging.getLogger().handlers)
        logging.getLogger("app").warning("hello-once")
        pid = os.fork()
        if pid == 0:  # like a gunicorn worker: exports its own records, not the parent's
            logging.getLogger("app").warning("from-child")
            get_logger_provider().force_flush()
            os._exit(0)
        os.waitpid(pid, 0)
        get_logger_provider().force_flush()
    """)

    def test_on_unless_exporter_is_none(self):
        for exporter, on in (("console", True), ("none", False)):
            env = dict(os.environ, OTEL_SERVICE_NAME="t", OTEL_TRACES_EXPORTER="none", OTEL_METRICS_EXPORTER="none",
                       OTEL_LOGS_EXPORTER=exporter, OTEL_PYTHON_LOG_AUTO_INSTRUMENTATION="false")
            out = subprocess.run(["opentelemetry-instrument", sys.executable, "-c", self.SCRIPT],
                                 env=env, capture_output=True, text=True, timeout=60, check=True).stdout
            self.assertIn(f"wrapped {on}", out)
            self.assertIn("root handlers []", out)  # no second, root-only export path
            self.assertEqual((out.count('"body": "hello-once"'), out.count('"body": "from-child"')), (int(on), int(on)), out)


class Server(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.send_header("Content-Length", "0")
        self.end_headers()

    def log_message(self, *args):
        pass


def pool_child():
    import samplemod

    return samplemod.sync_fn(1)


def ok_job():
    return "ok"


def failing_job():
    raise ValueError("job failed")


@unittest.skipUnless(os.environ.get("WANT_APSCHEDULER"), "APScheduler not installed")
class APScheduler(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        from apscheduler.events import EVENT_JOB_ERROR, EVENT_JOB_EXECUTED
        from apscheduler.schedulers.background import BackgroundScheduler

        cls.done = {}
        cls.sched = BackgroundScheduler()
        cls.sched.add_listener(lambda e: cls.done.setdefault(e.job_id, threading.Event()).set(), EVENT_JOB_EXECUTED | EVENT_JOB_ERROR)
        cls.sched.start()
        cls.http = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Server)
        threading.Thread(target=cls.http.serve_forever, daemon=True).start()

    @classmethod
    def tearDownClass(cls):
        cls.sched.shutdown()
        cls.http.shutdown()

    def setUp(self):
        exporter.clear()

    def run_job(self, func, job_id):
        self.done.setdefault(job_id, threading.Event())
        self.sched.add_job(func, id=job_id)
        self.assertTrue(self.done[job_id].wait(10), f"job {job_id} did not run")
        return one(self, f"job {job_id}")

    def test_successful_job(self):
        s = self.run_job(ok_job, "ok")
        self.assertEqual(s.kind, SpanKind.INTERNAL)
        self.assertIsNone(s.parent)
        self.assertEqual(s.attributes["job.id"], "ok")
        self.assertIn("ok_job", s.attributes["job.func"])
        self.assertIn("job.scheduled_run_time", s.attributes)
        self.assertNotEqual(s.status.status_code, StatusCode.ERROR)

    def test_failing_job(self):
        s = self.run_job(failing_job, "boom")
        self.assertEqual(s.status.status_code, StatusCode.ERROR)
        self.assertEqual(s.events[0].attributes["exception.type"], "ValueError")
        self.assertEqual(s.events[0].attributes["exception.message"], "job failed")

    def test_requests_call_is_a_child(self):
        import requests

        url = f"http://127.0.0.1:{self.http.server_port}/"
        s = self.run_job(lambda: requests.get(url, timeout=5), "http")
        get = [x for x in spans() if x.kind == SpanKind.CLIENT and x.parent and x.parent.span_id == s.context.span_id]
        self.assertEqual(len(get), 1, [x.name for x in spans()])

    def test_thread_pool_work_stays_in_the_trace(self):
        def job():
            with concurrent.futures.ThreadPoolExecutor(2) as pool:
                return pool.submit(pool_child).result()

        s = self.run_job(job, "pool")
        child = one(self, "samplemod.sync_fn")
        self.assertEqual(child.context.trace_id, s.context.trace_id)
        self.assertEqual(child.parent.span_id, s.context.span_id)

    def test_asyncio_job(self):
        from apscheduler.schedulers.asyncio import AsyncIOScheduler

        async def main():
            ran = asyncio.Event()

            async def ajob():
                ran.set()

            sched = AsyncIOScheduler()
            sched.start()
            sched.add_job(ajob, id="async")
            await asyncio.wait_for(ran.wait(), 10)
            await asyncio.sleep(0.3)
            sched.shutdown(wait=False)

        asyncio.run(main())
        one(self, "job async")


@unittest.skipUnless(os.environ.get("CLICKHOUSE_HOST"), "no ClickHouse server")
class ClickHouse(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        import clickhouse_connect

        cls.host = os.environ["CLICKHOUSE_HOST"]
        cls.client = clickhouse_connect.get_client(host=cls.host, username="default", password=os.environ.get("CLICKHOUSE_PASSWORD", ""))
        cls.client.command("CREATE TABLE IF NOT EXISTS loghub_t (x UInt32) ENGINE Memory")

    def setUp(self):
        exporter.clear()

    def one_ch(self, name):
        found = spans("clickhouse.")
        self.assertEqual([s.name for s in found], [name])
        s = found[0]
        self.assertEqual(s.kind, SpanKind.CLIENT)
        self.assertEqual(s.attributes["db.system"], "clickhouse")
        self.assertEqual(s.attributes["server.address"], self.host)
        self.assertEqual(s.attributes["server.port"], 8123)
        return s

    def test_query_with_http_child(self):
        self.client.query("SELECT 1")
        s = self.one_ch("clickhouse.query")
        self.assertEqual(s.attributes["db.statement"], "SELECT 1")
        http_children = [x for x in spans() if x.parent and x.parent.span_id == s.context.span_id]
        self.assertTrue(http_children, [x.name for x in spans()])

    def test_command(self):
        self.client.command("SELECT 2")
        self.assertEqual(self.one_ch("clickhouse.command").attributes["db.statement"], "SELECT 2")

    def test_insert(self):
        self.client.insert("loghub_t", [[1], [2]], column_names=["x"])
        self.assertEqual(self.one_ch("clickhouse.insert").attributes["db.statement"], "INSERT INTO loghub_t")

    def test_query_df(self):
        df = self.client.query_df("SELECT number FROM system.numbers LIMIT 3")
        self.assertEqual(len(df), 3)
        self.one_ch("clickhouse.query_df")

    def test_statement_is_truncated(self):
        self.client.query("SELECT 1 /* " + "x" * 3000 + " */")
        self.assertEqual(len(self.one_ch("clickhouse.query").attributes["db.statement"]), 2000)

    def test_bad_sql_is_an_error(self):
        with self.assertRaises(Exception):
            self.client.query("SELEC nope")
        self.assertEqual(self.one_ch("clickhouse.query").status.status_code, StatusCode.ERROR)


if __name__ == "__main__":
    unittest.main(verbosity=2)
