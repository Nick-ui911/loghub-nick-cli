#!/usr/bin/env python3
"""Packages the prebuilt loghub binaries as PyPI wheels (distribution "loghub-cli").

    python3 scripts/build_wheels.py v1.2.0 dist [--source-url https://github.com/Nick-ui911/loghub-nick-cli]

Reads dist/loghub-linux-{amd64,arm64} and writes one wheel per architecture into dist/.
The wheel holds no Python code: pip installs the static binary as the `loghub`
command (into the environment's bin/ directory), the way ruff and uv ship.
Standard library only.
"""

import argparse
import base64
import hashlib
import os
import re
import sys
import zipfile

NAME = "loghub-cli"
SUMMARY = "Onboard EC2 hosts and Python containers onto Grafana Loki/Prometheus/Tempo/Pyroscope telemetry"
# Static Go binaries need no particular libc, so one wheel covers glibc and musl (Alpine).
ARCHES = {
    "amd64": ["manylinux_2_17_x86_64", "manylinux2014_x86_64", "musllinux_1_1_x86_64"],
    "arm64": ["manylinux_2_17_aarch64", "manylinux2014_aarch64", "musllinux_1_1_aarch64"],
}


def pep440(tag):
    """v1.2.3 -> 1.2.3, v1.2.3-rc1 / v1.2.3-rc.1 -> 1.2.3rc1 (also a/alpha, b/beta)."""
    m = re.fullmatch(r"v?(\d+\.\d+\.\d+)(?:-?(a|alpha|b|beta|rc)\.?(\d+))?", tag)
    if not m:
        sys.exit(f"build_wheels: version {tag!r} is not vX.Y.Z or vX.Y.Z-(a|b|rc)N")
    base, pre, num = m.groups()
    return base + ({"alpha": "a", "beta": "b"}.get(pre, pre) + num if pre else "")


def record_hash(data):
    digest = base64.urlsafe_b64encode(hashlib.sha256(data).digest()).rstrip(b"=").decode()
    return f"sha256={digest}"


def build(version, arch, binary, readme, source_url, out_dir):
    dist = NAME.replace("-", "_")
    tags = [f"py3-none-{plat}" for plat in ARCHES[arch]]
    wheel_name = f"{dist}-{version}-py3-none-{'.'.join(ARCHES[arch])}.whl"
    info = f"{dist}-{version}.dist-info"

    metadata = [
        "Metadata-Version: 2.1",
        f"Name: {NAME}",
        f"Version: {version}",
        f"Summary: {SUMMARY}",
        "Classifier: Operating System :: POSIX :: Linux",
        "Classifier: Environment :: Console",
        "Classifier: Topic :: System :: Monitoring",
    ]
    if source_url:
        metadata.append(f"Project-URL: Source, {source_url}")
    metadata += ["Description-Content-Type: text/markdown", "", readme]
    files = [
        (f"{dist}-{version}.data/scripts/loghub", binary, 0o755),
        (f"{info}/METADATA", "\n".join(metadata).encode(), 0o644),
        (f"{info}/WHEEL", "\n".join(
            ["Wheel-Version: 1.0", "Generator: loghub build_wheels.py", "Root-Is-Purelib: false"]
            + [f"Tag: {t}" for t in tags]).encode() + b"\n", 0o644),
    ]
    record = "".join(f"{path},{record_hash(data)},{len(data)}\n" for path, data, _ in files)
    files.append((f"{info}/RECORD", (record + f"{info}/RECORD,,\n").encode(), 0o644))

    path = os.path.join(out_dir, wheel_name)
    with zipfile.ZipFile(path, "w", zipfile.ZIP_DEFLATED) as zf:
        for name, data, mode in files:
            zi = zipfile.ZipInfo(name, date_time=(1980, 1, 1, 0, 0, 0))  # reproducible
            zi.external_attr = (0o100000 | mode) << 16  # regular file + permissions
            zi.compress_type = zipfile.ZIP_DEFLATED
            zf.writestr(zi, data)
    return path


def main():
    p = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    p.add_argument("version", help="release tag, e.g. v1.2.0")
    p.add_argument("dist", help="directory with loghub-linux-<arch>; wheels are written here")
    p.add_argument("--source-url", default="", help="project URL shown on PyPI")
    p.add_argument("--readme", default=os.path.join(os.path.dirname(__file__), "..", "README.md"))
    a = p.parse_args()

    version = pep440(a.version)
    with open(a.readme, encoding="utf-8") as f:
        readme = f.read()
    for arch in ARCHES:
        with open(os.path.join(a.dist, f"loghub-linux-{arch}"), "rb") as f:
            binary = f.read()
        print(build(version, arch, binary, readme, a.source_url, a.dist))


if __name__ == "__main__":
    main()
