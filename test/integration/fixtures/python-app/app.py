"""Tiny Flask app for test/integration/docker-smoke.sh."""
import requests  # noqa: F401  # present so `loghub install python` selects its instrumentor
from apscheduler.schedulers.background import BackgroundScheduler
from flask import Flask

app = Flask(__name__)


@app.get("/")
def index():
    return {"status": "ok"}


def tick():  # traced only through LOGHUB_TRACE_FUNCTIONS=app:tick
    return "ok"


def heartbeat():  # APScheduler job: traced as "job heartbeat"
    tick()


scheduler = BackgroundScheduler()
scheduler.add_job(heartbeat, "interval", seconds=1, id="heartbeat")
scheduler.start()
