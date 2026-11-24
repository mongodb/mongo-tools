#!/bin/bash

# Starts a MongoDB cluster with mongodb-runner for local development and prints the connection
# string that you should export as `TOOLS_TESTING_MONGOD`. Stop it with scripts/stop-test-cluster.sh.

set -o errexit
set -o nounset
set -o pipefail

SCRIPT_DIR=$(dirname "$0")
REPO_ROOT="$(cd "${SCRIPT_DIR:?}/.." && pwd)"

# In Evergreen, mise itself is under ${workdir}, which is what ci-env.sh puts on PATH.
if [ -n "${EVG_WORKDIR:-}" ]; then
    # shellcheck source=scripts/ci-env.sh
    source "${SCRIPT_DIR:?}/ci-env.sh"
fi

TOPOLOGY="${TOPOLOGY:-standalone}"
BIN_DIR="${BIN_DIR:-}"
CLUSTER_ID="${CLUSTER_ID:-tools-test}"
SHARDS="${SHARDS:-2}"
SECONDARIES="${SECONDARIES:-2}"
USE_TLS="${USE_TLS:-false}"
SKIP_AUTH="${SKIP_AUTH:-false}"
AWS_AUTH="${AWS_AUTH:-false}"
# The bootstrap user's credentials are not secrets, so they default to fixed values: CI
# expansion values cannot be inspected from the repo, and one carrying a stray character
# broke every authenticated cluster start - the runner saslpreps the password for
# SCRAM-SHA-256 and rejected it. Fixed defaults also make CI and local runs see
# byte-identical credentials.
AUTH_USERNAME="${AUTH_USERNAME:-harness}"
AUTH_PASSWORD="${AUTH_PASSWORD:-harnessPassword}"
EVG_EXPANSION_VAR="${EVG_EXPANSION_VAR:-}"

# AWS auth has no static user, but the runner authenticates as an admin to verify the server came up,
# so it needs one. Create a bootstrap SCRAM user; the AWS auth test ignores it and authenticates with
# its own MONGODB-AWS URI. AWS auth also requires an Enterprise server, so this path only runs in CI.
if [ "$AWS_AUTH" = "true" ]; then
    # aws_e2e_assume_role.js authenticates as this user to create the $external AWS user, and the
    # runner needs an admin user to verify the server came up, so use the credentials that script
    # expects. AWS auth also requires an Enterprise server, so this path only runs in CI.
    SKIP_AUTH=false
    AUTH_USERNAME=bob
    AUTH_PASSWORD=pwd123
fi
ADDITIONAL_ARGS="${ADDITIONAL_ARGS:-}"
EXTRA_MONGOD_ARGS=()

usage() {
    cat <<'EOF'
Starts a MongoDB cluster with mongodb-runner and prints the connection string that you should export
as `TOOLS_TESTING_MONGOD`.

The runner picks free ports randomly.

Usage:
  ./scripts/start-test-cluster.sh [options] [-- <extra mongod args>]

An option with a value can be written as either "--opt value" or "--opt=value".

Options:
  --topology standalone|replset|sharded   Cluster topology (default standalone)
  --bin-dir <dir>                         Directory with the mongod/mongos binaries to run (default
                                          ./bin, populated by scripts/download-mongod-and-shell.sh)
  --id <id>                               Cluster id, also used by stop (default tools-test)
  --shards <n>                            Number of shards for the sharded topology (default 2)
  --secondaries <n>                       Number of secondaries per replica set (default 2)
  --tls                                   Require TLS using the certificates under common/db/testdata
  --skip-auth                             Start the cluster without authentication; by default the
                                          script enables authentication and creates the bootstrap
                                          user (AUTH_USERNAME and AUTH_PASSWORD, which default
                                          to fixed values)
  --evg-expansion-var=<name>              Write an Evergreen expansions file setting name to the URI

Every option can also be set through the matching environment variable (TOPOLOGY, BIN_DIR,
CLUSTER_ID, SHARDS, SECONDARIES, USE_TLS, SKIP_AUTH, AUTH_USERNAME, AUTH_PASSWORD,
EVG_EXPANSION_VAR, ADDITIONAL_ARGS). CI uses the environment form for the options it varies
per task.

Stop the cluster with scripts/stop-test-cluster.sh.
EOF
}

