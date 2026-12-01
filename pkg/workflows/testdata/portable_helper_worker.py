"""Test-only fork server: preload one captured helper, isolate each invocation."""
import base64
import json
import os
import selectors
import sys
import tempfile
import traceback

sys.path.insert(0, sys.argv[1])
import action

# Keep oversized failure output bounded while draining both pipes to EOF. The
# real helper permits at most 1 MiB plus its trailing newline on stdout.
CAPTURE_LIMIT = (1 << 20) + 1

for line in sys.stdin:
    request = json.loads(line)
    with tempfile.TemporaryFile() as source:
        source.write(base64.b64decode(request["input"] or ""))
        source.seek(0)
        output_read, output_write = os.pipe()
        error_read, error_write = os.pipe()
        pid = os.fork()
        if pid == 0:
            os.close(output_read)
            os.close(error_read)
            os.dup2(source.fileno(), 0)
            os.dup2(output_write, 1)
            os.dup2(error_write, 2)
            os.close(output_write)
            os.close(error_write)
            sys.stdin = open(0, encoding="utf-8", closefd=False)
            sys.stdout = open(1, "w", encoding="utf-8", closefd=False)
            sys.stderr = open(2, "w", encoding="utf-8", closefd=False)
            code = 0
            try:
                os.chdir(request["directory"])
                os.environ.clear()
                os.environ.update(request["environment"])
                sys.argv = [action.__file__, *request["arguments"]]
                action.main()
            except BaseException:
                traceback.print_exc(file=sys.stderr)
                code = 1
            sys.stdout.flush()
            sys.stderr.flush()
            os._exit(code)
        os.close(output_write)
        os.close(error_write)
        captured = {"output": bytearray(), "logs": bytearray()}
        overflow = False
        with selectors.DefaultSelector() as selector:
            selector.register(output_read, selectors.EVENT_READ, "output")
            selector.register(error_read, selectors.EVENT_READ, "logs")
            while selector.get_map():
                for key, _ in selector.select():
                    data = os.read(key.fd, 64 << 10)
                    if not data:
                        selector.unregister(key.fd)
                        os.close(key.fd)
                        continue
                    destination = captured[key.data]
                    remaining = CAPTURE_LIMIT - len(destination)
                    overflow = overflow or len(data) > remaining
                    destination.extend(data[:remaining])
        _, status = os.waitpid(pid, 0)
        code = os.waitstatus_to_exitcode(status)
        if overflow:
            code = 1
            captured["logs"] = b"fixture helper capture exceeds 1 MiB"
        result = {key: base64.b64encode(value).decode() for key, value in captured.items()}
        result["code"] = code
        sys.stdout.write(json.dumps(result) + "\n")
        sys.stdout.flush()
