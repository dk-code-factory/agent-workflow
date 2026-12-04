#!/usr/bin/env python3
"""Build local release artifacts. Never publish or invoke a real provider."""
import argparse
from concurrent.futures import ThreadPoolExecutor
import hashlib
import io
import gzip
from release_lib import source_fingerprint as fingerprint_source
from go_locks import check_go_locks
from guardian_assets import build_guardians
from plugin_package import build_plugin, validate_plugin
import json
import os
from pathlib import Path
import platform
import shutil
import subprocess
import tarfile
import tempfile
from urllib.parse import quote

ROOT = Path(__file__).resolve().parents[1]
parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("--output", default=str(ROOT / "dist"))
parser.add_argument("--platform", action="append", choices=["linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64"])
parser.add_argument("--smoke", action="store_true", help="smoke-test the native extracted archive using fake providers only")
parser.add_argument("--jobs", type=int, default=1, help="maximum concurrent platform builds")
args = parser.parse_args()
if args.jobs < 1:
    parser.error("--jobs must be positive")
if args.platform and len(set(args.platform)) != len(args.platform):
    parser.error("--platform must be unique for isolated archive construction")
output = Path(args.output).resolve()
output.mkdir(parents=True, exist_ok=True)
scratch = ROOT / ".agent-workflow" / "release-build"
scratch.mkdir(parents=True, exist_ok=True)

def run(command, **kwargs):
    return subprocess.run(command, cwd=ROOT, check=True, **kwargs)

if not check_go_locks(ROOT):
    raise SystemExit(1)

metadata = json.loads(subprocess.check_output(["go", "run", "./cmd/agent-workflow", "version"], cwd=ROOT))
pins = json.loads((ROOT / "images" / "pins.json").read_text())
if metadata["go"] != pins["go_toolchain"]:
    raise SystemExit("release requires pinned Go toolchain " + pins["go_toolchain"])
version = metadata["version"]
validate_plugin(version)
commit = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=ROOT, text=True).strip()
dirty = bool(subprocess.check_output(["git", "status", "--porcelain"], cwd=ROOT))
epoch = int(subprocess.check_output(["git", "show", "-s", "--format=%ct", "HEAD"], cwd=ROOT))
source_fingerprint = fingerprint_source()
ldflags = "-s -w -X github.com/dk-code-factory/agent-workflow/internal/buildinfo.Commit=" + commit + " -X github.com/dk-code-factory/agent-workflow/internal/buildinfo.Dirty=" + str(dirty).lower() + " -X github.com/dk-code-factory/agent-workflow/internal/buildinfo.SourceFingerprint=" + source_fingerprint
targets = args.platform or ["linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64"]
raw = subprocess.check_output(["go", "list", "-m", "-json", "all"], cwd=ROOT, text=True)
decoder = json.JSONDecoder()
modules = []
while raw.strip():
    value, end = decoder.raw_decode(raw.lstrip())
    raw = raw.lstrip()[end:]
    modules.append(value)
