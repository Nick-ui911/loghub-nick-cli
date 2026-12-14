"""Tiny Flask app for test/integration/docker-smoke.sh."""
import requests  # noqa: F401  # present so `loghub install python` selects its instrumentor
from flask import Flask

app = Flask(__name__)


@app.get("/")
def index():
    return {"status": "ok"}
