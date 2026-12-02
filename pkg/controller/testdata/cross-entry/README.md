This inert fixture is the complete 29-entry CF package from
[cf-workflows commit 574bab6](https://github.com/dk-code-factory/cf-workflows/tree/574bab6acc6e23e0421b6544a43e37b4eeec4995/cf_workflows/workflows/dk-pr-fix),
retained under its MIT license. `manifest.json` lists every source path, mode,
size and SHA-256, plus the archive SHA-256. Inspect the unchanged sources with
`unzip -p cf-package.zip workflows/main.yml` or list them with
`unzip -l cf-package.zip`. The archive includes declared workflow helper assets
and package resources; tests never execute those helpers.

Reproduce the archive and manifest with `python3 snapshot.py /path/to/cf-workflows`
using a checkout containing the exact recorded commit. ZIP members use sorted
Git tree order, fixed timestamps, recorded file modes and deflate compression.
The installed regression verifies the archive and every expanded member before
extracting bounded regular files into an owned temporary directory.

The test explicitly updates the engine version to its test binary version and
adds a scripted host dispatcher to `dk-config` and `dk-preferences`. Their
original workflow bindings, every other catalog entry and every workflow and
dependency byte stay unchanged. Its private derived deployment copy removes
only the unused bundled `agents.yml` template and descriptor resource, matching
the consumer's deployment projection and letting actual workspace configuration
retain its ordinary path semantics. This is a structural engine regression,
not consumer, provider or publication qualification.
