#!/usr/bin/env python3
"""Check that every place that states Holdfast's version agrees.

    python3 scripts/release_check.py            # all of them agree with each other
    python3 scripts/release_check.py v0.1.0     # ...and with this tag

The release workflow runs it with the tag being released, so a tag that does
not match the SDKs, server.json and the changelog builds nothing. Standard
library only.
"""

import json
import os
import re
import sys

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))


def read(path):
    with open(os.path.join(ROOT, path), encoding="utf-8") as f:
        return f.read()


def one(pattern, path):
    found = re.findall(pattern, read(path), flags=re.M)
    if len(found) != 1:
        sys.exit(f"{path}: expected one match for {pattern!r}, found {len(found)}")
    return found[0]


def versions():
    package = json.loads(read("sdk/typescript/package.json"))
    lock = json.loads(read("sdk/typescript/package-lock.json"))
    server = json.loads(read("server.json"))
    image = [p["identifier"] for p in server["packages"] if p["registryType"] == "oci"]
    changelog = re.findall(r"^## \[(\d+\.\d+\.\d+[^\]]*)\]", read("CHANGELOG.md"), flags=re.M)
    return {
        "sdk/python/pyproject.toml": one(r'^version = "([^"]+)"', "sdk/python/pyproject.toml"),
        "sdk/python/holdfast/__init__.py": one(r'^__version__ = "([^"]+)"', "sdk/python/holdfast/__init__.py"),
        "sdk/python/holdfast/client.py (User-Agent)": one(r'^_VERSION = "([^"]+)"', "sdk/python/holdfast/client.py"),
        "sdk/typescript/package.json": package["version"],
        "sdk/typescript/package-lock.json": lock["version"],
        "sdk/typescript/package-lock.json (root package)": lock["packages"][""]["version"],
        "server.json": server["version"],
        "server.json (image tag)": image[0].rsplit(":", 1)[1] if len(image) == 1 else "missing",
        "CHANGELOG.md (latest release section)": changelog[0] if changelog else "missing",
    }


def main():
    found = versions()
    want = sys.argv[1].removeprefix("v") if len(sys.argv) > 1 else found["sdk/python/pyproject.toml"]
    wrong = {where: v for where, v in found.items() if v != want}
    image = json.loads(read("server.json"))["packages"][0]["identifier"]
    if not image.startswith("ghcr.io/ravistakumar/holdfast:"):
        wrong["server.json (image name)"] = image
    if not re.search(r'io\.modelcontextprotocol\.server\.name="' + re.escape(json.loads(read("server.json"))["name"]) + '"',
                     read("Dockerfile")):
        wrong["Dockerfile (io.modelcontextprotocol.server.name label)"] = "does not match server.json name"
    for copy in ("sdk/python/LICENSE", "sdk/typescript/LICENSE"):
        if read(copy) != read("LICENSE"):
            wrong[copy] = "differs from LICENSE (copy it again)"
    for where, v in wrong.items():
        print(f"{where}: {v}, want {want}")
    if wrong:
        sys.exit(1)
    print(f"version {want}: SDKs, server.json, Dockerfile label and CHANGELOG agree; SDK licences match")


if __name__ == "__main__":
    main()