while [ $# -gt 0 ]; do
    # Accept both "--opt value" and "--opt=value". Bash's built-in getopts only handles short
    # options, and GNU getopt (which does handle long options) is not available on macOS, so rewrite
    # the separated form to the --opt=value form the parser below expects.
    case "$1" in
    --topology | --bin-dir | --id | --shards | --secondaries | --evg-expansion-var)
        if [ $# -lt 2 ]; then
            echo "option $1 requires a value" >&2
            exit 1
        fi
        set -- "$1=$2" "${@:3}"
        ;;
    esac

    case "$1" in
    --topology=*) TOPOLOGY="${1#*=}" ;;
    --bin-dir=*) BIN_DIR="${1#*=}" ;;
    --id=*) CLUSTER_ID="${1#*=}" ;;
    --shards=*) SHARDS="${1#*=}" ;;
    --secondaries=*) SECONDARIES="${1#*=}" ;;
    --tls) USE_TLS=true ;;
    --skip-auth) SKIP_AUTH=true ;;
    --evg-expansion-var=*) EVG_EXPANSION_VAR="${1#*=}" ;;
    --)
        shift
        EXTRA_MONGOD_ARGS=("$@")
        break
        ;;
    --help | -h)
        usage
        exit 0
        ;;
    *)
        echo "unknown argument: $1" >&2
        usage >&2
        exit 1
        ;;
    esac
    shift
done

case "$TOPOLOGY" in
standalone | replset | sharded) ;;
*)
    echo "invalid topology '$TOPOLOGY'; expected standalone, replset, or sharded" >&2
    exit 1
    ;;
esac

# mongodb-runner rejects ids outside [A-Za-z0-9_-], but we build filesystem paths from the id before
# it gets that far, so validate it up front.
case "$CLUSTER_ID" in
*[!A-Za-z0-9_-]* | "")
    echo "invalid cluster id '$CLUSTER_ID'; use only letters, digits, underscores, and hyphens" >&2
    exit 1
    ;;
esac

# mongodb-runner and mongod are native binaries, so under Cygwin they cannot open the POSIX paths
# we use everywhere else. Translate just the arguments they see; bash keeps using the POSIX paths.
native_path() {
    if command -v cygpath >/dev/null 2>&1; then
        cygpath -w "$1"
    else
        printf '%s' "$1"
    fi
}

CA_FILE="${REPO_ROOT:?}/common/db/testdata/ca-ia.pem"
CERT_FILE="${REPO_ROOT:?}/common/db/testdata/test-server.pem"
CA_FILE_NATIVE="$(native_path "${CA_FILE:?}")"
CERT_FILE_NATIVE="$(native_path "${CERT_FILE:?}")"

# The runner never downloads the server itself; the binaries come from mongodb-downloader via
# scripts/download-mongod-and-shell.sh, which puts them in ./bin. `--bin-dir` exists to point at
# some other server build.
EXTENSION=
if [ -f "${REPO_ROOT:?}/bin/mongod.exe" ]; then
    EXTENSION=.exe
fi
if [ -z "$BIN_DIR" ] && [ -f "${REPO_ROOT:?}/bin/mongod${EXTENSION:-}" ]; then
    BIN_DIR="${REPO_ROOT:?}/bin"
fi
if [ -z "$BIN_DIR" ]; then
    echo "no mongod to run: pass --bin-dir, or download a server into ./bin with" >&2
    echo "MONGO_VERSION=<version> ./scripts/download-mongod-and-shell.sh" >&2
    exit 1
fi

RUNNER=(mise exec node npm:@mongodb-js/mongodb-runner -- mongodb-runner)

CLUSTER_DIR="${REPO_ROOT:?}/test-cluster/${CLUSTER_ID:?}"
LOG_DIR="${CLUSTER_DIR:?}/logs"
mkdir -p "${LOG_DIR:?}"

# The runner puts every server's dbpath under its tmpDir and deletes them again when it stops the
# cluster, so tmpDir is pinned inside the cluster directory: that is what makes the data files
# archivable from the post block (scripts/stop-test-cluster.sh) before the teardown erases them.
DATA_DIR="${CLUSTER_DIR:?}/data"

# The runner is silent until the cluster is ready, so without --debug a start that never completes
# (TOOLS-4494) leaves runner-start.log empty and the failure undiagnosable. Its debug output can
# share the file with the JSON result: parse-connection-string.py skips lines that do not parse as
# JSON objects.
RUNNER_ARGS=(
    start
    --json
    --debug
    "--topology=${TOPOLOGY:?}"
    "--id=${CLUSTER_ID:?}"
    "--logDir=$(native_path "${LOG_DIR:?}")"
    "--tmpDir=$(native_path "${DATA_DIR:?}")"
    "--binDir=$(native_path "${BIN_DIR:?}")"
)

