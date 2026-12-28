# Disposable image for test/integration/docker-smoke.sh. The build context is a
# temp dir holding this directory's files plus the linux/amd64 binary as ./loghub.
FROM python:3.12-slim@sha256:5b5fe805d367f8f5a359ded6ab2652b7f9a206453ee6ee789c0045ba6ec15016
ENV PYTHONUNBUFFERED=1
WORKDIR /app
COPY loghub /usr/local/bin/loghub
COPY requirements.txt app.py loghub.toml ./
RUN pip install --no-cache-dir -r requirements.txt && loghub install python
EXPOSE 8000
ENTRYPOINT ["loghub", "run", "python", "--", "gunicorn", "app:app", "--bind", "0.0.0.0:8000", "--workers", "2", "--access-logfile", "-"]
