import Lake
open Lake DSL

package «formal» where
  leanOptions := #[⟨`autoImplicit, false⟩]

/-- Library of formal models, invariants, and proofs for the µPi teamwork protocol. -/
@[default_target]
lean_lib «Teamwork» where
  srcDir := "."
  globs := #[.submodules `Teamwork, .submodules `Swarm, .submodules `Hub, .submodules `Autoresearch]

/-- Opt-in token-budget hard-stop lifecycle model and invariants. -/
@[default_target]
lean_lib «TokenBudget» where
  srcDir := "."
  globs := #[.one `TokenBudget]

/-- Cross-harness regression invariants from formal/code audits. -/
@[default_target]
lean_lib «HarnessInvariants» where
  srcDir := "."
  globs := #[.one `HarnessInvariants]

/-- Lossless compaction / on-demand chat recall model and invariants. -/
@[default_target]
lean_lib «ChatRecall» where
  srcDir := "."
  globs := #[.one `ChatRecall]

/-- Per-turn shadow-git workspace snapshots and /undo safety invariants. -/
@[default_target]
lean_lib «Snapshots» where
  srcDir := "."
  globs := #[.one `Snapshots]

/-- Vibecode autonomous workflow orchestration model and invariants. -/
@[default_target]
lean_lib «Vibecode» where
  srcDir := "."
  globs := #[.one `Vibecode]

/-- Spec coverage registry consumed by the `spec-manifest` generator. -/
lean_lib «Spec» where
  srcDir := "."
  globs := #[.one `Spec]

/-- Bounded-search exploration entry point: `lake exe explore`. -/
lean_exe «explore» where
  srcDir := "."
  root := `Explore

/-- c-sexp term parser + canonical writer, shared with the Go implementation
(`internal/specsexp`). The format is pinned on the team board (see plan.md,
"c-sexp format"). -/
lean_lib «Sexp» where
  srcDir := "."
  globs := #[.one `Sexp]

/-- c-sexp round-trip + error-corpus tests: `lake exe sexp-test`. -/
@[default_target]
lean_exe «sexp-test» where
  srcDir := "."
  root := `SexpTest

/-- Spec coverage manifest generator: `lake exe spec-manifest` validates the
`Spec.lean` registry against the Lean environment and writes
`spec_manifest.csexp` (canonical c-sexp + scoped content hashes;
deterministic, drift-checked in CI). -/
lean_exe «spec-manifest» where
  srcDir := "."
  root := `SpecManifest

/-- Behavioral fixture corpus verification (slice S8): elaborating this library
parses every `fixtures/*.csexp` with the Sexp parser, checks the pinned schema,
asserts write->parse->write idempotence, and verifies each fixture's expected
outcome against the Lean model. Run from `formal/`: `lake build Fixtures`. -/
@[default_target]
lean_lib «Fixtures» where
  srcDir := "."
  globs := #[.one `Fixtures]

/-- Lean oracle exe (slice S10): `lake exe spec-oracle` evaluates every
`fixtures/*.csexp` through the real Lean model functions and writes canonical
outcome files to `fixtures/outcomes/<id>.csexp`; `lake exe spec-oracle --check`
regenerates and diffs against the committed outcomes (CI staleness gate, see
ORACLE_DESIGN.md §4). Run from `formal/`. -/
lean_exe «spec-oracle» where
  srcDir := "."
  root := `SpecOracle