if [ "$TOPOLOGY" = "sharded" ]; then
    RUNNER_ARGS+=("--shards=${SHARDS:?}")
fi

json_escape() {
    printf '%s' "$1" | sed 's/\\/\\\\/g; s/"/\\"/g'
}

# `internalClientOptions` and users are not CLI flags, so they have to go through `--config`. We
# pass the repo's own test certificates so that the runner's URI has the same TLS options the tests
# build from `TOOLS_TESTING_SSL`. Setting `tlsAddClientKey=false` stops the runner from replacing
# them with a generated cert. The server certificate is valid for 127.0.0.1, so we do not need
# tlsAllowInvalidCertificates; adding it would put an unsupported parameter in the URI, which the
# tools log as a warning.
CONFIG_ENTRIES=()
if [ "$USE_TLS" = "true" ]; then
    CONFIG_ENTRIES+=('"tlsAddClientKey": false')
    CONFIG_ENTRIES+=(
        "\"internalClientOptions\": {\"tls\": true, \"tlsCAFile\": \"$(json_escape "${CA_FILE_NATIVE:?}")\", \"tlsCertificateKeyFile\": \"$(json_escape "${CERT_FILE_NATIVE:?}")\"}"
    )
fi
if [ "$SKIP_AUTH" != "true" ]; then
    # Only the bootstrap user is created here: the runner creates users over an unauthenticated
    # connection, which the localhost exception permits for exactly one user. The backup and
    # restore users that the tools under test authenticate as, and any test's own scoped users,
    # are created by the tests as this user (common/testutil.EnsureBackupUser and
    # EnsureRestoreUser).
    #
    # The bootstrap user keeps the internal __system role, which bypasses authorization: the
    # harness has to write system collections (the timeseries fixtures restore
    # admin/system.views.bson and system.buckets.* data), which no assignable role - not even
    # root - permits. That is also why the tools under test get their own, lesser users rather
    # than sharing this one.
    CONFIG_ENTRIES+=(
        "\"users\": [{\"username\": \"$(json_escape "${AUTH_USERNAME:?}")\", \"password\": \"$(json_escape "${AUTH_PASSWORD:?}")\", \"roles\": [{\"role\": \"__system\", \"db\": \"admin\"}]}]"
    )
fi

# mongodb-runner gives every member but the first a priority of 0, which makes it passive: the
# server reports passives separately from hosts in isMaster, and a passive can never be elected
# primary. The tests want an ordinary replica set in which the electable nodes can be primary, so
# the membership is passed explicitly with the same priority on every electable member. This
# replaces the runner's --secondaries flag, which cannot set a priority.
if [ "$TOPOLOGY" = "replset" ]; then
    RS_MEMBERS=
    for ((member = 0; member <= SECONDARIES; member++)); do
        if [ -n "$RS_MEMBERS" ]; then
            RS_MEMBERS+=", "
        fi
        member_config='{"priority": 1}'
        # One secondary is tagged so that integration tests have a node a tagged read preference can
        # select. It is also made unelectable, so that it can never be the primary: a tagged node
        # that might be primary would leave a test unable to tell a tool honoring a read preference
        # from one reading the primary by default. The tag and the priority are both meaningless for
        # anything that does not name the tag in a read preference or care which member is
        # electable, so no other test is affected by them.
        if ((member == 1)); then
            member_config='{"priority": 0, "tags": {"use": "dumpTarget"}}'
        fi
        RS_MEMBERS+="${member_config}"
    done
    CONFIG_ENTRIES+=("\"rsMembers\": [${RS_MEMBERS}]")
fi

if [ "${#CONFIG_ENTRIES[@]}" -gt 0 ]; then
    CONFIG_FILE="${CLUSTER_DIR:?}/runner-config.json"
    CONFIG_JOINED=
    for entry in "${CONFIG_ENTRIES[@]}"; do
        if [ -n "$CONFIG_JOINED" ]; then
            CONFIG_JOINED+=","$'\n'
        fi
        CONFIG_JOINED+="$entry"
    done
    printf '{\n%s\n}\n' "$CONFIG_JOINED" >"${CONFIG_FILE:?}"
    RUNNER_ARGS+=(--config "$(native_path "${CONFIG_FILE:?}")")
