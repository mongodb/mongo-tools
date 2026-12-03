#!/bin/bash

set -o errexit
set -o pipefail
set -o verbose

SCRIPT_DIR=$(dirname "$0")
# shellcheck source=scripts/ci-env.sh
. "$SCRIPT_DIR/ci-env.sh"

# The command assumes the Evergreen role, creates the $external user on the cluster the runner
# started, and writes the MONGODB-AWS URI the awsauth tests connect with. The cluster's address
# and its bootstrap user's credentials reach it through the environment.
: "${TOOLS_TESTING_MONGOD:?}"

$GO_EXEC_PREFIX go run ./internal/awsauth
