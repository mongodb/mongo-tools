#!/usr/bin/env bash

set -o errexit
set -o nounset
set -o pipefail

cd "$(dirname "$0")/.."

# Each released binary is built from a <tool>/main package. Scanning only those packages limits
# govulncheck to code that is compiled into a released binary, which excludes the build tooling,
# the tests, and other non-tool packages such as mongodump_passthrough.
pkgs=()
for main in */main; do
    pkgs+=("./$main")
done

mise exec go:golang.org/x/vuln/cmd/govulncheck -- govulncheck -show verbose -tags failpoints,gssapi,sasl,ssl "${pkgs[@]}"