fi

MONGOD_ARGS=("${EXTRA_MONGOD_ARGS[@]}")
# Test commands, and the fail points they gate, only exist on a server started with this. The
# integration tests use them to control replication (the write-concern tests stop oplog application
# on secondaries with rsSyncApplyStop), and mongod accepts repeated --setParameter, so this composes
# with the AWS auth one below.
MONGOD_ARGS+=(--setParameter "enableTestCommands=1")
if [ -n "$ADDITIONAL_ARGS" ]; then
    # shellcheck disable=SC2206 # ADDITIONAL_ARGS is intentionally word-split
    MONGOD_ARGS+=($ADDITIONAL_ARGS)
fi
if [ "$USE_TLS" = "true" ]; then
    MONGOD_ARGS+=(
        --tlsMode requireTLS
        --tlsCAFile "${CA_FILE_NATIVE:?}"
        --tlsCertificateKeyFile "${CERT_FILE_NATIVE:?}"
    )
fi
if [ "$SKIP_AUTH" != "true" ]; then
    case "$TOPOLOGY" in
    replset | sharded)
        # mongod refuses --auth on a replica set without intra-cluster auth, and mongos has no
        # --auth option at all, so multi-node topologies get their authentication from a keyfile
        # shared by every member (which implies --auth). The runner reads the keyfile back to
        # connect as the __system identity it provides, which is what lets it create the user.
        KEYFILE="${CLUSTER_DIR:?}/keyfile"
        # mongod accepts 6-1024 base64-ish characters; token_hex renders 48 hex ones. The
        # permissions matter: mongod rejects a keyfile readable by group or other on non-Windows
        # platforms. print's trailing newline must be suppressed: the runner reads the file's
        # exact bytes as the __system password and saslprep rejects a newline as a prohibited
        # character, while mongod itself strips keyfile whitespace.
        python3 -c 'import secrets; print(secrets.token_hex(24), end="")' >"${KEYFILE:?}"
        chmod 600 "${KEYFILE:?}"
        MONGOD_ARGS+=(--keyFile "$(native_path "${KEYFILE:?}")")
        ;;
    standalone)
        MONGOD_ARGS+=(--auth)
        ;;
    esac
fi
if [ "$AWS_AUTH" = "true" ]; then
    MONGOD_ARGS+=(--setParameter "authenticationMechanisms=MONGODB-AWS,SCRAM-SHA-256")
fi

if [ "${#MONGOD_ARGS[@]}" -gt 0 ]; then
    RUNNER_ARGS+=(--)
    RUNNER_ARGS+=("${MONGOD_ARGS[@]}")
fi

# The runner prints a single-line JSON object once the cluster is up, but on Windows it does not
# exit: the detached mongod keeps its Node event loop alive. Capturing stdout with `$(...)` would
# then wait forever for the pipe to close (and `tee /dev/stderr` is worse, as that path doesn't
# exist under Cygwin). So run the runner in the background with its output in a file and poll for
# the JSON line.
RUNNER_OUTPUT="${CLUSTER_DIR:?}/runner-start.log"
: >"${RUNNER_OUTPUT:?}"

# A start with this id may have run before and failed after saving cluster.json; drop it so the
# stop script cannot archive a stale file alongside this run's logs.
rm -f "${CLUSTER_DIR:?}/cluster.json"

"${RUNNER[@]}" "${RUNNER_ARGS[@]}" </dev/null >>"${RUNNER_OUTPUT:?}" 2>&1 &
RUNNER_PID=$!

# The runner writes its state file before printing the JSON, so once the JSON appears the cluster is
# registered and it's safe to stop waiting for the process. Diagnostics share the file, so wait for
# the JSON marker and then parse it once; the parse reports to stderr if it finds nothing.
for ((attempt = 0; attempt < 900; attempt++)); do
    if grep -q '"connectionString"' "${RUNNER_OUTPUT:?}" 2>/dev/null; then
        break
    fi
    if ! kill -0 "$RUNNER_PID" 2>/dev/null; then
        break
    fi
    sleep 1
done

