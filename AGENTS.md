# MongoDB Tools — Agent Instructions

## Working Style

We prefer that AI agents start by planning their work, documenting their plan as a Markdown file,
and then iterating on that plan with the human operator. Don't just jump straight to coding in most
cases. For small, well-scoped tasks (e.g., a one or two file change), it's fine to skip the planning
step.

Plans should be broken up into multiple steps. For larger projects, the plan should consider how to
break the work up into multiple pull requests as well. We prefer PRs to be 200-400 lines. The
exception would be a large rename or refactoring (like a type change), where the PR is very large in
terms of lines but conceptually small.

When you create a plan, include this in the PR as a comment with an attachment. If the user creates
the PR themselves, remind them to include this.

## Requirements

**The most important thing for these tools is that they must not corrupt or lose user data.** This
is particularly important for `mongodump` and `mongorestore`. When we make changes to these tools,
we should ensure that data is preserved via a dump and restore round trip.

## Toolchain (`mise`)

All dev tools — **including `go` itself** — are managed by `mise`, so a bare `go` may not exist or
may be the wrong version. If you have `mise` shell integration, the commands in this file work
as-written. Otherwise prefix them:

```bash
mise exec go -- go run build.go test:unit
```

Always list the tools `mise exec` needs. Without that list it tries to install _every_ tool in
`mise.toml`, which fails on some CI platforms. See `CONTRIBUTING.md` for setup.

## Build

```bash
go run build.go build            # build all tools
go run build.go build pkgs=<pkg> # build a specific tool
```

Binaries are written to `./bin/`.

## Tests

Which tests run is selected with Go build tags, injected by the `test:*` targets. Every test file
that contains tests carries a tag, so a unit run does not compile the integration tests, and an
integration run does not compile the unit tests.

```bash
go run build.go test:unit                     # -tags unit; unit tests only (no mongod required)
go run build.go test:integration              # -tags integration; requires mongod on localhost:33333
go run build.go test:sharded-integration      # -tags sharded; requires mongos (sharded cluster)
go run build.go test:kerberos                 # -tags kerberos; requires Kerberos-enabled server
go run build.go test:awsauth                  # -tags awsauth; requires AWS auth setup
```

Optional flags for `test:integration` and `test:sharded-integration`: `-ssl=true`, `-auth=true`,
`-race=true`.

A test file that contains tests must start with a `//go:build` line naming its tags: `unit`,
`integration`, `sharded`, `kerberos`, or `awsauth` (`integration || sharded` for the integration
suites that run under both). Its filename must end with a suffix matching that tag: `_unit_test.go`,
`_integration_test.go`, `_sharded_test.go`, `_integration_sharded_test.go`, `_kerberos_test.go`, or
`_awsauth_test.go`. A shared helper file with no tag is named `_helpers_test.go`. Server
_configuration_ that cannot be inferred from the connection — TLS and auth — comes from env vars and
is checked with `testtype.SkipUnlessTestType`. Topology is detected from the server instead: use
`testutil.SkipIfSharded`, `testutil.SkipUnlessStandalone`, or `testutil.SkipUnlessReplicaSet`.
`sa:checkTestFiles` (part of lint) fails if a test file is missing its tag or its name does not
match its tag. Files under `common/json/` (copied from the standard library) and `integration/` are
exempt from the naming rule.

Integration tests default to connecting to `localhost:33333`. Override with
`TOOLS_TESTING_MONGOD=<uri>`.

Before running integration or sharded integration tests, start a server with `mongodb-runner`
through the scripts in `scripts/`. These servers are not started automatically by the test runner.

```bash
# The cluster starts with authentication enabled and creates the bootstrap user, whose
# credentials default to fixed values; the tests connect as it and create the tool users
# as it. Use --skip-auth to start the cluster without authentication instead.
./scripts/start-test-cluster.sh                    # standalone mongod
./scripts/start-test-cluster.sh --topology=replset # three-node replica set
./scripts/start-test-cluster.sh --topology=sharded # two-shard cluster with a mongos
```

