#!/usr/bin/env bash
# The static checks the CI runs, also runnable locally (needs only Go): the linters of
# .golangci.yaml (bugs, security, complexity) and the known vulnerabilities the code reaches.
#
#   ci/lint.sh          everything
#   ci/lint.sh vuln     only govulncheck
#   ci/lint.sh golangci only golangci-lint
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."

GOLANGCI=v2.15.0 # also in .pre-commit-config.yaml
GOVULNCHECK=v1.11.0

step() { printf '\n\033[1;32m==> %s\033[0m\n' "$*"; }

what=${1:-all}
case "$what" in all | golangci | vuln) ;; *) echo "usage: $0 [golangci|vuln]" >&2; exit 2 ;; esac

if [ "$what" != vuln ]; then
    step "golangci-lint $GOLANGCI"
    go run "github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$GOLANGCI" run ./...
fi
if [ "$what" != golangci ]; then
    step "govulncheck $GOVULNCHECK"
    go run "golang.org/x/vuln/cmd/govulncheck@$GOVULNCHECK" ./...
fi
