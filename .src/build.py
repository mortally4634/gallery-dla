#!/usr/bin/env python3
"""Build the gallery-dla executables

build.py          build for every system, into releases/VERSION
build.py local    build only for this system
build.py lock     look up current versions of the first-run downloads and
                  write their addresses and checksums to requirements.json
"""

import gzip
import hashlib
import io
import json
import os
import re
import subprocess
import sys
import tarfile
import urllib.request

SRC = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(SRC)
DIST = os.path.join(SRC, "app", "dist")
LOCK = os.path.join(DIST, "requirements.json")

# system: (executable, Python build, Tor build, Python wheels)
TARGETS = {
    "linux/amd64"  : ("gallery-dla",
                      "x86_64-unknown-linux-gnu", "linux-x86_64",
                      "manylinux_2_28_x86_64"),
    "linux/arm64"  : ("gallery-dla-linux-arm64",
                      "aarch64-unknown-linux-gnu", "linux-aarch64",
                      "manylinux_2_28_aarch64"),
    "darwin/arm64" : ("gallery-dla-macos-arm64",
                      "aarch64-apple-darwin", "macos-aarch64",
                      "macosx_[0-9_]+_arm64"),
    "darwin/amd64" : ("gallery-dla-macos-intel",
                      "x86_64-apple-darwin", "macos-x86_64",
                      "macosx_[0-9_]+_x86_64"),
    "windows/amd64": ("gallery-dla-windows.exe",
                      "x86_64-pc-windows-msvc", "windows-x86_64",
                      "win_amd64"),
    "windows/arm64": ("gallery-dla-windows-arm64.exe",
                      "aarch64-pc-windows-msvc", "windows-x86_64",
                      "win_arm64"),
}
PYTHON = "3.13"
PACKAGES = ("requests", "urllib3", "certifi", "idna",
            "charset-normalizer", "PySocks")


def fetch(url):
    request = urllib.request.Request(
        url, headers={"User-Agent": "gallery-dla-build"})
    with urllib.request.urlopen(request, timeout=60) as fp:
        return fp.read()


def size_of(url):
    request = urllib.request.Request(
        url, method="HEAD", headers={"User-Agent": "gallery-dla-build"})
    with urllib.request.urlopen(request, timeout=60) as fp:
        return int(fp.headers["Content-Length"])


def pypi(name, version=""):
    data = json.loads(fetch(
        f"https://pypi.org/pypi/{name}/{version and version + '/'}json"))
    for file in data["urls"]:
        if file["filename"].endswith("-none-any.whl"):
            return {
                "name": f"{name} {data['info']['version']}",
                "url": file["url"], "size": file["size"],
                "sha256": file["digests"]["sha256"],
            }
    sys.exit(f"no pure Python wheel for {name}")


def wheels(name, tag):
    """One file per system, of packages that are not only Python"""
    data = json.loads(fetch(f"https://pypi.org/pypi/{name}/json"))
    title = {"pillow": "Pillow", "imageio-ffmpeg": "FFmpeg imageio"}[name]
    found = {}
    for target, (*_, system) in TARGETS.items():
        for file in data["urls"]:
            if re.search(rf"-{tag}-(\w+\.)?{system}\.whl$", file["filename"]):
                found[target] = {
                    "name": title + " " + data["info"]["version"],
                    "url": file["url"], "size": file["size"],
                    "sha256": file["digests"]["sha256"],
                }
    assert set(found) == set(TARGETS), (name, sorted(found))
    return found


def lock():
    release = json.loads(fetch(
        "https://api.github.com/repos/astral-sh/"
        "python-build-standalone/releases/latest"))
    python = {}
    for target, (_, build, *_) in TARGETS.items():
        for asset in release["assets"]:
            name = asset["name"]
            if name.startswith(f"cpython-{PYTHON}.") and name.endswith(
                    f"-{build}-install_only_stripped.tar.gz"):
                python[target] = {
                    "name": "Python " + name.split("-")[1].split("+")[0],
                    "url": asset["browser_download_url"],
                    "size": asset["size"],
                    "sha256": asset["digest"].removeprefix("sha256:"),
                }

    version = json.loads(fetch(
        "https://aus1.torproject.org/torbrowser/update_3/release/"
        "downloads.json"))["version"]
    base = ("https://archive.torproject.org/tor-package-archive/"
            f"torbrowser/{version}/")
    sums = dict(reversed(line.split()) for line in fetch(
        base + "sha256sums-signed-build.txt").decode().splitlines())
    tor = {}
    for target, (_, _, build, _) in TARGETS.items():
        name = f"tor-expert-bundle-{build}-{version}.tar.gz"
        tor[target] = {
            "name": f"Tor {version}", "url": base + name,
            "size": size_of(base + name), "sha256": sums[name],
        }

    release = json.loads(fetch(
        "https://api.github.com/repos/denoland/deno/releases/latest"))
    deno = {}
    for target, (_, build, *_) in TARGETS.items():
        for asset in release["assets"]:
            if asset["name"] == f"deno-{build}.zip":
                deno[target] = {
                    "name": "Deno " + release["tag_name"].lstrip("v"),
                    "url": asset["browser_download_url"],
                    "size": asset["size"],
                    "sha256": asset["digest"].removeprefix("sha256:"),
                }

    # yt-dlp needs one exact version of its JavaScript helper
    video = pypi("yt-dlp")
    requires = json.loads(fetch("https://pypi.org/pypi/yt-dlp/json"))[
        "info"]["requires_dist"]
    helper = re.search(r"yt-dlp-ejs==([\w.]+)", "\n".join(requires))[1]

    data = {
        "python": python,
        "packages": [pypi(name) for name in PACKAGES],
        "yt-dlp": [video, pypi("yt-dlp-ejs", helper)],
        "deno": deno,
        "tor": tor,
        "pillow": wheels("pillow", "cp" + PYTHON.replace(".", "") + "-cp"
                         + PYTHON.replace(".", "")),
        "ffmpeg": wheels("imageio-ffmpeg", "py3-none"),
    }
    assert set(python) == set(tor) == set(deno) == set(TARGETS)
    os.makedirs(DIST, exist_ok=True)
    with open(LOCK, "w") as fp:
        json.dump(data, fp, indent=2)
        fp.write("\n")
    print("wrote", LOCK)