The runner allocates free ports, so it prints a connection string instead of using a fixed
`localhost:33333`. Export it (the script prints the exact `export TOOLS_TESTING_MONGOD='...'` line)
before running the tests. An authenticated cluster needs its credentials for the test run as well:
`TOOLS_TESTING_AUTH_USERNAME` and `TOOLS_TESTING_AUTH_PASSWORD` (harness / harnessPassword, the
script's defaults), plus `-auth=true` on the `test:*` targets or `TOOLS_TESTING_AUTH=1` for a bare
`go test`. Stop the cluster with `./scripts/stop-test-cluster.sh`.

A test that writes directly to `local.oplog.rs` needs a **standalone** `mongod` — those writes are
rejected on a replica set member. Note that Evergreen's `integration-*-cluster` variants are replica
sets, so such a test can pass locally against a standalone and fail in CI.

## Static Analysis

Our static analysis tools are managed locally by `mise`. Always modify the `mise.toml` file to add
or update tools. But we _also_ manage these in CI via code in `buildscript`, so this must be updated
in sync with the `mise.toml` file.

```bash
go run build.go sa:lint              # runs precious (golangci-lint, gosec, goimports, golines)
go run build.go sa:modtidy           # go mod tidy
go run build.go sa:checkVendoredCode # checks for unexpected changes under vendor/
```

## Code Conventions

- Use `any` instead of `interface{}`.
- Avoid comments that describe _what_ code does; only comment on _why_ when the reason isn't
  obvious.
- Break large functions into smaller named functions rather than adding explanatory comments.
- Write test assertion messages that describe what is being tested.
- New tests should use `testify` (`github.com/stretchr/testify/require` and `assert`). Prefer
  `EqualValues` over casting an operand just to satisfy `Equal`.

## Linting

Run `go run build.go sa:lint` to check for lint errors. Ignore LSP diagnostics that are suppressed
by `.golangci.yml` — in particular, `bson.E struct literal uses unkeyed fields` is explicitly
allowed and should not be treated as an error.

## Architecture

Each tool lives in its own top-level directory with its CLI entry point under `<tool>/main/`, and
tests are co-located with the source. Shared connection and session management lives in
`common/db/`. CLI options are parsed via `common/options/` using `github.com/urfave/cli/v2`.

## Dependencies

**Never use `go get` to add or update a dependency, and never hand-edit anything under `vendor/`.**
Dependencies are vendored, and a dependency change must also update `go.{mod,sum}` and
`THIRD-PARTY-NOTICES`. `go get` updates none of those. Use:

```bash
go run build.go addDep -pkg=github.com/some/package@v1.2.3
go run build.go updateDep -pkg=github.com/some/package
```

See `CONTRIBUTING.md` for the full flow. There is no developer-maintained SBOM file — it's generated
and published automatically; see `RELEASE.md`.

## Git and Pull Requests

- **Commit messages are prefixed with the Jira ticket ID**, e.g.
  `TOOLS-4275 Remove pointless stdlib wrappers in util package`. Tickets live in the `TOOLS` Jira
  project. Ask the human for the ticket ID if you don't have one — don't invent one.
- Install the pre-commit hook once with `git-hooks/setup`. It runs `precious lint --staged` and will
  block a commit that fails lint.
- Tidy and lint before committing, so the hook doesn't fail on you:

```bash
mise exec github:houseabsolute/precious -- precious tidy -g
mise exec github:houseabsolute/precious -- precious lint -g
```

- Do not commit or push without the human's go-ahead. Default to staging the work and drafting a
  commit message for review.

## CI

CI runs on Evergreen (config: `common.yml`). Do not edit `common.yml` by hand for test topology
changes — consult the existing pattern for `integration-X.Y` and `integration-X.Y-sharded` task
variants.

## Minimal Change Principle

Make minimal, incremental changes. Do not refactor surrounding code when fixing a bug or adding a
feature. Do not add error handling for scenarios that cannot occur; instead, add a `panic` to handle
that case.

## Code in `common` is Used in Other Projects

The code in `common` is used by other projects at MongoDB. If you want to modify public APIs in that
package, double check with the human directing you before doing this.

## Trust These Instructions

These instructions are comprehensive and tested. Only perform additional exploration if:

- Information here is incomplete for your specific task
- Instructions are found to be incorrect or outdated
- You need details about internal implementation not covered here