goroot = Path(subprocess.check_output(["go", "env", "GOROOT"], text=True).strip())
guardian_stage = scratch / "guardians"
build_guardians(ROOT, guardian_stage, ldflags)
# Guardian assets are complete before platform workers read them. Every target
# owns its staging directory and archive; shared inventories are written below.
def build_target(target):
    goos, arch = target.split("/")
    name = f"agent-workflow-{version}-{goos}-{arch}"
    with tempfile.TemporaryDirectory(dir=scratch) as temporary:
        stage = Path(temporary) / name
        stage.mkdir()
        shutil.copytree(guardian_stage, stage / "guardians")
        env = dict(os.environ, CGO_ENABLED="0", GOOS=goos, GOARCH=arch)
        for command in ["agent-workflow", "agent-workflow-runtime", "agent-workflow-guardian", "workflow-conformance"]:
            run(["go", "build", "-trimpath", "-buildvcs=false", "-ldflags", ldflags, "-o", str(stage / command), "./cmd/" + command], env=env)
        for item in ["README.md", "DESIGN.md", "LICENSE", "NOTICE", "agents.yml", "go.mod", "go.sum"]:
            shutil.copyfile(ROOT / item, stage / item)
        for directory in ["workflows", "docs", "examples", "conformance", "plugins/network-runtime", "plugins/agent-workflow"]:
            shutil.copytree(ROOT / directory, stage / directory, ignore=shutil.ignore_patterns("node_modules", "__pycache__"))
        for catalog in (".agents/plugins/marketplace.json", ".claude-plugin/marketplace.json"):
            catalog_target = stage / catalog
            catalog_target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(ROOT / catalog, catalog_target)
        licenses = stage / "licenses"
        licenses.mkdir()
        shutil.copyfile(goroot / "LICENSE", licenses / "Go-LICENSE.txt")
        license_index = []
        for module in modules:
            if "Dir" not in module:
                raise SystemExit("missing module source for license inventory: " + module["Path"])
            source = Path(module["Dir"])
            copied = []
            for text in sorted(source.iterdir()) if source.is_dir() else []:
                if text.is_file() and text.name.upper().startswith(("LICENSE", "LICENCE", "COPYING", "NOTICE")):
                    license_name = hashlib.sha256(module["Path"].encode()).hexdigest()[:12] + "-" + text.name
                    shutil.copyfile(text, licenses / license_name)
                    copied.append(license_name)
            license_index.append({"module": module["Path"], "version": module.get("Version", "development"), "files": copied})
        (licenses / "index.json").write_text(json.dumps(license_index, indent=2) + "\n")
        bridge = stage / "bridge" / "claude"
        bridge.mkdir(parents=True)
        for item in ["bridge.mjs", "isolation.mjs", "broker-stream.mjs", "native-effort.mjs", "package.json", "package-lock.json"]:
            shutil.copyfile(ROOT / "bridge" / "claude" / item, bridge / item)
        build = dict(metadata, os=goos, arch=arch, commit=commit, dirty=str(dirty).lower(), source_fingerprint=source_fingerprint)
        (stage / "build.json").write_text(json.dumps(build, indent=2) + "\n")
        archive = output / (name + ".tar.gz")
        def normalize(info):
            info.uid = info.gid = 0
            info.uname = info.gname = ""
            info.mtime = epoch
            info.mode = 0o755 if info.isdir() or info.mode & 0o111 else 0o644
            return info
        with archive.open("wb") as raw_archive:
            with gzip.GzipFile(filename="", mode="wb", fileobj=raw_archive, mtime=epoch) as compressed:
                with tarfile.open(fileobj=compressed, mode="w", format=tarfile.PAX_FORMAT) as bundle:
                    bundle.add(stage, arcname=name, filter=normalize)
        return archive

with ThreadPoolExecutor(max_workers=min(args.jobs, len(targets))) as executor:
    # map retains target order and joins every worker before metadata/checksums.
    archives = list(executor.map(build_target, targets))

plugin_archive = build_plugin(output, version)

# Dependency inventories are generated from the actual locked inputs.
lock = json.loads((ROOT / "bridge" / "claude" / "package-lock.json").read_text())
public_modules = [{key: value for key, value in module.items() if key in ["Path", "Version", "Sum", "GoModSum", "GoVersion"]} for module in modules]
inventory = {"engine": dict(metadata, commit=commit, dirty=dirty), "go_modules": public_modules, "npm_packages": lock["packages"]}
(output / "dependencies.json").write_text(json.dumps(inventory, indent=2) + "\n")
components = [{"type": "library", "name": value["Path"], "version": value.get("Version", "development"), "purl": "pkg:golang/" + value["Path"] + "@" + value.get("Version", "development")} for value in modules]
for path, package in lock["packages"].items():
    if path and "version" in package:
        name = path.split("node_modules/")[-1]
        components.append({"type": "library", "name": name, "version": package["version"], "purl": "pkg:npm/" + quote(name, safe="/") + "@" + package["version"]})
(output / "sbom.cdx.json").write_text(json.dumps({"bomFormat": "CycloneDX", "specVersion": "1.6", "version": 1, "components": components}, indent=2) + "\n")

if args.smoke:
    native_os = {"Linux": "linux", "Darwin": "darwin"}.get(platform.system())
    native_arch = {"x86_64": "amd64", "aarch64": "arm64", "arm64": "arm64"}.get(platform.machine())
    native = output / f"agent-workflow-{version}-{native_os}-{native_arch}.tar.gz"
    if native not in archives:
        parser.error("native archive must be selected for --smoke")
    run(["python3", "scripts/smoke-release.py", str(native)])

if fingerprint_source() != source_fingerprint:
    raise SystemExit("source changed during artifact construction; rebuild from a stable tree")
checksums = []
for artifact in sorted(output.iterdir()):
    if artifact.is_file() and artifact.name != "SHA256SUMS":
        digest = hashlib.sha256()
        with artifact.open("rb") as stream:
            for chunk in iter(lambda: stream.read(1024 * 1024), b""):
                digest.update(chunk)
        checksums.append(digest.hexdigest() + "  " + artifact.name)
(output / "SHA256SUMS").write_text("\n".join(checksums) + "\n")
print(json.dumps({"version": version, "archives": [str(path) for path in archives], "plugin": str(plugin_archive), "published": False}))
