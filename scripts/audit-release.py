#!/usr/bin/env python3
"""Produce current dependency vulnerability reports without running providers."""
import argparse
from concurrent.futures import ThreadPoolExecutor
import json
from pathlib import Path
import subprocess

ROOT = Path(__file__).resolve().parents[1]
COMMANDS = [
    ("provider-cli-vulnerabilities.json", ["npm", "audit", "--prefix", "conformance/providers", "--package-lock-only", "--json"]),
    ("go-vulnerabilities.json", ["go", "run", "golang.org/x/vuln/cmd/govulncheck@v1.9.0", "-json", "-scan=module"]),
    ("npm-vulnerabilities.json", ["npm", "audit", "--prefix", "bridge/claude", "--package-lock-only", "--json"]),
    ("codex-image-vulnerabilities.json", ["npm", "audit", "--prefix", "images/codex", "--package-lock-only", "--json"]),
]


def run_audits(root, output, jobs):
    output = Path(output)
    output.mkdir(parents=True, exist_ok=True)

    def run_one(item):
        filename, command = item
        try:
            with (output / filename).open("w") as stream:
                result = subprocess.run(command, cwd=root, stdout=stream,
                                        stderr=subprocess.PIPE, text=True)
            code, diagnostics = result.returncode, result.stderr
        except OSError as error:
            code, diagnostics = 127, str(error)
        return {"file": filename, "command": command, "exit_code": code,
                "diagnostics": diagnostics[-4096:]}

    # Each audit owns a distinct report. map preserves inventory order, and the
    # pool joins every audit even when another reports vulnerabilities or fails.
    with ThreadPoolExecutor(max_workers=jobs) as executor:
        reports = list(executor.map(run_one, COMMANDS))
    summary = {
        "go_toolchain": subprocess.check_output(["go", "version"], text=True).strip(),
        "reports": reports,
        "all_checks_passed": all(item["exit_code"] == 0 for item in reports),
    }
    (output / "vulnerability-summary.json").write_text(json.dumps(summary, indent=2) + "\n")
    return summary


def positive_jobs(value):
    count = int(value)
    if count < 1:
        raise argparse.ArgumentTypeError("jobs must be positive")
    return count


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output", default=str(ROOT / "dist"))
    parser.add_argument("--jobs", type=positive_jobs, default=4,
                        help="maximum concurrent dependency audits (default: 4)")
    args = parser.parse_args(argv)
    summary = run_audits(ROOT, Path(args.output).resolve(), args.jobs)
    print(json.dumps(summary))
    return 0 if summary["all_checks_passed"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
