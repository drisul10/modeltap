#!/usr/bin/env python3
"""Installs the npm packages of dist/npm from a local registry and starts modeltap (FR-048.2).

    python3 scripts/check_npm.py

The registry listens on this computer only, and has no other package. Nothing goes to npmjs.com.
"""
import base64
import hashlib
import http.server
import json
import os
import pathlib
import shutil
import subprocess
import sys
import tempfile
import threading
import urllib.parse

DIST = pathlib.Path(__file__).resolve().parent.parent / "dist" / "npm"
NPM = shutil.which("npm") or sys.exit("npm is not installed")


def main():
    with tempfile.TemporaryDirectory() as tmp:
        tmp = pathlib.Path(tmp)
        packages = {}
        env = dict(os.environ, npm_config_cache=str(tmp / "cache"), npm_config_update_notifier="false", npm_config_fund="false", npm_config_audit="false")
        for d in sorted(DIST.iterdir()):
            subprocess.run([NPM, "pack", "--silent", "--pack-destination", str(tmp)], cwd=d, env=env, check=True, stdout=subprocess.DEVNULL)
            meta = json.loads((d / "package.json").read_text())
            packages[meta["name"]] = (meta, (tmp / f"{meta['name'].lstrip('@').replace('/', '-')}-{meta['version']}.tgz").read_bytes())

        class Registry(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                name = urllib.parse.unquote(self.path).strip("/").removesuffix(".tgz")
                if name not in packages:
                    self.send_error(404)
                    return
                meta, tgz = packages[name]
                body = tgz
                if not self.path.endswith(".tgz"):
                    dist = {"tarball": f"http://127.0.0.1:{self.server.server_port}/{name}.tgz", "integrity": "sha512-" + base64.b64encode(hashlib.sha512(tgz).digest()).decode()}
                    body = json.dumps({"name": name, "dist-tags": {"latest": meta["version"]}, "versions": {meta["version"]: dict(meta, dist=dist)}}).encode()
                self.send_response(200)
                self.send_header("content-length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def log_message(self, *args):
                pass

        srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Registry)
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        prefix = tmp / "prefix"
        subprocess.run([NPM, "install", "-g", "modeltap", "--prefix", str(prefix), "--registry", f"http://127.0.0.1:{srv.server_port}"], env=env, check=True)
        cmd = prefix / ("modeltap.cmd" if os.name == "nt" else "bin/modeltap")
        out = subprocess.run([str(cmd), "version"], capture_output=True, text=True, check=True).stdout.strip()
        want = "modeltap " + packages["modeltap"][0]["version"]
        if out != want:
            sys.exit(f"modeltap version printed {out!r}, want {want!r}")
        if (code := subprocess.run([str(cmd), "nonsense"], capture_output=True).returncode) != 2:
            sys.exit(f"an unknown command gave the exit code {code}, want 2")
        found = [p.name for p in prefix.rglob("modeltap-*") if p.is_dir()]
        if len(found) != 1:
            sys.exit(f"npm installed {found}, want the package of this system only")
        print(f"ok: npm installed modeltap and {found[0]}, and `{out}` runs")


if __name__ == "__main__":
    main()
