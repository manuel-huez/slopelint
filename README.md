# slopelint

Opinionated linter for Go, TypeScript, and Python. It reports redundant checks,
repeated code, dead code, overbuilt APIs, oversized code, and weak tests. Model
checks find duplicate behavior and review comments, suppressions, swallowed
errors, and tests. Early-stage: expect breaking changes.

## Requirements

- Go 1.26.5+.
- Local runs with model checks (the default) also need:
  - [Codex CLI](https://github.com/openai/codex), logged in with `codex login`
    (needs a ChatGPT plan). **Uncached source is sent to the Codex service.**
  - An [embedding server](#embedding-server).

A local run stops at once if either is missing. CI needs neither.

## Install and run

```bash
go install github.com/manuel-huez/slopelint/cmd/slopelint@latest
slopelint ./...
```

| Flag | Purpose |
| --- | --- |
| `-json` | Emit `issues` and `rules`. Each issue has `position`, `kind`, `message` and `severity` (`error` or `warning`) |
| `-closed-world` | Check dead code, inputs and return values with the module's `main` packages as all production entrypoints. Use `./...` from the module root |
| `-explain-branches` | Compare Go edits, show counterexamples, trace test requirements and estimate cascading changes. Includes `-closed-world` |
| `-cache=false` | Ignore cached results |
| `-max-states=N` | Symbolic states before widening (default 32) |
| `-version` | Print version |

Text output groups findings by rule and shows errors first. Each line
keeps `path:line:col:` so an editor can open the location.

- **Errors** fail the scan with exit code `3`.
- **Warnings** can be ignored. A clean scan or a scan with ONLY warnings
  exits with `0`.

Exit code `1` means the tool failed. Exit code `2` means invalid arguments.

`go vet -vettool="$(command -v slopelint)" ./...` also works, per package and
without model checks or repo-wide dead code. go vet prints each finding alone,
so each one ends with its rule and fix.

## CI

CI runs no models. It runs every rule and takes model results from the
[shared cache](#shared-cache), so it needs read access to the remote. `CI=true`
selects this mode. Pin the version you run locally.

```yaml
- uses: actions/setup-go@v6
  with:
    go-version-file: go.mod
- run: go install github.com/manuel-huez/slopelint/cmd/slopelint@v0.8.15
- run: slopelint ./...
```

If the shared cache lacks a result for the code, CI fails: run slopelint
locally on that commit, then rerun CI.

## Environment

| Variable | Values |
| --- | --- |
| `SLOPELINT_LLAMA_URL` | Embedding server; default `http://127.0.0.1:18080` |
| `SLOPELINT_EMBEDDING_MODEL` | Model name the server must report; default `jina-embeddings-v2-base-code` |
| `SLOPELINT_SIMILARITY_THRESHOLD` | Same-file source score gate, between 0 and 1; other gates move with it; default `0.970` |
| `SLOPELINT_SIMILARITY` | `local`, `ci`, or `off` (no similarity or review); default `ci` when `CI`, `WORKERS_CI`, or `CF_PAGES` is set, else `local` |
| `SLOPELINT_CODEX_DESCRIPTIONS` | `auto` or `off` (no Codex: no descriptions or review) |
| `SLOPELINT_CACHE` | `0` disables the cache in `os.UserCacheDir()/slopelint` |

## Shared cache

In a Git repository, slopelint shares its cache through two hidden refs that
all worktrees see, so other machines skip model calls and repeat analysis:

- `refs/slopelint/similarity-v1`: Codex descriptions, review verdicts and
  vectors. Records are only added.
- `refs/slopelint/analysis-v14`: analysis results of the last `./...` run from
  the module root. Each such run replaces it.

When the local cache cannot answer a run, slopelint fetches the refs from the
branch's remote (else `origin`); after the run it pushes them. CI only reads
them. Branches and diffs do not show the refs. A failed fetch or push only
warns; slopelint never asks for a password. Files already in
`os.UserCacheDir()/slopelint` join the refs when a run uses them. Analysis
results are shared only between installs of the same tagged version.

To keep the refs local, run `git config slopelint.shareCache false` (add
`--global` for all repositories).

## Embedding server

Run `llama-server` with
[jina-embeddings-v2-base-code](https://registry.ollama.ai/v2/unclemusclez/jina-embeddings-v2-base-code/blobs/sha256:33a8a1b6a1cbba662f292d32bb55f8d109c0e6cb02de2d243a1b70705ea20986)
and the flags below. It is the recommended default, and the default threshold
is tuned for it. To use another model, set `SLOPELINT_EMBEDDING_MODEL`; it
likely needs its own `SLOPELINT_SIMILARITY_THRESHOLD`. Cached results depend
on both, so every machine and CI must use the same values. slopelint rejects a
server that reports another model name.

```bash
llama-server --model /path/to/jina-embeddings-v2-base-code.gguf \
  --alias jina-embeddings-v2-base-code --embedding --pooling mean \
  --ctx-size 8192 --batch-size 2048 --ubatch-size 2048 --parallel 4 \
  --host 127.0.0.1 --port 18080 --sleep-idle-seconds 300
```

## Rules

slopelint scans Go packages and the tracked `.ts`, `.tsx`, and `.py` files under
the scanned directories. It skips hidden, `node_modules`, `vendor`, and
`testdata` directories, `.d.ts`, `.gen.ts`, and `.min.` files, and generated
files. TypeScript and Python rules use one file's syntax, so they catch less
than the typed Go rules.

### Structure

| Rules | Finds | Go | TS | Py |
| --- | --- | :-: | :-: | :-: |
| `control_flow_merge`, `boolean_ceremony`, `control_flow_pyramid`, `temp_alias` | Branches to merge, ifs that return `true`/`false`, nested final ifs, single-use aliases | ✅ | ✅ | ✅ |
| `trivial_wrapper`, `generic_naming` | Private helpers that only forward, generic helper names | ✅ | ✅ | – |
| `abstraction_overkill` | Private interfaces with one implementation | ✅ | – | – |
| `redundant_condition`, `redundant_subexpression`, `unreachable_case`, `redundant_default` | Conditions decided by earlier checks, callers, callbacks or queue inputs, and boolean operands that cannot affect the result | ✅ | – | – |
| `unreachable_range` | Loops over slices that are always empty, including variadic arguments every caller omits | ✅ | – | – |
| `redundant_guard` | Early returns that agree with the following return, and guarded assignments to local copies that can run unconditionally or be removed | ✅ | – | – |
| `complexity_simplification`, `guard_complexity` | Complex conditions with a simpler equivalent | ✅ | – | – |
| `append_ceremony`, `range_ceremony`, `normalization_ceremony`, `serialization_ceremony` | Needless guards around append, range, normalization, and encoding | ✅ | – | – |
| `loop_membership_scan`, `loop_sort`, `loop_invariant_work`, `loop_external_call`, `nested_lookup_loop`, `pairwise_comparison_loop` | Slow work inside loops | ✅ | – | – |
| `api_overkill`, `result_wrapper`, `predicate_signature`, `unused_private_param`, `bool_mode_param`, `optional_result_triple` | Overbuilt signatures and APIs | ✅ | – | – |
| `prod_must_panic`, `sentinel_error_break` | Panics in production code, sentinel errors used for control flow | ✅ | – | – |
| `detached_context` | `context.Background()` or `context.TODO()` where the function or its caller already has a context | ✅ | – | – |
| `behavior_clone` | Functions or blocks with the same behavior, even with other names or independent statements in another order | ✅ | – | – |
| `parametric_clone` | Functions or blocks that differ only in one or two constants, fields, callees, or types | ✅ | – | – |
| `sibling_clone` | Similar Go functions and sections, including distinct algorithms proved to return the same value. Standalone warning. | ✅ | – | – |
| `narrow_state` | Interface values that consumers repeatedly unpack into concrete types | ✅ | – | – |
| `pass_through_record` | Intermediate records that pass fields between representations | ✅ | – | – |
| `repeated_workflow` | Shared work across Go functions, helpers and callbacks | ✅ | – | – |
| `specialize_layer` | Helpers that simplify when specialized for their callers | ✅ | – | – |
| `dead_code`, `local_field` | Unreachable declarations, fields never set or never read in production, fields one function could keep as a local | ✅ | – | – |
| `untested_path` | A production path with no in-process route from Go tests | ✅ | – | – |
| `duplicate_test_case` | Go test cases with the same deterministic calls, inputs and failure checks | ✅ | – | – |
| `ineffective_assertion` | A Go test condition that cannot trigger its failure call | ✅ | – | – |
| `masked_test_case` | A Go test accepts any error and its inputs prevent a later check | ✅ | – | – |
| `untested_branch` | A production branch that the inputs from Go tests rule out | ✅ | – | – |
| `unasserted_branch` | A branch where picking one result instead of the other cannot change an analyzed Go test outcome | ✅ | – | – |
| `redundant_branch` | Both paths give the same result or one choice preserves what production and test callers observe | ✅ | – | – |
| `unused_result` | A Go return value discarded by all callers, including tests and callers that forward results | ✅ | – | – |
| `constant_result` | A Go result that always has the same value on normal return | ✅ | – | – |
| `unasserted_result` | A result discarded by production whose test uses end in diagnostics or discarded calculations | ✅ | – | – |
| `test_only_result` | A return value read in test code and discarded by production callers | ✅ | – | – |
| `test_only_guard` | A test selects a different path or rejects a simplification that preserves production behavior | ✅ | – | – |
| `test_only_parameter` | A parameter that receives one value in production and a different value in a test | ✅ | – | – |
| `test_only_input` | A field read in production that ONLY tests appear to set directly to a nonzero value | ✅ | – | – |
| `unassigned_input` | An untagged field read in production with no direct nonzero production assignment or direct test use | ✅ | – | – |
| `field_leak`, `type_tangle` | Two or more outside functions changing, or reading into a changing, field of a guarded struct, over 7 mutually dependent types in a package | ✅ | – | – |
| `module_cycle` | Circular imports between modules | – | ✅ | ✅ |
| `const_grouping`, `var_grouping`, `type_grouping`, `mixed_const_prefixes` | Declarations to group | ✅ | – | – |

Block clones are reported only when one shared function saves at least 1
statement, after the function and its return, and the call and early-return
check at each copy. An error check right after the block also checks the call.

### Size

| Rules | Finds | Go | TS | Py |
| --- | --- | :-: | :-: | :-: |
| `oversized_owner_file`, `long_function`, `long_param_list`, `god_receiver` | Files over 1,000 lines, functions over 40 statements (closures inside count, but a Go closure or Python def called from two places, or a Python def passed as a callback, counts as its own function; a switch counts one per case plus its longest case; a Go error check that only returns counts as one), over 6 params (Python skips those with defaults; TS and Python skip a function their file only passes as a callback), types or classes over 40 methods (Go also counts functions that take `*T` first, after any context; all count methods of types they embed or extend that no outside type shares) | ✅ | ✅ | ✅ |
| `wide_directory` | Directories with over 25 production files | ✅ | ✅ | ✅ |
| `long_result_list` | Over 3 results, not counting a trailing `error` | ✅ | – | – |

### Tests

| Rules | Finds | Go | TS | Py |
| --- | --- | :-: | :-: | :-: |
| `test_sleep` | Real sleeps in tests | ✅ | ✅ | ✅ |
| `test_focused` | `.only`, `fit`, `fdescribe` | – | ✅ | – |
| `test_no_assertion`, `test_not_parallel`, `test_fatal_panic`, `test_global_func_stub` | Tests that cannot fail, run serially or call `t.Parallel()` twice (helpers in other packages count), panic, or stub package functions | ✅ | – | – |
| `table_test_grouping`, `const_value_test`, `repeated_test_fixture`, `test_support_filename` | Unnamed table cases, tests of constants, copied fixtures, misnamed test helpers | ✅ | – | – |

### Model: duplicates

| Rules | Finds | Go | TS | Py |
| --- | --- | :-: | :-: | :-: |
| `semantic_duplicate` | Functions of 50+ tokens with similar source or behavior | ✅ | ✅ | ✅ |

The embedding server turns each function into a vector, and functions with
close vectors in the same or a nearby package are reported. For Go, Codex
(`gpt-6-luna`) also writes a short description of what each function does, and
the descriptions are compared the same way. A match is a hint, not proof: merge
the code, or ignore the finding with the user's approval (see Directives).

### Model: code review

| Rules | Finds | Go | TS | Py |
| --- | --- | :-: | :-: | :-: |
| `comment_noise`, `comment_excuse`, `comment_crutch` | Comments and suppressions that restate code, excuse it, or explain unclear code | ✅ | ✅ | ✅ |
| `swallowed_error` | Dropped or caught errors that hide failures | ✅ | ✅ | ✅ |
| `test_trivial`, `test_mock_only`, `test_wasteful` | Tests that check nothing real, only mocks, or waste time | ✅ | ✅ | ✅ |
| `test_repeated_steps` | Tests that should share a table or fixture | ✅ | ✅ | ✅ |
| `test_serial_excuse` | Weak `//slopelint:serial` reasons | ✅ | – | – |
| `helper_fragment` | Private functions with one caller that are a piece of it, not a job of their own | ✅ | ✅ | – |

Codex (`gpt-6.1-terra`) judges each declaration; each finding is its advice.
It accepts an item when unsure, and a test group must be flagged by two
separate answers. Review findings have no override: fix the code. Verdicts are
cached per declaration, so unchanged code causes no model calls.

### Other

| Rules | Finds | Go | TS | Py |
| --- | --- | :-: | :-: | :-: |
| `invalid_ignore`, `stale_ignore` | Malformed `slopelint:ignore` directives, ignores no finding uses | ✅ | ✅ | ✅ |
| `invalid_contract`, `stale_complexity_suppression` | Malformed `ensures` directives, complexity `//nolint` that no longer applies | ✅ | – | – |
| `parse_error` | Files the parser cannot read | – | ✅ | ✅ |

### Go dead code

Run `slopelint -closed-world ./...` from the module root to check production
reachability. When one unused function leads to others, the first error
includes the group size and a direct test reference if found. Line counts
cover function and method declarations. Shared helpers count toward neither
group.

`untested_path` blocks when a production function has no in-process path
from the Go tests in the scan. Slopelint follows references from tests,
examples, fuzz targets and initializers through helpers and callbacks.
It groups dependent helpers under the first finding. A separate process
can still run the code. Add a test that checks the outcome or remove the
path if it is unsupported.

Run `slopelint -explain-branches ./...` in a module with a production
`main` package to inspect the analysis.
The report counts decisions in production functions with tracked test
inputs. Short-circuit expressions can contain several decisions.
An input can force one outcome, different inputs can force both, or
the outcome can remain unknown. These counts do NOT measure execution.
Each unresolved decision counts once per observed cause. The report
ranks causes by the number of decisions with that cause alone.
Fixing a cause can expose another one.

With `-json`, read `branches.requirements` before `branches.changes`.
Slopelint works back from existing Go tests through helpers and literal
tables. It needs no scenario files. It can read arrays, slices and maps
with constant string keys, including named tables with a single use.
Rows start at 1 in source order. Map iteration order stays unknown.
Each requirement gives the test, failure call, predicate, helper calls,
and the outcome needed to pass (`want`).

| Field in `branches` | What it counts |
| --- | --- |
| `failureSites` | Distinct failure calls such as `t.Fatal` |
| `assertions` | Predicates leading to those calls. Several can share a call. |
| `constrained` | Predicates with a required outcome on at least one input |
| `traced` | Predicates where that outcome rules out a branch in the code supplying the value |
| `evaluated` | Predicates with a known result for at least one input, if reached |

A predicate counts once even if several rows or helper calls supply
requirements. `baseline` describes the original check **if reached**.
For example, both 4 and 7 pass `value > 0`. Slopelint can prove that
without knowing which value the caller gets. A failure on a conditional
path does NOT establish that the test fails. See `assertionObstacles`
for unresolved checks.

`excludes` lists original branch outcomes incompatible with a passing
check. Changing a branch can break the assumption that excluded it.
Use `changes` for the separate comparison on the same inputs.

Slopelint tries the excluded outcomes first, then checks branches
in the nearest calls before deeper helpers. It considers up to
`-max-states` branches per input and predicate. It limits work on
changes separately so earlier edits cannot crowd out later test rows.

Each change forces one decision to the value in `keep` after evaluation.
For a simple `if`, this selects one arm. With `operand: true`, it changes
ONLY the indicated part of a `&&` or `||` condition when reached.
For example, forcing `!valid` to false in `empty || !valid` keeps the
empty check. It cannot justify deleting the whole condition.

- `equivalent` preserves the observable behavior within the scope in
  `equivalentFor`. Check whether the proof covers all inputs, the current
  callers or only what those callers observe.
- `test outcomes unchanged` preserves the observed results for the
  analyzed tests. A production caller can still need that behavior.
- `check rejects change` means a passing predicate becomes a failure
  on the same input if both versions reach it.
- `forces failure if checked` means the changed predicate must fail if
  reached. The original result is unknown. The report says when forcing
  the other outcome would make the same check pass.
- `different return` gives a `counterexample` at function entry. It lists
  the arguments, machine word size and results before and after the edit.
  A caller may never supply that input. A function can return a different
  value even if all current callers get the same answer.

`modeled` counts edits compared with the Go solver. `counterexamples`
counts concrete examples, including those paired with a narrower proof
or a rejecting assertion. `different` counts edits where the example is
the strongest result. A partial scope such as `production callers` with
an unresolved test outcome does NOT justify a deletion.

Slopelint excludes checks after a known test exit. For example, an
earlier `t.Fatal` stops the test. An earlier `t.Error` lets it continue.
An unlisted edit has NO proof. A skipped check, an unknown return or
an analysis limit does NOT establish that an edit is safe.
The report reuses package results, recomputes cross-package facts and
does NOT affect lint severity or run the tests.

`branches.testOverlap` groups named tests that reject the same nonempty
set of changes. Each change must turn a passing check into a failure if
reached. A test counts once per change, even if several rows or helpers
detect it. The tests can still protect different behavior. Overlap alone
does NOT produce a lint finding.

`ineffective_assertion` blocks a check that cannot trigger its failure
call. For example, after `if err != nil { t.Fatal(err) }`, checking the
same unchanged error again cannot catch a failure. A stronger guard can
also make a later check redundant, including in a called test helper.
For example, checking for zero rows adds nothing after requiring four.
A call to `t.Error` allows the test to continue, so it does NOT
establish that fact.

`masked_test_case` warns when a test accepts any error and its inputs
guarantee an error on normal return before a separate check can run.
For example, every row can omit a required JSON field, even the row
meant to test a later validation. The warning identifies the rows and
the skipped check. It cannot tell which rejection the author intended.
Supply valid earlier inputs and check the specific error when it matters.
Slopelint can follow shared table inputs and missing keys in literal
JSON objects decoded into fresh structs. Unknown transformations,
custom decoders and reused readers can prevent this proof.

`duplicate_test_case` is a blocking check in `-closed-world` mode.
It compares tests, literal table rows and subtests in the same Go package.
It follows direct helpers and compares the sequence of calls, typed
inputs and failure checks. It distinguishes different results of the
same call, including an error, and distinguishes setup from a call that
`&&` or `||` can skip. Local names, case labels and plain diagnostic
text do not matter.

Slopelint checks repeatability ONLY for matching cases. A call that
reads changing state rules out a finding. Replaying a request against
a warm cache can check a different outcome.

With `-explain-branches -json`, compare `branches.indexedTests` with
`branches.tests`, the number of named `*testing.T` tests in the loaded
files. This includes platform-specific tests that cannot be compared.
`indexedCases` counts the cases Slopelint could compare in those tests.
`unverifiedMatches` counts matching cases where it could NOT establish
repeatability. Unsupported setup can exclude a whole test. Zero duplicate
findings alone cannot tell you how much of the suite was checked.

`branches.removals` lists individual production edits, largest first.
Each `position` points to the guard, even when a fixed parameter or
return value explains it elsewhere. Slopelint retains the condition's
effects and checks which calls and declarations lose their last use.
It recomputes fixed inputs and return values, then repeats for newly
redundant branches in `cascade`. The `-max-states` bound includes the
initial edit. `truncated` marks a chain with more edits pending.

- `unused` lists declarations that lose their last reference, including
  dependent types and fields. A private method can lose its last direct
  call even if the type survives. Unknown dispatch, method values and
  interface requirements can keep the method live.
- `signatures` lists newly fixed or unused parameters and results of
  surviving functions. Indexes start at 1.
- `testOnly` lists declarations still referenced by test code. `tests`
  and `testHelpers` trace those references. They do NOT prove that a
  test is unnecessary.
- `repeatedTests` pairs cases that would become duplicates after removing
  the arm and its unused parameters. Only constant arguments can drop
  out of the comparison. The same repeatability checks apply.
- `delivery` gives the evidence for an unreachable queue fallback.
  `origins` lists possible values and marks test inputs. `through` lists
  relevant calls and queue operations in source order, NOT execution order.

`lines` counts each source line once across the chain, including
comments and blank lines inside removed spans. Do NOT add independent
edits together. The count excludes signature changes and code still
needed by tests. Apply one edit and rerun. Rewriting two returns as
one call has no single-arm line estimate.

A test that calls `handlers["read"]()` can leave a separate `"write"`
handler untested. Slopelint follows function literals and named functions
through direct calls, return values, struct fields and map lookups.
Ruling out one registration preserves other uses of the same function.
Slopelint then checks which inputs can still reach the next helper.
An unknown key, an escaped address or a call into unavailable code can
keep a path open.

`untested_branch` compares inputs from production and from Go tests.
It follows direct calls across packages and keeps values from each test
case together. It can track individual fields through copied records,
arrays and small slices, including `append` and `copy`. A possible write
through an alias can hide elements while leaving the length and other
copied fields known.
A guard on one return value can constrain another result of the same
call. Facts shared by all callers also feed the redundant guard checks.
Different arguments can force the same decision. If every production
and test caller passes a nonblank label, a fallback for an empty label
after `strings.TrimSpace` cannot run. A proof that a condition is
redundant takes priority over a request to test that branch.

If ONLY the tests rule out a branch, add a test that checks the missing
behavior or remove it if unsupported. For example, a test suite that
always passes positive sizes can miss an empty-input fallback.

`unasserted_branch` compares the results of a branch on the same inputs.
For example, a test that checks `size > 0` accepts both 1 and 2. A test
that checks `size == 2` on the input that selects 2 distinguishes them.
A prefix check for `"ok-"` accepts both `"ok-left"` and `"ok-right"`.
Slopelint follows all uses through callers and test helpers. It works
back from each check to the values it reads, including fields copied
into local records. If both counts increase by one, checking only their
difference still accepts the change. It keeps earlier loop iterations
separate. An unknown use, a possible panic or a side effect in a
changed arm stops the proof. A test can log a different diagnostic.
Check the production requirement before removing a branch. Keep any
effects of evaluating its condition. When the same proof also holds
for production callers, `redundant_branch` asks for simplification.
Even if ONLY tests take one arm, Slopelint checks whether they would
notice a switch to the result production already gets.

For a supported Go decision Slopelint builds two versions of the function
in memory. They share inputs. One redirects a single edge after evaluating
its condition. A SAT solver looks for a difference in returns or effects.
It checks unrestricted inputs first. With a complete call graph it can
also restrict each query to the argument combinations of production or
test callers. Unknown arguments stay free. A fast check of selected inputs
can disprove equality. It can NEVER establish it.

The solver models integer overflow and conversions, Boolean conditions,
nil checks, comparisons to literal strings, slice and string lengths,
read-only fields of copied records and supported pure calls. Proofs using
machine-sized integers must hold at both 32 and 64 bits. A loop step must
return the same results or take the same back edge with the same state
for the next iteration. Opaque operations must occur in the same order
with the same inputs. Slopelint withholds concrete examples that depend on
an opaque result or an arbitrary loop state. A timeout, an unsupported
cycle or a size limit leaves the query unresolved.

Slopelint can also follow integer
differences through helpers, even with unknown arguments. For example,
adding 4 changes an integer but preserves its low two bits. A caller
that also logs the full value prevents that simplification. An equal
shift preserves equality but can reverse ordering on overflow. A guard
before a loop can be redundant if the loop would take zero steps and
the continuation has the same result and effects. A wrapper can return
a call's results directly ONLY if each result matches on every possible
normal return, including errors.

Slopelint follows known strings through slices, concatenation, common
`strings` calls and bounded `range` loops. Case conversion, case folding
and `TrimSpace` require ASCII. Exact integer calculations must fit on
both 32-bit and 64-bit Go.

These checks use source for the current build. They never run tests.
Slopelint follows named constants in production and test files. It also
checks self-contained constant groups in the Go standard library.
The 32-bit and 64-bit values must agree with the compiler's export data.
Missing definitions and platform-specific values stay unknown.
An unknown condition keeps both paths open. If a function exceeds the
`-max-states` limit, Slopelint uses unknown inputs for that function.

In modules with a production `main` package, `unused_result` follows
individual return values across packages. If `wrap` returns `read()` and
all calls to `wrap` discard the second value, Slopelint can flag that value
in both signatures. Keep required operations and error handling. The check
skips errors, indirect calls, exported methods and methods that could
implement an interface. It can follow locals, field reads, slice lengths
and arithmetic. It stops at a control decision, a possible panic or a use
it cannot trace.

`api_overkill` checks private parameters that always receive a zero
value. With `-closed-world`, it also finds parameters that receive the
same constant in every production and test call, including through
forwarding functions. It skips generic signatures, variadic tails and
indirect calls. A different or unknown input stops the proof. A fixed
argument does NOT mean the function or the value itself can go.

`constant_result` blocks when all normal returns give a caller the same
nil, boolean, integer or string. It can use fixed arguments to rule out
branches. For example, if every caller passes 64, a check for `limit <= 0`
cannot return an error. If a reader always returns
a nil error and its caller can ONLY return that error or nil, Slopelint
reports both signatures in one scan. Remove the error results and their
checks. Keep the reads and any other effects. A possible panic does NOT
make the call safe to remove. Unknown values and cycles prevent a proof.

Both rules can point to an unreachable `if` or `else` body. Keep any
work in the condition. For `err != nil || len(queue) != 0`, a fixed
nil error removes ONLY the first check. A nonempty queue can still enter
the branch. Findings apply to the selected Go build and its tests.

`unasserted_result` blocks when production discards a result and every
test use ends in a discarded calculation or a diagnostic argument.
Remove the result or add a test that checks the outcome. Keep any required
effects of the call. A custom formatter can observe its arguments, so
Slopelint treats such uses as unknown.

`unassigned_input` is an error for missing evidence. Production constructs
a type with a nonempty literal and reads an untagged field. Slopelint sees
no direct nonzero production assignment and no direct use in test code.
Decoders and interfaces can hide writes, so this is NOT proof that the
field is unused. Remove the unsupported input or add a Go test that uses
it and checks the outcome. A test may also require the default value.

These warnings identify differences between production and test code.

- `test_only_result` names a test or fixture that takes a value discarded
  by production callers. For a direct comparison, it also names a value
  that leads to a test failure if the comparison runs. Slopelint follows
  value-preserving type changes. For example, it can show that a date
  must match an earlier `time.Date` value when checked with `Time.Equal`.
  A comparison with the result itself gives no such evidence. An unknown
  use, such as a call to a test helper, stays a warning.
- `test_only_guard` compares production calls with individual calls in Go
  test files. For example, production passes `nil` and a test passes a
  callback. The warning identifies a check that changes if reached.
  For exported functions it can name the row in a literal Go test table,
  including a row used inside `t.Run`. If a production guard always
  returns, the warning can identify the code that callers skip.
  This alone does NOT prove that an assertion depends on it.
  When the same edit preserves production behavior and changes a passing
  test predicate to a failure, the warning names that check. The result
  applies if the test reaches the check.
  Slopelint compares up to `-max-states` distinct test inputs per function
  (32 by default).
- `test_only_input` names test code that supplies an input. If zero triggers
  an early return, the warning estimates the affected lines. The analysis
  also follows values forwarded into helpers and tests that call a
  function whose signature would change.
- `test_only_parameter` shows a fixed production argument and a test call
  that supplies another value, including through a helper. Check whether
  production needs that option. If all callers agree, `api_overkill` can
  block instead. An unknown test argument proves neither case.

For `test_only_input` and `unassigned_input`, inspect `branches.inputs`.
Each entry lists production reads and direct test assignments, including
those in helpers. Slopelint assumes **every production read of one field
returns its zero value** and applies the resulting guard changes together.
It uses the current source, with NO revision history or scenario file.

When that assumption affects code, `impact` follows removed calls,
newly fixed arguments and further guards. A fixed parameter alone can
produce a signature change with zero affected statement lines.
`impact.lines` counts the affected source lines once. `exposedLines`
also includes declarations that tests can still reference. Indirect
writes and test requirements can invalidate a proposed edit. Neither
count guarantees a saving.

For an integer result guarded by that input, Slopelint can compare two
changes against a Go test or a callback passed directly to `t.Run`. It
uses collections built in the same straight-line sequence as the call.
Captured values and values from earlier branches stay unknown.
Both changes keep the work inside the function.

- Slopelint checks integer values and collection lengths against the
  bounds in a test. For example, a test requiring a score of at least two
  rules out both returning zero and capping the score at one. A test
  requiring a positive score rules out ONLY zero. Slopelint reports a
  conflict when every modeled result of the edit fails a check if reached.
  It skips checks that already contradict the original result.
- If a helper chooses one item from a list, Slopelint can also check whether
  capping the result at one keeps the same choice. It compares the ordered
  calls, their arguments and the selected item for each possible score
  sequence in the model. This applies ONLY to that call with those inputs.
  An assertion that rules out the cap in another test takes priority.
- When two options can tie under the cap, the warning can give a score
  sequence for a reversed copy of the list. Use it to design a test.
  The scores may depend on external data. The example does NOT establish
  that a real run can produce them. A bound on one return applies ONLY
  to that return, even if another path has a different cost.

The comparison follows local copies, direct calls, bounded loops and
slice lengths. It drops facts on possible writes through aliases and stops
when it cannot bound the result. `-max-states` limits paths and score
sequences. Slopelint runs NO application or test code. It does NOT prove
the test passes, reaches that check or covers every supported input.
Run again after an edit to find newly unused helpers.

### Go guard checks

For `if a < b { return true }` followed by `return a <= b`, keep the
second return. The first return can run, but it never changes the answer.

For a fresh local copy, remove an assignment that always leaves the copy
unchanged. If the assignment only leaves it unchanged when the guard fails,
keep the assignment and drop the guard. A finding on one operand applies
only to that operand.

The CLI follows simple helpers in the packages you scan. Include both the
caller and the helper for proofs that need the helper's body. The Go
analyzer can read bodies in its own package and imported summaries.

A caller can also rule out a helper's return value. For example, a helper
may return a nil pointer ONLY when its input is nil. If the caller first
rejects nil inputs, a nil check on the returned pointer is redundant.
Keep the call. A second way for the helper to return nil can make the
check necessary again.

The checks follow direct calls to private functions and methods. They also
follow a function literal when its recipient only calls it directly.
With `-closed-world`, Slopelint also checks direct calls to exported
functions across the module. For example, if callers pass sizes of 32,
64 and 256, the guard `size <= 0` is always false.
Every call must guarantee the fact, including calls in tests. Examples
include a non-nil receiver, a field copied with a struct, and a nil slice
when every caller omits variadic arguments. A loop that never runs can
still use a parameter that other code needs.

The CLI can carry bounds on slice lengths and facts about fields through
constructors, direct calls and returned values across packages. If a
validator rejects empty input with an error, a caller that checks the
error can rule out empty input in the next helper. An untracked caller,
a write to the value or a different test input can prevent that proof.

For example, if a helper returns `min(limit, n)`, its result cannot exceed
`limit`. The checker can follow that bound through a callback to a guarded
assignment. It skips edits that could add or remove a side effect or panic.
Only wall-clock comparisons can form chains across three times. Equal
instants may have different Go values, so replacing a time on a tie also
requires proof that the helper kept the original value.

#### Queued inputs

With `-closed-world`, Slopelint reports an unreachable type-switch
default as `redundant_default` and an unreachable failure branch of a
type assertion as `redundant_condition`. Both are errors.
For example, one worker might start with a request, queue a page and
retry that page. If every possible input is a request or a page, a
fallback for other types cannot run. A direct test call with a nil
value prevents the finding. A typed nil pointer still has a type.

Slopelint follows the checked field through copies, slice operations,
channels, goroutines, callbacks and resolvers. It ties each private
queue to its worker and follows retries and follow-up work until no
new inputs appear. It also checks calls that bypass the queue.
This analysis uses existing Go source and tests. It runs neither.

The proof applies to the analyzed build and assumes race-free Go and
the standard library contracts, including `context.Context`. An unknown
writer, a possible rejection or an analysis limit prevents the error.
If the switch must return, handle the last possible case after the
switch and preserve its type binding.
The estimated lines do NOT include the cost of rewriting the last arm.

### Sharing Go code

These checks use Go source and types. They do NOT run your program or
tests, call a model or require a scenario file.

- `behavior_clone` blocks on equivalent supported operations. For some
  loops, Slopelint checks the empty input and proves that one more item
  preserves equal results. This covers any input length. For example, two
  interval mergers can start with an empty slice or with the first interval.
  The check accounts for nil slices, mutations, sorting and ties. Date
  proofs that need a fixed `time.UTC` require a closed build and check the
  loaded sources for writes and address-taking.
- `parametric_clone` blocks when the copies have the same structure and
  differ in a small set of values that can become parameters.
- `sibling_clone` warns when the steps look alike or a proof needs an
  assumption. For example, two sorts may put equal keys in a different
  order. A callback can inspect its caller. Check those differences
  before sharing code.
- The same warning can identify different implementations of a pure
  decision. Samples pick candidates. A solver then checks for an input
  that changes **any** return value. It handles supported struct fields,
  direct calls and multiple results, with both 32-bit and 64-bit machine
  integers. Unknown effects or an inconclusive solver result prevent an
  equality claim. Equal rules may still need to change independently.

The normal scan reports findings. To get the detailed report with ONLY
static checks, run this from the module root.

```bash
SLOPELINT_SIMILARITY=off slopelint -explain-branches -json ./... > report.json
jq '.branches.combined, (.branches.consolidations[] | select(.implementation))' report.json
```

The report reuses successful result comparisons and rewrite checks when
their inputs match. It still rebuilds the source evidence, so it takes
longer than a cached scan.

Each entry groups the copies under `groups`. Matching calls can connect
a group of helpers to their callers. For operation matches, `runs` lists
the physical lines that match across every member, in source order.
`section` marks a match inside a function.

`branches.consolidations` ranks proposals by `netLines`. With no
`implementation`, this is an estimate based on repeated code
(`matchedLines`) and the cost of sharing it (`addedLines`).

With an `implementation`, Slopelint checked a concrete edit in memory.

- Within a package, it can replace repeated bodies with calls to a
  shared helper. Types, constants and functions can vary. Slopelint
  substitutes each caller's arguments back into the helper and checks
  that the operations and name bindings match the original.
- With all direct callers available, it can redirect calls to an
  equivalent function or move it to the package that owns its type.
  It rechecks references, arguments and guards. `impact` includes
  possible follow-up changes. ONLY edits in `implementation.edits`
  count toward measured savings.

Read `proof` and `assumptions` before using an edit. Each range starts at
`start` and stops before `end` in the original file. Columns count bytes
from one. Slopelint type-checks the changes and measures formatted,
nonblank production lines and control statements (`if`, loops, switches
and `select`). Test edits do NOT count as savings.

Each proposal starts from the original code. `branches.combined` gives
one measurement when multiple proposals pass a joint type check and
dependency checks. The behavior evidence applies to each proposal
separately. Do NOT add the independent counts. Rerun after each edit.

`branches.comparisons` reports the size of the similarity search.
It indexes functions with at least 6 lines and 20 to 1,536 operations.
It compares up to 48 candidates per function and skips common sequences
at more than 64 sites. Sections span up to 16 adjacent statements.
`limited` counts functions affected by the size or candidate cap.
These limits apply to the search for similar operations. The exact
checks run separately.

### Comparing Go designs

Run `slopelint -closed-world ./...` at the root of a Go module with a
production main package. Four warnings compare designs using the same
typed calls, field uses and test references as the existing checks.
They do NOT execute the program or its tests. No scenario file is needed.

Use `-explain-branches -json` to inspect `branches.refactorings`.
Each entry identifies the target, the change to consider and its limits.

- `narrow_state` links concrete writes to type assertions on the same
  field. The `inputs` of a variant show calls, type arguments and
  helper or callback returns that can supply the write. A returned
  status can prevent a value from reaching the write. Slopelint uses
  the checked generic signature and skips unresolved local types.
  Compare `variants` with `routes`. A matching type alone does NOT
  prove delivery. Routes separate production inputs from test inputs,
  flag possible rejections and mark incomplete inputs as `unresolved`.
  A transition describes an output. A route's `delivery` describes
  which inputs a handler may receive. On unresolved routes, `origins`
  can be incomplete. `delivery.blocked` lists the missing evidence and
  its location. A listed input may never occur.
  `families` counts handlers of an invoked interface.
  Their size and fallback lines measure scope, NOT savings.
- `pass_through_record` follows copied, renamed or reordered fields.
  It identifies the converters and types that lose their uses if
  consumers use the original fields. Keep validation unless the
  original values already pass it on every supported path.
- `repeated_workflow` finds ordered steps in functions, helpers and
  callbacks. A family needs a result passed between related calls or
  a common sequence of state updates across helpers. Calls with the
  same names alone are insufficient. A complete struct literal can
  form a family even when its callers do different work. Its calls
  must fill the same fields of the same named type in the same order.
- `specialize_layer` substitutes actual arguments through a helper and
  its forwarders. Inspect `callers` for fixed inputs, expressions that
  must still run and code that each caller keeps. Slopelint warns
  when the projected code has fewer decisions and fewer lines. If all
  callers take one path, a second declaration must also lose its use.

Each alternative starts from the original program. `impact` shows
additional changes after a helper or path loses its last use. `tests`
identifies relevant test code. A reference does NOT prove that an
assertion needs the behavior. Test lines do NOT count as savings.
Line estimates count each affected source line once per alternative
and charge for replacement code. A shared workflow can cost more
lines than it saves. Slopelint omits a net estimate for a new typed
boundary. Recheck after each change instead of adding estimates.

#### Reading a repeated workflow

1. Compare `steps` with `workflow.members`. Each member contributes one
   possible path. A callback registration does NOT prove execution.
2. Read `workflow.connections` to see which result supplies which
   argument or field. `sharedInputs` distinguishes reuse of a value
   from separate reads of one location. Preserve those reads.
   Each entry in `variations` lists values in member order.
   Check literal configuration, inputs, field presence, behavior and
   results separately. An omitted field may have a valid default.
3. Use `firstStep` and `lastStep` as inclusive, one-based positions
   in `steps`. The estimate keeps member 1 as the template. Compare
   `removed` with the calls, parameters, callbacks and returns in
   `workflow.additions`. Each addition costs one line. `overlappingLines`
   counts repeated lines also priced by another workflow. If no range
   is given, `limit` explains why there is no estimate. An early exit
   in one caller can prevent sharing a section that spans that exit.

The search follows up to two helper levels and 16 paths per function.
It limits each function to 128 basic blocks and each direct path to
64 steps and one loop iteration. For operations with more than 32
callers, the search uses matching data flow and can sample pairs.
It can miss matches. A warning does NOT prove equivalent behavior or
that a line can be deleted.

### Directives

```go
//slopelint:ignore behavior_clone -- separate protocol boundary
//slopelint:serial SetMutableBanner writes the package-level banner
//slopelint:ensures req != nil
```

- `ignore <rule> -- <reason>` skips one finding: put it on the line above the
  reported line (`#` in Python), or anywhere in the file for
  `oversized_owner_file`. Agents add it only after the user approves; code
  review judges the reason. Code review findings cannot be ignored.
  `stale_ignore` reports an ignore that no finding uses, on full `./...` scans
  from the module root, or the Git root without `go.mod`.
- `serial` goes in the doc comment of a test that cannot call `t.Parallel()`;
  code review judges the reason.
- `ensures` states a helper's guarantee for its callers:
  `<param>[.<field>...] ==|!= <nil|true|false|"string"|int>`.
- Go files of internal packages that only tests import need `test_support` in
  their name, such as `capture_test_support_linux.go`.

## Limits

- Reports only; no autofix.
- Without `go.mod`, slopelint lints the Git-tracked TypeScript and Python
  files. JavaScript (`.js`, `.mjs`) is not linted.
- Results cover the active `GOOS`, `GOARCH`, and build tags.
- Path analysis skips functions with `goto` and is conservative around unknown
  calls, loops, closures, and concurrency.

## Development

```bash
go test ./...
./scripts/format-code.sh
./scripts/check-code-health.sh  # also needs golangci-lint
```

For read-only scans of another repo, run
`git -C <repo> config slopelint.shareCache false` first so nothing is pushed
there.
