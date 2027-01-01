#!/usr/bin/env python3
"""Builds the release files of modeltap in dist/ (FR-048). It publishes nothing.

    python3 scripts/release.py [--owner <GitHub account>] [--only <os>/<arch>]

dist/*.tar.gz, dist/*.zip   the program for each system, for a GitHub release
dist/checksums.txt          their SHA-256 sums
dist/modeltap.rb            the Homebrew formula
dist/npm/*                  the npm packages: modeltap, and one package per system with the program
"""
import argparse
import gzip
import hashlib
import io
import json
import os
import pathlib
import re
import shutil
import subprocess
import tarfile
import zipfile
from concurrent.futures import ThreadPoolExecutor

ROOT = pathlib.Path(__file__).resolve().parent.parent
DIST = ROOT / "dist"
SYSTEMS = [("darwin", "arm64"), ("darwin", "amd64"), ("linux", "arm64"), ("linux", "amd64"), ("windows", "arm64"), ("windows", "amd64")]
NPM_OS = {"windows": "win32"}
NPM_CPU = {"amd64": "x64"}
NPM_SCOPE = "@andrisul"  # npm refuses some of the names without a scope. packaging/npm/modeltap.js has it too
EPOCH = 1767225600  # one fixed time, so that the same source gives the same files


def build(system, folder):
    goos, arch = system
    out = folder / f"{goos}_{arch}" / ("modeltap.exe" if goos == "windows" else "modeltap")
    env = dict(os.environ, GOOS=goos, GOARCH=arch, CGO_ENABLED="0")
    # -trimpath keeps the folders of the build computer out of the program.
    subprocess.run(["go", "build", "-trimpath", "-buildvcs=false", "-ldflags", "-s -w", "-o", str(out), "./cmd/modeltap"], cwd=ROOT, env=env, check=True)
    return out


def archive(program, goos, arch, version):
    files = [(program.name, program.read_bytes(), 0o755)] + [(n, (ROOT / n).read_bytes(), 0o644) for n in ("LICENSE", "README.md")]
    base = DIST / f"modeltap_{version}_{goos}_{arch}"
    if goos == "windows":
        path = base.with_name(base.name + ".zip")
        with zipfile.ZipFile(path, "w", zipfile.ZIP_DEFLATED) as z:
            for name, data, mode in files:
                info = zipfile.ZipInfo(name, (2026, 1, 1, 0, 0, 0))
                info.compress_type, info.external_attr = zipfile.ZIP_DEFLATED, mode << 16
                z.writestr(info, data)
        return path
    path = base.with_name(base.name + ".tar.gz")
    with open(path, "wb") as raw, gzip.GzipFile("", "wb", fileobj=raw, mtime=EPOCH) as gz, tarfile.open(fileobj=gz, mode="w") as t:
        for name, data, mode in files:
            info = tarfile.TarInfo(name)
            info.size, info.mode, info.mtime = len(data), mode, EPOCH
            t.addfile(info, io.BytesIO(data))
    return path


def npm(programs, version, owner):
    common = {"version": version, "license": "MIT", "repository": {"type": "git", "url": f"git+https://github.com/{owner}/modeltap.git"}}
    names = []
    for (goos, arch), program in programs.items():
        folder = f"modeltap-{NPM_OS.get(goos, goos)}-{NPM_CPU.get(arch, arch)}"
        name = f"{NPM_SCOPE}/{folder}"
        names.append(name)
        d = DIST / "npm" / folder
        (d / "bin").mkdir(parents=True)
        shutil.copy2(program, d / "bin" / program.name)
        shutil.copy2(ROOT / "LICENSE", d)
        (d / "README.md").write_text(f"# {name}\n\nThe program of [modeltap](https://www.npmjs.com/package/modeltap) for one system. Install `modeltap` instead.\n")
        write_json(d / "package.json", {"name": name, "description": "The modeltap program for one system", **common, "os": [NPM_OS.get(goos, goos)], "cpu": [NPM_CPU.get(arch, arch)], "files": ["bin"]})
    d = DIST / "npm" / "modeltap"
    (d / "bin").mkdir(parents=True)
    shutil.copy2(ROOT / "packaging" / "npm" / "modeltap.js", d / "bin" / "modeltap.js")
    os.chmod(d / "bin" / "modeltap.js", 0o755)
    shutil.copy2(ROOT / "packaging" / "npm" / "README.md", d)
    shutil.copy2(ROOT / "LICENSE", d)
    write_json(d / "package.json", {"name": "modeltap", "description": "One local API in front of the AI command line tools that you have signed in to: Claude Code, Codex, Antigravity CLI, and OpenCode", **common,
                                    "keywords": ["ai", "cli", "anthropic", "claude", "codex", "local", "api"], "bin": {"modeltap": "bin/modeltap.js"}, "files": ["bin"],
                                    "engines": {"node": ">=18"}, "optionalDependencies": {n: version for n in sorted(names)}})


def write_json(path, value):
    path.write_text(json.dumps(value, indent=2) + "\n")


def main():
    a = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    a.add_argument("--owner", default="OWNER", help="GitHub account of the repository")
    a.add_argument("--only", help="build one system, for example linux/amd64. Without a formula")
    o = a.parse_args()
    version = re.search(r'const Version = "([^"]+)"', (ROOT / "internal/server/server.go").read_text()).group(1)
    systems = [s for s in SYSTEMS if not o.only or "/".join(s) == o.only]
    if not systems:
        a.error(f"no system {o.only}")
    shutil.rmtree(DIST, ignore_errors=True)
    (DIST / "npm").mkdir(parents=True)
    work = DIST / "build"
    with ThreadPoolExecutor(3) as ex:
        programs = dict(zip(systems, ex.map(lambda s: build(s, work), systems)))
    sums = {}
    for (goos, arch), program in programs.items():
        path = archive(program, goos, arch, version)
        sums[f"{goos}_{arch}"] = (hashlib.sha256(path.read_bytes()).hexdigest(), path.name)
    (DIST / "checksums.txt").write_text("".join(f"{s}  {n}\n" for s, n in sums.values()))
    npm(programs, version, o.owner)
    if not o.only:
        text = (ROOT / "packaging" / "homebrew.rb").read_text().replace("@OWNER@", o.owner).replace("@VERSION@", version)
        for k, (s, _) in sums.items():
            text = text.replace(f"@{k}@", s)
        (DIST / "modeltap.rb").write_text(text)
    shutil.rmtree(work)
    print(f"modeltap {version}: {len(sums)} archives, {len(programs) + 1} npm packages in {DIST.relative_to(ROOT)}/")


if __name__ == "__main__":
    main()
