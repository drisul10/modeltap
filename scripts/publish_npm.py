#!/usr/bin/env python3
"""Publishes the npm packages that scripts/release.py made in dist/npm. The packages of the systems go first, because
the main package needs them.

A version that npm already has is left out only when it is the same file, for example in a second try after an
error. When it is another file, someone else can own the name, and the script stops before the main package.

Usage: python3 scripts/publish_npm.py [folder]
"""
import json
import os
import subprocess
import sys

NPM = "npm.cmd" if os.name == "nt" else "npm"


def output(args, cwd):
    p = subprocess.run([NPM, *args, "--json"], cwd=cwd, capture_output=True, text=True)
    try:
        return p.returncode, json.loads(p.stdout or "null")
    except ValueError:
        sys.exit(f"npm {args[0]} gave no JSON: {p.stdout[-300:]}{p.stderr[-300:]}")


def main():
    top = sys.argv[1] if len(sys.argv) > 1 else os.path.join(os.path.dirname(os.path.dirname(os.path.abspath(__file__))), "dist", "npm")
    for name in sorted(os.listdir(top), key=lambda n: (n == "modeltap", n)):
        d = os.path.join(top, name)
        with open(os.path.join(d, "package.json")) as f:
            meta = json.load(f)
        package = f"{meta['name']}@{meta['version']}"
        code, info = output(["view", package, "dist.integrity"], d)
        if code == 0 and info:
            code, packed = output(["pack", "--dry-run"], d)
            if code != 0 or info != packed[0]["integrity"]:
                sys.exit(f"npm has another file as {package}. Check who owns this package. Nothing more is published")
            print(f"npm has {package}", flush=True)
            continue
        if code != 0 and (info or {}).get("error", {}).get("code") != "E404":
            sys.exit(f"npm could not look for {package}: {info}")
        subprocess.run([NPM, "publish", "--access", "public"], cwd=d, check=True)


main()
