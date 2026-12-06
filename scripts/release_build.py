#!/usr/bin/env python3
"""Build the prebuilt binaries of a release, with their checksums.

    python3 scripts/release_build.py 0.1.0          # into dist/

For each platform it builds a static binary and packs it, with LICENSE,
README.md and CHANGELOG.md, into holdfast_<version>_<os>_<arch>.tar.gz; then
it writes SHA256SUMS. The archives are reproducible: the same commit and Go
version give the same bytes (file times come from the commit, owners are 0,
gzip carries no time stamp). Standard library only.

Windows is not built: the test suite does not yet pass there reliably (it is
an experimental job in CI). "go install" works there for anyone who wants to
try it.
"""

import gzip
import hashlib
import io
import os
import shutil
import subprocess
import sys
import tarfile

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
PLATFORMS = [("linux", "amd64"), ("linux", "arm64"), ("darwin", "amd64"), ("darwin", "arm64")]
EXTRA_FILES = ["LICENSE", "README.md", "CHANGELOG.md"]


def commit_time():
    if os.environ.get("SOURCE_DATE_EPOCH"):
        return int(os.environ["SOURCE_DATE_EPOCH"])
    out = subprocess.run(["git", "log", "-1", "--format=%ct"], cwd=ROOT, capture_output=True, text=True, check=True)
    return int(out.stdout.strip())


def build(version, goos, goarch, out):
    env = dict(os.environ, GOOS=goos, GOARCH=goarch, CGO_ENABLED="0")
    subprocess.run(["go", "build", "-trimpath", "-ldflags", f"-s -w -X main.version={version}",
                    "-o", out, "./cmd/holdfast"], cwd=ROOT, env=env, check=True)


def pack(archive, folder, members, mtime):
    """Write a .tar.gz whose bytes depend only on the members' contents."""
    raw = io.BytesIO()
    with tarfile.open(fileobj=raw, mode="w", format=tarfile.PAX_FORMAT) as tar:
        for name, path, mode in sorted(members):
            info = tarfile.TarInfo(f"{folder}/{name}")
            info.size, info.mode, info.mtime = os.path.getsize(path), mode, mtime
            info.uid = info.gid = 0
            info.uname = info.gname = ""
            with open(path, "rb") as f:
                tar.addfile(info, f)
    with open(archive, "wb") as f, gzip.GzipFile(filename="", mode="wb", fileobj=f, mtime=0, compresslevel=9) as gz:
        gz.write(raw.getvalue())


def sha256(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def main():
    if len(sys.argv) != 2 or sys.argv[1].startswith("v"):
        sys.exit("usage: release_build.py VERSION   (for example 0.1.0, without the v)")
    version = sys.argv[1]
    dist = os.path.join(ROOT, "dist")
    work = os.path.join(dist, "work")
    shutil.rmtree(dist, ignore_errors=True)
    os.makedirs(work)
    mtime = commit_time()
    archives = []
    for goos, goarch in PLATFORMS:
        name = f"holdfast_{version}_{goos}_{goarch}"
        binary = os.path.join(work, name, "holdfast")
        print(f"building {goos}/{goarch}", flush=True)
        build(version, goos, goarch, binary)
        members = [("holdfast", binary, 0o755)] + [(f, os.path.join(ROOT, f), 0o644) for f in EXTRA_FILES]
        archive = os.path.join(dist, name + ".tar.gz")
        pack(archive, name, members, mtime)
        archives.append(archive)
    shutil.rmtree(work)
    with open(os.path.join(dist, "SHA256SUMS"), "w", encoding="utf-8") as f:
        for archive in archives:
            f.write(f"{sha256(archive)}  {os.path.basename(archive)}\n")
    print(open(os.path.join(dist, "SHA256SUMS"), encoding="utf-8").read(), end="")


if __name__ == "__main__":
    main()
