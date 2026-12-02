# Component fixture materialization

The mandatory installed component test uses the complete CF package archive in
`../cross-entry`, including its original `skill-specialization.yaml` recipe.
`materialize.py` copies only `_lookup`, `_literal` and `_materialize` from
`cf_workflows/skill_installation.py` at CF commit
`574bab6acc6e23e0421b6544a43e37b4eeec4995` (MIT; see `../cross-entry/LICENSE`).
The source file SHA-256 is `1be478126a9896d35da5e3f1261a5a75ea44badfc5a7d7b2a1b8542c2daf01fd`.
The test passes parsed original documents and concrete fixture selections as
JSON, so no YAML library or provider package is needed in the Python process.

The original recipe owns every graph change. The test creates a captured
specialized derivative with explicit role and skill files; this is deterministic
engine component-inspection evidence, not consumer helper/storage qualification.
