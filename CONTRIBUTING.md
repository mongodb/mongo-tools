# Contributing to the MongoDB Tools Project

Pull requests are always welcome, and the MongoDB engineering team appreciates any help the
community can give to make the MongoDB tools better.

For any particular improvement you want to make, you can begin a discussion on the
[MongoDB Developers Forum](https://groups.google.com/forum/?fromgroups#!forum/mongodb-dev). This is
the best place to discuss your proposed improvement (and its implementation) with the core
development team.

If you're interested in contributing, we have a list of some suggested tickets that are easy enough
to get started on
[here](https://jira.mongodb.org/issues/?jql=project%20%3D%20TOOLS%20AND%20labels%20%3D%20community%20and%20status%20%3D%20open)

## Dev Tools (mise)

We use [`mise`](https://mise.jdx.dev/) to manage dev tools (Go, linters, formatters, etc.), ensuring
every developer and CI run uses the same versions.

### Installing mise

To install mise, run this command:

```
MISE_VERSION=$( cat ./scripts/mise-version.txt ) sh etc/mise.run.sh
```

Then run:

```
# Trust the config in this repo
mise trust
# Install all dev tools (Go, linters, etc.)
mise install
```

After `mise install`, all tools (including `go`) are available directly in your shell when you're in
this repo's directory. See [the mise docs](https://mise.jdx.dev/) for details on shell integration.

### Adding a new tool

Run `mise use github:some-org/some-tool@1.2.3`. We use the `github` backend for tools that provide
binary releases. For Go tools without binary releases, use `go:some/package@vX.Y.Z`.

## Using Mise

You can integrate `mise` with your shell so that dev tools are automatically added to your `PATH`
when your working directory is in the mongo-tools repo. See [the `mise` docs](https://mise.jdx.dev/)
for more details on this.

If you _don't_ want to use that integration, you can instead use
`mise exec <list of tools> -- some-tool` to run the tools managed by `mise`, so something like
`mise exec go -- go version`. It's important to list the tools that `mise exec` needs. Without that
list, it will attempt to install _all_ the tools in our `mise.toml` when you run `mise exec`. This
is generally fine locally, but can cause problems in CI, where many of the tools we use cannot be
installed on some of the platforms we use.

### In CI

We do not set up the shell integration when installing `mise` in CI. That means that anything in CI
which needs to run Go or another dev tool should use `mise exec go -- go ...` or a similar
invocation.

### Writing Code that Runs Dev Tools

You may want to write code that uses these tools, either as a script for use in CI or some other
case.

All programmatic tool invocations should use `mise exec <tool>`. This will work in CI as well as
locally.

## Running DSC Clusters Locally

In order to run these locally, you need access to the private `10gen/mongodb-downloader` repo. This
is only available for MongoDB employees. The `downloader` config environment adds
`mongodb-downloader` to the tools that `mise install` resolves, and mise needs a GitHub token that
can read that repo. `github.credential_command` is ignored in project config for security reasons,
so set it in your global mise config (`~/.config/mise/config.toml`):

```toml
[settings]
github.credential_command = "gh auth token"
```

That command requires the [GitHub CLI](https://cli.github.com/) installed and authenticated.
Alternatively, export `GITHUB_TOKEN` before running mise (this is what CI does).

First, you must authenticate with aws using a profile that has access to the SLS image repo. You
also need to authenticate with a profile that can access the S3 bucket containing Server binaries
used by `mongodb-downloader`. This can be two different profiles or just one.

The DSC binaries are not downloaded for you; fetch them first (this needs a profile with access to
the S3 bucket holding the Server build):

```
MONGO_VERSION=9.1-dsc DISAGG=true ./scripts/download-mongod-and-shell.sh
```

Then start the cluster:

```
SLS_AWS_ECR_PROFILE=... ./scripts/start-dsc-cluster.sh
```

The `SLS_AWS_ECR_PROFILE` value should be the name of the authenticated profile which has access to
the ECR repo.

You can stop the cluster with:

```
./scripts/stop-dsc-cluster.sh
```

## Getting Started

1. Create a [MongoDB JIRA account](https://jira.mongodb.org/secure/Signup!default.jspa).
2. Create a [Github account](https://github.com/signup/free).
3. [Fork](https://help.github.com/articles/fork-a-repo/) the repository on Github at
   https://github.com/mongodb/mongo-tools.
4. Sign the [MongoDB Contributor Agreement](https://www.mongodb.com/legal/contributor-agreement).
   This will allow us to review and accept contributions.
5. For more details see http://www.mongodb.org/about/contributors/.
6. Submit a [pull request](https://help.github.com/articles/creating-a-pull-request/) against the
   project for review.

## Merge Queue

All merges go through the GitHub merge queue. The queue re-runs CI on the result of merging your
branch into `master`, which can catch breakage that isn't seen just by running CI on the PR.

This repo's branch protection rules require exactly one status check, `evergreen/merge-queue`, which
is the `merge-queue` build variant in `common.yml`. The only task in that variant is a no-op that
`depends_on` the tasks that gate a merge. It turns green as soon as those pass, so a PR can enter
the queue without waiting for every task the PR runs.

To change what gates a merge, edit that variant's `depends_on`. The queue gates on static analysis
and unit tests only, so the queue is fast. The full integration matrix still runs on pull requests,
but it does not run in merge queue versions at all, since Evergreen only schedules the gate task and
its dependencies there. A unit test in `evergreen` fails if a dependency of the `merge-queue`
variant is not also run for PRs, since the required check could then never pass. Note that the
opposite is not required. PRs can run tasks that are not required by the merge queue.

The `github_pr_aliases` config is generated because part of it is derived from each variant's task
list rather than written out by hand:

```bash
go run evergreen/generator/main.go
```

That prints the block to stdout. Replace the `github_pr_aliases` block in `common.yml` with its
output. A unit test in `evergreen` fails if the two ever drift apart.

## JIRA Tickets

1. File a JIRA ticket in the [TOOLS project](https://jira.mongodb.org/browse/TOOLS).
2. All commit messages to the MongoDB Tools repository must be prefaced with the relevant JIRA
   ticket number e.g. "TOOLS-XXX add support for xyz".

In filing JIRA tickets for bugs, please clearly describe the issue you are resolving, including the
platforms on which the issue is present and clear steps to reproduce.

For improvements or feature requests, be sure to explain the goal or use case, and the approach your
solution will take.

## Adding or Updating Dependencies

There's some "paperwork" that needs to be done for all dependency changes. To simplify this there
are several command you can run:

```
# Adds the latest version.
go run build.go addDep -pkg=github.com/some/package
# Adds the specified version.
go run build.go addDep -pkg=github.com/some/package@v1.2.3
# Updates to the latest version.
go run build.go updateDep -pkg=github.com/some/package
# Updates to the specified version.
go run build.go updateDep -pkg=github.com/some/package@v1.2.3
# Updates all dependencies to their latest versions.
go run build.go updateAllDeps
```

This will update our `go.{mod,sum}` files, vendor the dependency, and update the
`THIRD-PARTY-NOTICES` file.

Note that you _cannot_ just use `go get` to add or update dependencies, because it doesn't update
all of these other files that need to be updated when dependencies change.

## Testing

You will need a MongoDB server to run the integration tests locally. The cluster scripts run the
binaries in `./bin`, which `scripts/download-mongod-and-shell.sh` puts there via mongodb-downloader:

```
# one-time: download the server binaries into ./bin
$> MONGO_VERSION=8.0 ./scripts/download-mongod-and-shell.sh
# The cluster starts with authentication enabled and creates the bootstrap user, whose
# credentials default to fixed values; the tests connect as it, and it creates the users
# the tools under test run as. Use --skip-auth to start the cluster without
# authentication instead.
# standalone mongod (the default)
$> ./scripts/start-test-cluster.sh
# three-node replica set
$> ./scripts/start-test-cluster.sh --topology replset
# two-shard cluster with a mongos
$> ./scripts/start-test-cluster.sh --topology sharded
```

To run the cluster against some other server build — one you built yourself, or unpacked from an
Evergreen task — pass `--bin-dir <dir>` with a directory containing `mongod` (and `mongos`, for the
sharded topology) instead.

The runner will pick random free ports for the cluster and print out a connection string when it's
done. Setting that connection string in the `TOOLS_TESTING_MONGOD` env var will make the tests use
this cluster.

An authenticated cluster also needs its credentials when running the tests: export
`TOOLS_TESTING_AUTH_USERNAME` and `TOOLS_TESTING_AUTH_PASSWORD` (harness / harnessPassword, the
script's defaults), and pass `-auth=true` to the `test:*` targets, which enables the authenticated
test paths (a bare `go test` needs `TOOLS_TESTING_AUTH=1` set instead).

Stop the cluster with `./scripts/stop-test-cluster.sh`.

Each test file has a build tag, so a plain `go test` compiles no tests. The `test:*` targets in
`build.go` pass the right tag, so prefer them over invoking `go test` directly:

```
go run build.go test:unit                     # -tags unit; unit tests only
go run build.go test:integration              # -tags integration
go run build.go test:sharded-integration      # -tags sharded
go run build.go test:kerberos                 # -tags kerberos
go run build.go test:awsauth                  # -tags awsauth
```

A test file's name must end with a suffix matching its tag: `_unit_test.go`, `_integration_test.go`,
`_sharded_test.go`, `_integration_sharded_test.go`, `_kerberos_test.go`, or `_awsauth_test.go`. A
shared helper file with no tag is named `_helpers_test.go`. Files under `common/json/` (copied from
the Go standard library) and `integration/` are exempt. The `sa:checkTestFiles` check, run as part
of lint, enforces both the tag and the filename.

Example of how to run a specific integration test directly:

```
TOOLS_TESTING_MONGOD='mongodb://...' go test -tags integration -v ./... -run TestImportDocuments
```

### Writing Tests

In the past, we used
[`github.com/smartystreets/goconvey`](https://pkg.go.dev/github.com/smartystreets/goconvey/convey)
as a test harness. However, we are moving to using to
[`github.com/stretchr/testify`](https://pkg.go.dev/github.com/stretchr/testify) instead. If you are
working with existing tests, it's fine to keep using convey, but **never mix convey and testify in a
single top-level `TestX` func**. If you like, you can also rewrite the test func you're working on
to use `testify`. **All new test funcs should use `testify`.**

#### `require` Versus `assert`

Testify has two primary packages, `assert` and `require`. They provide exactly the same functions.
The only difference is that when a test uses `require` a failure aborts the execution of that test
function.

In general, we prefer to use `require` over `assert`, except in cases where we are sure that a test
failure does not make the following tests invalid. If you're not sure which to use, use `require`.

#### Use the `Assertions` Structs

When using `require` or `assert`, you can either use it via functions or by creating an `Assertions`
struct. The only difference is that the struct holds onto the `*testing.T` struct so you don't have
to pass it to ever assertion call you make:

```go
func TestSomething(t *testing.T) {
    require = require.New(t)
    val := callSomeFunc()
    // We don't pass `t` here:
    require.Equal(42, val, "callSomeFunc returns 42")
}
```

versus:

```go
func TestSomething(t *testing.T) {
    val := callSomeFunc()
    // We do pass `t` here:
    require.Equal(t, 42, val, "callSomeFunc returns 42")
}
```

We use the first style exclusively. The call to `require.New` should always be the first line of
code in any test function, whether that's a top-level `TestX` func or a helper function.

#### Always Check Errors with `require.NoError`

Use the `require.NoError` method to check errors:

```go
err := doSomethingFallible()
require.NoError(err, "doSomethingFallible did not return an error")
```

#### Always Include an Assertion Description

All test assertions should include a description as their final argument. The description should
describe what we expected to happen, not the failure. Here's an example:

```go
require := require.New(t)
val, err := callSomeFunc()
require.NoError(err, "callSomeFunc does not return an error")
require.Equal(42, val, "callSomeFunc returns 42")
```

#### Don't Use the Assertion Methods Ending in "f"

**For example, always use `Equal`, not `Equalf`.** In practice, the "f" variants work in the same
way as their counterparts, so we will just pick the "f"-less version for consistency.

#### Subtests

Use the `t.Run()` method to group tests into subtests. In particular, use this to avoid having very
long `TestX` funcs. For example:

```go
func TestX(t *testing.T) {
    doSomeSetup(t)
    t.Run("variation 1", testVariation1)
    t.Run("variation 2", testVariation2)
    t.Run("variation 3", testVariation3)
}

func testVariation1(t *testing.T) {
    require := require.New(t)
    // Check some assertions
}

func TestY(t *testing.T) {
    db := openDB(t)
    t.Run("variation 1", func (*testing.T) { testVariationWithDb1(t, db) })
    t.Run("variation 2", func (*testing.T) { testVariationWithDb2(t, db) })
    t.Run("variation 3", func (*testing.T) { testVariationWithDb3(t, db) })
}

func testVariationWithDb1(t *testing.T, db *mongo.Database) {
}

```

#### Temp Directories

Many tests need to write data to disk. Whenever possible, use a temp directory for this. You can use
the `testutil.MakeTempDir` function to make a temp directory. If the `TOOLS_TESTING_NO_CLEANUP` env
var is set to a non-empty value then the cleanup func returned by `testutil.MakeTempDir` won't
delete the directory, which is useful when investigating test failures.

#### Example

For an example of all of this, see the `TestRestoreClusteredIndex` func in
`mongorestore/mongorestore_integration_sharded_test.go`.

### Static Analysis with `gosec`

We use the `gosec` tool for static analysis of this codebase. You can run this as part of our
linting checks by running the following command:

`go run build.go sa:lint`

If `gosec` reports a vulnerability, you have two options:

1. Fix the issue so that `gosec` stops reporting it.
2. Mark the issue as a false positive using a `#nosec` comment.

If you mark it as a false positive, you _must_ include a justification with the comment:

```
// #nosec G1234 -- the text here explains why we consider this a false positive
```

The justification text will end up in [the SARIF report](https://sarifweb.azurewebsites.net/) we
generate as part of the release process.

**We do not merge PRs which contain unaddressed high- or critical-severity vulnerabilities.**

### Third-Party Dependency Vulnerability Handling

We use [Kondukto](http://kondukto.io/), a third-party SaaS tool, to scan for third-party dependency
vulnerabilities. Kondukto will create Jira tickets in the `VULN` project for any vulnerabilities it
finds. Our Jira instance is set up to then create a linked `TOOLS` ticket.

**We do not merge PRs which contain unaddressed vulnerabilities in third-party dependencies unless
there is no fixed version available. All vulnerabilities found in the `master` branch must be
resolved before a release.**

There are more details about how we handle vulnerabilities in [the release docs](RELEASE.md)

### Software Security Development Lifecycle (SSDLC) Notes

As part of MongoDB's SSDLC initiative, we've made a number of changes to our development practices.
Several of these have already been covered, notably our use of static analysis, the SBOM file, and
third-party vulnerability management.

### Glossary

#### SSDLC: Software Security Development Lifecycle

The practices that we are adopting, including producing an SBOM for all releases, doing various
types of vulnerability scanning, signing releases, and documentation of all these things.

#### SARIF: The Static Analysis Results Interchange Format

This is a file format that static analysis tools can output. See https://sarifweb.azurewebsites.net/
for more information.

#### SBOM: Software Bill of Materials

A machine-readable file containing information about dependencies, including things like the package
name, license, etc. This includes a recursive list of all third-party dependencies.

#### [Kondukto](http://kondukto.io/)

[Kondukto](http://kondukto.io/) is a third-party SaaS tool that MongoDB as a whole uses for managing
SBOMs and third-party vulneerability scanning for our projects. Kondukto is integrated with our Jira
instance so that it can do things like create tickets for vulnerabilities in a project’s
dependencies.

#### Static Analysis

A static analysis tool analyzes code without running it, looking for various issues. For this
particular project, we’re interested in tools that look for security vulnerabilities. For example,
the `gosec` tool attempts to detect when code creates files with insecure permission.

See the "Static Analysis with `gosec`" section above for more details on how to run this tool.

### SBOM and SARIF Files

There is no developer-maintained SBOM or SARIF report file in this repo. An SBOM (manifest of all
our dependencies, including transitive ones, with names/versions/licenses) and a SARIF report
(gosec's static-analysis findings, in a standard interchange format) are both generated only when
actually needed, not checked in continuously, and not something you need to update when adding or
changing code or dependencies. `gosec` itself still runs on every PR as part of normal linting (see
"Static Analysis with `gosec`" above) — only the SARIF _export_ is generated on demand, not gosec's
actual enforcement.

A snapshot of both is kept in the `ssdlc` directory for each release, named after the release's tag
(for example `ssdlc/100.9.5.bom.json` and `ssdlc/100.9.5.sarif.json`). See our
[release documentation](./RELEASE.md) for how these are produced.

Vulnerability and license data reaches the Vulnerability Management Platform automatically: an
Evergreen task uploads a freshly-generated SBOM on every mainline commit that touches a
dependency-relevant file, and again on every release tag. There's no manual upload step, and no
committed file for that automation to read from — it generates the SBOM itself each time.

### Papertrail Integration

All releases are recorded using a MongoDB-internal application called Papertrail. This records
various pieces of information about releases, including the date and time of the release, who
triggered the release (by pushing to Evergreen), and a checksum of each release file.

This is done automatically as part of the release.

### Release Artifact Signing

All releases are signed automatically as part of the release process.
