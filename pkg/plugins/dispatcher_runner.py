"""Internal isolated loader for trusted developer Python, not a security sandbox."""
import base64
import hashlib
import importlib.abc
import importlib.util
import json
import os
import sys
import types
import time

LIMIT = 1 << 20
wire_in = sys.stdin
# Reserve a noninheritable protocol descriptor before redirecting OS stdout.
# Developer subprocesses and direct descriptor writes are diagnostics too.
wire_out = os.fdopen(os.dup(sys.stdout.fileno()), "w", encoding="utf-8")
os.dup2(sys.stderr.fileno(), sys.stdout.fileno())
sys.stdout = sys.stderr


def send(value):
    encoded = json.dumps(value, separators=(",", ":"), allow_nan=False)
    if len(encoded.encode()) > LIMIT:
        raise ValueError("dispatcher frame exceeds 1 MiB")
    wire_out.write(encoded + "\n")
    wire_out.flush()


def unique_object(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError("duplicate dispatcher JSON key")
        result[key] = value
    return result


def load():
    if sys.version_info < (3, 11):
        raise ValueError("Python 3.11+ is required")
    # Go supplies the exact encoded length after bounded capture/request admission.
    # This includes base64 padding, repeated paths and JSON escaping expansion.
    expected = int(sys.argv[1])
    if expected <= 0:
        raise ValueError("invalid dispatcher capture length")
    line = wire_in.buffer.readline(expected + 1)
    if len(line) != expected + 1 or not line.endswith(b"\n"):
        raise ValueError("invalid dispatcher capture envelope")
    # Inspect decoded names at every depth before a dict can discard a member,
    # and before importing or executing any captured developer code.
    envelope = json.loads(line, object_pairs_hook=unique_object)
    manifest = envelope["manifest"]
    root = manifest["module_root"]
    entry = manifest["entrypoint"]
    if manifest["version"] != 1 or manifest["protocol_version"] != 1:
        raise ValueError("unsupported dispatcher manifest")
    if root != (entry.rsplit("/", 1)[0] if "/" in entry else "."):
        raise ValueError("dispatcher module root differs from entrypoint parent")
    files = {name: base64.b64decode(data, validate=True)
             for name, data in envelope["files"].items()}
    selected = {item["path"]: item for item in manifest["entries"]
                if item["kind"] == "file"}
    if files.keys() != selected.keys():
        raise ValueError("dispatcher files differ from manifest")
    for name, data in files.items():
        item = selected[name]
        if len(data) != item["size"] or hashlib.sha256(data).hexdigest() != item["sha256"]:
            raise ValueError("dispatcher file identity mismatch")
    prefix = "" if root == "." else root + "/"
    modules, namespaces = {}, set()
    for name in files:
        if not name.endswith(".py"):
            continue
        # Reject syntax failures anywhere in the declared executable closure
        # before running entrypoint or dependency top-level statements.
        compile(files[name], "captured:" + name, "exec")
        if not name.startswith(prefix):
            raise ValueError("Python source is outside the dispatcher module root")
        relative = name[len(prefix):-3]
        parts = relative.split("/")
        package = parts[-1] == "__init__"
        if package:
            parts.pop()
        if not parts or any(not part.isidentifier() for part in parts):
            raise ValueError("invalid dispatcher Python module path")
        if parts[0] in sys.stdlib_module_names or parts[0] in sys.builtin_module_names:
            raise ValueError("dispatcher module collides with Python standard library")
        module = ".".join(parts)
        if module in modules:
            raise ValueError("ambiguous dispatcher Python module")
        modules[module] = (name, package)
        namespaces.update(".".join(parts[:i]) for i in range(1, len(parts)))
    if any(name in modules and not modules[name][1] for name in namespaces):
        raise ValueError("dispatcher module conflicts with package namespace")
    if entry not in files:
        raise ValueError("dispatcher entrypoint is absent")
    return envelope, types.MappingProxyType(files), modules, namespaces


class CapturedModules(importlib.abc.MetaPathFinder, importlib.abc.Loader):
    def __init__(self, files, modules, namespaces):
        self.files, self.modules, self.namespaces = files, modules, namespaces

    def find_spec(self, fullname, path=None, target=None):
        if fullname in self.modules:
            name, package = self.modules[fullname]
            return importlib.util.spec_from_loader(fullname, self, origin="captured:" + name,
                                                  is_package=package)
        if fullname in self.namespaces:
            spec = importlib.util.spec_from_loader(fullname, loader=None, is_package=True)
            spec.submodule_search_locations = []
            return spec
        # Only the selected interpreter's standard runtime may use disk imports.
        root = fullname.split(".", 1)[0]
        if root not in sys.stdlib_module_names and root not in sys.builtin_module_names:
            raise ModuleNotFoundError("dispatcher import is not declared: " + fullname,
                                      name=fullname)
        return None

    def create_module(self, spec):
        return None

    def exec_module(self, module):
        name, _ = self.modules[module.__name__]
        module.__file__ = "captured:" + name
        exec(compile(self.files[name], module.__file__, "exec"), module.__dict__)


class Engine:
    def __init__(self, files):
        self._files = files

    def read_asset(self, name):
        # Exact manifest names only; directories, aliases and traversal reject.
        if name not in self._files:
            raise ValueError("asset is not a declared dispatcher file")
        return self._files[name]

    def _call(self, operation, payload):
        send({"kind": "call", "call": {"version": 1, "operation": operation,
                                      "payload": payload}})
        line = wire_in.buffer.readline(LIMIT + 1)
        if len(line) > LIMIT + 1 or not line.endswith(b"\n"):
            raise ValueError("invalid dispatcher engine response")
        response = json.loads(line)
        if response.get("error"):
            # A start error can represent an uncertain POST. Never retry here.
            raise RuntimeError(response["error"])
        return response["result"]

    def package_identity(self, *, root):
        return self._call("package_identity", {"root": root})

    def lookup_request(self, *, request_id, derived_digest=None):
        payload = {"request_id": request_id}
        if derived_digest is not None:
            payload["derived_digest"] = derived_digest
        return self._call("lookup_request", payload)

    def start(self, *, intent):
        return self._call("start", intent)

    def inspect_run(self, *, run_id, derived_digest=None):
        payload = {"run_id": run_id}
        if derived_digest is not None:
            payload["derived_digest"] = derived_digest
        return self._call("inspect_run", payload)


    def inspect_entry_plan_pure_v1(self, *, entry):
        return self._call("inspect_entry_plan_pure_v1", entry)

    def inspect_identity_capture_pure_v1(self, *, capture):
        return self._call("inspect_identity_capture_pure_v1", capture)

    def inspect_identity_capture(self, *, capture):
        return self._call("inspect_identity_capture", capture)

    def lookup_identity_capture(self, *, capture):
        return self._call("lookup_identity_capture", capture)

    def start_identity_capture(self, *, capture):
        return self._call("start_identity_capture", capture)

    def read_identity_capture_result(self, *, capture, run_id):
        result = self._call("read_identity_capture_result", {"capture": capture, "run_id": run_id})
        encoded = json.dumps({"kind":"result", "result":result}, separators=(",", ":"), allow_nan=False)
        if len(encoded.encode()) > LIMIT:
            raise RuntimeError("oversized identity capture result")
        return result

    def inspect_workflow_reuse_v1(self, *, workflow):
        return self._call("inspect_workflow_reuse_v1", workflow)

    def inspect_workflow_pure_v1(self, *, workflow):
        return self._call("inspect_workflow_pure_v1", workflow)

    def inspect_workflow(self, *, workflow):
        return self._call("inspect_workflow", workflow)

    def lookup_workflow(self, *, workflow):
        return self._call("lookup_workflow", workflow)

    def start_workflow(self, *, workflow):
        return self._call("start_workflow", workflow)

    def wait_workflow_status(self, *, workflow, run_id):
        return self._call("wait_workflow_status", {"workflow": workflow, "run_id": run_id})

    def workflow_status(self, *, workflow, run_id):
        return self._call("workflow_status", {"workflow": workflow, "run_id": run_id})

    def read_workflow_result(self, *, workflow, run_id):
        result = self._call("read_workflow_result", {"workflow": workflow, "run_id": run_id})
        # Go bounds the persisted response. Python can expand number spellings
        # when the developer returns it, so check that exact result frame here,
        # while a refusal is still catchable around this read operation.
        try:
            encoded = json.dumps({"kind": "result", "result": result},
                                 separators=(",", ":"), allow_nan=False)
            if len(encoded.encode()) > LIMIT:
                raise ValueError("oversized result frame")
        except (ValueError, OverflowError, TypeError):
            raise RuntimeError("invalid or oversized enclosing workflow result") from None
        return result

    def read_workflow_gates(self, *, workflow, run_id):
        return self._call("read_workflow_gates", {"workflow": workflow, "run_id": run_id})

    def inspect_plan(self, *, session):
        return self._call("inspect_plan", session)

    def inspect_component_controls_v1(self, *, component):
        return self._call("inspect_component_controls_v1", component)

    def inspect_plan_reuse_v1(self, *, session):
        return self._call("inspect_plan_reuse_v1", session)

    def inspect_plan_pure_v1(self, *, session):
        return self._call("inspect_plan_pure_v1", session)

    def lookup_session(self, *, session):
        return self._call("lookup_session", session)

    def start_session(self, *, session):
        return self._call("start_session", session)

    def session_result(self, *, session, run_id):
        return self._call("session_result", {"session": session, "run_id": run_id})

    def read_gates(self, *, session, run_id):
        return self._call("read_gates", {"session": session, "run_id": run_id})


def caller_deadline(envelope):
    if "caller_deadline" not in envelope:
        return None
    value, scope = envelope["caller_deadline"], envelope.get("scope")
    if (type(value) is not dict or set(value) != {"version", "clock", "end_ns", "scope"}
            or type(value["version"]) is not int or value["version"] != 1
            or value["clock"] != "linux-clock-monotonic-v1" or sys.platform != "linux"
            or type(value["end_ns"]) is not int or not 0 < value["end_ns"] < 1 << 63):
        raise ValueError("invalid caller deadline")
    keys = {"version", "request_id", "request_digest", "skill", "workspace",
            "original_root", "original_digest", "host_digest"}
    bound = value["scope"]
    if (type(scope) is not dict or type(bound) is not dict or set(scope) != keys or set(bound) != keys
            or any(type(scope[key]) is not (int if key == "version" else str)
                   or type(bound[key]) is not type(scope[key]) for key in keys)
            or bound != scope or scope["version"] != 1
            or scope["skill"] != envelope["manifest"]["skill"]
            or scope["original_digest"] != envelope["package_digest"]
            or scope["host_digest"] != envelope["host_digest"]):
        raise ValueError("caller deadline differs from engine invocation")
    if value["end_ns"] <= time.clock_gettime_ns(time.CLOCK_MONOTONIC):
        raise TimeoutError("caller work deadline elapsed")
    return value


def main():
    envelope, files, modules, namespaces = load()
    deadline = caller_deadline(envelope)
    if "__main__" in modules or "__main__" in namespaces:
        # -c startup must not shadow an admitted captured alias.
        sys.modules.pop("__main__", None)
    # Isolated startup excludes cwd, environment and site import paths. The finder
    # limits fallback names to the trusted standard runtime, not arbitrary files.
    sys.meta_path.insert(0, CapturedModules(files, modules, namespaces))
    entry = envelope["manifest"]["entrypoint"]
    # Standard-library decorators resolve the entry's module through this registry.
    # Keep every captured module/namespace alias available to ordinary imports.
    name = "__dispatcher__"
    while name in modules or name in namespaces or name in sys.modules:
        name += "_"
    module = types.ModuleType(name)
    module.__file__, module.__package__ = "captured:" + entry, ""
    sys.modules[name] = module
    exec(compile(files[entry], module.__file__, "exec"), module.__dict__)
    context = {"version": 1, "skill": envelope["manifest"]["skill"],
               "module_root": envelope["manifest"]["module_root"],
               "package_digest": envelope["package_digest"],
               "host_digest": envelope["host_digest"], "request": envelope["request"],
               "scope": envelope.get("scope")}
    if deadline is not None:
        # Recheck after imports; no fresh duration and no retained scope field.
        context["caller_deadline"] = caller_deadline(envelope)
    send({"kind": "result", "result": module.dispatch(context, Engine(files))})


try:
    main()
except Exception as error:
    print("host dispatcher: " + str(error), file=sys.stderr)
    sys.exit(1)