# The parser saves the rest of the runner's result to cluster.json for post-mortems. Its serialized
# server entries map each member to its log file and dbPath: since mongodb-runner 8.5 the log files
# are named <binary>-<uuid>-<timestamp>.log after the server's _id in that data, so without this
# file the logs of a multi-member cluster cannot be told apart. The parser strips the
# connection-string fields and the runner has already redacted credentials from the serialized
# data, so the saved file is safe to archive, unlike runner-start.log and the runner config.
CONNECTION_STRING="$(python3 "$(native_path "${SCRIPT_DIR:?}/parse-connection-string.py")" "$(native_path "${CLUSTER_DIR:?}/cluster.json")" <"${RUNNER_OUTPUT:?}" || true)"

# Best-effort. The runner never stops the cluster on a signal, so this can't take the cluster down,
# and we don't `wait` because on Windows the kill may not land.
kill "$RUNNER_PID" 2>/dev/null || true

if [ -z "$CONNECTION_STRING" ]; then
    echo "the cluster did not start; check ${RUNNER_OUTPUT} and ${LOG_DIR}" >&2
    tail -n 50 "${RUNNER_OUTPUT:?}" >&2 || true
    exit 1
fi

# The exported connection string names the cluster, not a user: the runner embeds users[0]'s
# credentials in its own connection string, but the tests choose an identity per connection (the
# harness user for setup and assertions, the backup+restore user for the tools themselves). Strip
# the credentials so the URI can never contradict the identity a test selects. The @ that ends
# the credentials is only looked for in the authority component: an @ is legal in the path and
# query, where it must not trigger the strip.
CONNECTION_AUTHORITY="${CONNECTION_STRING#mongodb://}"
CONNECTION_AUTHORITY="${CONNECTION_AUTHORITY%%/*}"
if [[ $CONNECTION_AUTHORITY =~ .*@.* ]]; then
    CONNECTION_STRING="mongodb://${CONNECTION_STRING#mongodb://*@}"
fi

# The tools fall back to the operational database as the auth source when the URI does not name one,
# which fails authentication for a user created in admin, so make the source explicit.
if [ "$SKIP_AUTH" != "true" ]; then
    case "$CONNECTION_STRING" in
    *authSource=*) ;;
    *\?*) CONNECTION_STRING="${CONNECTION_STRING}&authSource=admin" ;;
    *) CONNECTION_STRING="${CONNECTION_STRING}?authSource=admin" ;;
    esac
fi

# The runner creates the user directly on the cluster's servers, so a mongos in front of them
# does not accept its credentials until the mongos's user cache refreshes; the first test
# connections through a mongos would fail authentication without this wait. Only sharded
# clusters have a mongos, so only they wait here. The probe blank-imports common/db for the
# init that lowers the vendored driver's supported wire-version floor to 4.2's - the same
# workaround the tools use - so it reaches 4.2 servers like they do. The probe also compiles
# the driver into the build cache, which the build step that follows in CI reuses; where it
# does not run, the build step just compiles that itself.
if [ "$SKIP_AUTH" != "true" ] && [ "$TOPOLOGY" = "sharded" ]; then
    if ! (cd "${REPO_ROOT:?}" &&
        TOOLS_TESTING_MONGOD="${CONNECTION_STRING:?}" \
            TOOLS_TESTING_AUTH_USERNAME="${AUTH_USERNAME:?}" \
            TOOLS_TESTING_AUTH_PASSWORD="${AUTH_PASSWORD:?}" \
            mise exec go -- go run ./internal/authprobe); then
        echo "the ${AUTH_USERNAME:?} user never became usable through ${CONNECTION_STRING:?}" >&2
        exit 1
    fi
fi

echo "${CONNECTION_STRING:?}" >"${CLUSTER_DIR:?}/connection-string"

# The CI "start test cluster" function runs expansions.update against this file so later commands
# see TOOLS_TESTING_MONGOD, and the "run make target" one reads the test credentials from it
# the same way.
if [ -n "$EVG_EXPANSION_VAR" ]; then
    {
        echo "${EVG_EXPANSION_VAR}: '${CONNECTION_STRING:?}'"
        if [ "$SKIP_AUTH" != "true" ]; then
            echo "TOOLS_TESTING_AUTH_USERNAME: '${AUTH_USERNAME:?}'"
            echo "TOOLS_TESTING_AUTH_PASSWORD: '${AUTH_PASSWORD:?}'"
        fi
    } >"${CLUSTER_DIR:?}/expansions.yml"
fi

echo
echo "export TOOLS_TESTING_MONGOD='${CONNECTION_STRING:?}'"
