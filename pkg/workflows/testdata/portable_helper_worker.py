"""Test-only fork server: preload one captured helper, isolate each invocation."""
import base64
import io
import json
import os
import sys
import traceback

sys.path.insert(0, sys.argv[1])
import action

for line in sys.stdin:
    request = json.loads(line)
    read_fd, write_fd = os.pipe()
    pid = os.fork()
    if pid == 0:
        os.close(read_fd)
        output = io.BytesIO()
        sys.stdin = io.TextIOWrapper(io.BytesIO(base64.b64decode(request["input"] or "")))
        sys.stdout = io.TextIOWrapper(output)
        sys.stderr = io.StringIO()
        os.chdir(request["directory"])
        os.environ.clear()
        os.environ.update(request["environment"])
        sys.argv = [action.__file__, *request["arguments"]]
        code = 0
        try:
            action.main()
            sys.stdout.flush()
        except BaseException:
            traceback.print_exc(file=sys.stderr)
            code = 1
        result = {"output": base64.b64encode(output.getvalue()).decode(),
                  "logs": base64.b64encode(sys.stderr.getvalue().encode()).decode(),
                  "code": code}
        with os.fdopen(write_fd, "w") as stream:
            json.dump(result, stream)
            stream.write("\n")
        os._exit(0)
    os.close(write_fd)
    with os.fdopen(read_fd) as stream:
        response = stream.readline(4 << 20)
    _, status = os.waitpid(pid, 0)
    if status != 0 or not response.endswith("\n"):
        raise RuntimeError("fixture helper child failed before its response")
    sys.stdout.write(response)
    sys.stdout.flush()
