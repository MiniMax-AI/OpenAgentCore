#!/usr/bin/env python3
"""The id and version of a bundled harness name one set of files across releases.

Fails when the files under the directory of an entry in harnesses/harnesses.json differ
from the latest release tag while the entry's version is the one it had there, or when the
directory's package.json gives another version than the entry. Run from the repository's
root.
"""
import json
import os
import subprocess
import sys


def git(*args):
    return subprocess.run(["git", *args], capture_output=True, text=True)


def at(tag, path):
    out = git("show", f"{tag}:{path}")
    return json.loads(out.stdout) if out.returncode == 0 else None


tags = git("tag", "--list", "v[0-9]*", "--sort=-v:refname").stdout.split()
if not tags:
    sys.exit("FAIL: no release tag (v*) to compare the bundled harnesses with; fetch the tags")
tag = tags[0]
with open("harnesses/harnesses.json", encoding="utf-8") as f:
    entries = json.load(f)["harnesses"]
before = {e["id"]: e["version"] for e in (at(tag, "harnesses/harnesses.json") or {}).get("harnesses", [])}
failed = False
for e in entries:
    path = "harnesses/" + e["dir"]
    package = os.path.join(path, "package.json")
    if os.path.exists(package):
        with open(package, encoding="utf-8") as f:
            version = json.load(f).get("version")
        if version != e["version"]:
            print(f"FAIL: {package} gives version {version}, and harnesses/harnesses.json {e['version']}", file=sys.stderr)
            failed = True
    if git("diff", "--quiet", tag, "--", path).returncode == 0:
        continue
    # A release before the manifest kept the version in package.json only.
    was = before.get(e["id"]) or (at(tag, package) or {}).get("version")
    if was == e["version"]:
        print(f"FAIL: the files under {path} differ from {tag}, and {e['id']} is still version {was}; give it a new version", file=sys.stderr)
        failed = True
sys.exit(1 if failed else 0)
