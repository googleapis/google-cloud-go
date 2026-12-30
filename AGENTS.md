Module-scoped agent instructions live alongside the module. See
`bigtable/AGENTS.md` for the bigtable Session subsystem.

This repository is a monorepo: firestore, spanner, storage, and other
modules may add their own `AGENTS.md` under their module directory as
they need module-specific guidance.

## Changing the Go runtime

Before you raise, add, or drop a supported Go version, follow
[go/sdk-platform:language-runtime](http://go/sdk-platform:language-runtime)
(Google internal). It lists every place to update, in order, so presubmits and
releases keep working. The language team decides when to change the runtime.