def bundle_engine():
    """Pack gallery-dl and its adapter, byte-identical for equal sources"""
    files = {"gdla_engine.py": os.path.join(SRC, "engine", "gdla_engine.py"),
             "gdla_convert.py": os.path.join(SRC, "engine", "gdla_convert.py"),
             "gdla_guard.py": os.path.join(SRC, "engine", "gdla_guard.py"),
             "LICENSE": os.path.join(SRC, "gallery-dl", "LICENSE")}
    for package in (os.path.join(SRC, "gallery-dl", "gallery_dl"),
                    os.path.join(SRC, "engine", "gdla_sites")):
        for folder, dirs, names in os.walk(package):
            dirs[:] = [d for d in dirs if d != "__pycache__"]
            for name in names:
                if name.endswith(".py"):
                    path = os.path.join(folder, name)
                    rel = os.path.relpath(path, os.path.dirname(package))
                    files[rel.replace(os.sep, "/")] = path

    raw = io.BytesIO()
    with tarfile.open(fileobj=raw, mode="w") as tar:
        for name in sorted(files):
            with open(files[name], "rb") as fp:
                content = fp.read()
            info = tarfile.TarInfo(name)
            info.size = len(content)
            tar.addfile(info, io.BytesIO(content))
    os.makedirs(DIST, exist_ok=True)
    with open(os.path.join(DIST, "engine.tar.gz"), "wb") as fp:
        fp.write(gzip.compress(raw.getvalue(), 9, mtime=0))
    return hashlib.sha256(raw.getvalue()).hexdigest()[:12]


def write_flags():
    env = {**os.environ, "PYTHONPATH": os.path.join(SRC, "gallery-dl")}
    out = subprocess.check_output([
        sys.executable, "-B", os.path.join(SRC, "engine", "gdla_engine.py"),
        "flags"], env=env)
    with open(os.path.join(SRC, "app", "flags.json"), "wb") as fp:
        fp.write(out)


def release_dir():
    with open(os.path.join(SRC, "app", "save.go")) as fp:
        version = re.search(r'const version = "([^"]+)"', fp.read())[1]
    path = os.path.join(ROOT, "releases", "v" + version)
    os.makedirs(path, exist_ok=True)
    return path


def build(targets):
    folder = release_dir()
    write_flags()
    print("engine", bundle_engine())
    running = []
    for target in targets:
        out = os.path.join(folder, TARGETS[target][0])
        goos, _, goarch = target.partition("/")
        running.append((out, subprocess.Popen(
            ["go", "build", "-trimpath", "-ldflags", "-s -w", "-o", out, "."],
            cwd=os.path.join(SRC, "app"),
            env={**os.environ, "GOOS": goos, "GOARCH": goarch,
                 "CGO_ENABLED": "0"})))
    failed = [out for out, process in running if process.wait()]
    if failed:
        sys.exit("failed: " + ", ".join(failed))
    for out, _ in running:
        print(f"{os.path.basename(out):<32} "
              f"{os.path.getsize(out) / 1e6:.1f} MB")
    print("in", folder)


if __name__ == "__main__":
    command = sys.argv[1] if len(sys.argv) > 1 else ""
    if command == "lock":
        lock()
    elif command == "local":
        build([subprocess.check_output(
            ["go", "env", "GOOS", "GOARCH"], text=True,
            env={**os.environ, "GOOS": "", "GOARCH": ""},
        ).strip().replace("\n", "/")])
    elif not command:
        build(TARGETS)
    else:
        sys.exit(__doc__)
