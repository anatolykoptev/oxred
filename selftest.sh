#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Self-tests for oxred on throwaway fixture repos (Go, Python, TypeScript).
# Pins its own runners: pytest in a uv venv, vitest + typescript via npm, both
# cached under ${TMPDIR}/oxred-selftest. OXRED_PYTHON / OXRED_NODE_MODULES
# override them. A missing runner fails the suite; nothing is skipped.
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
cache="${TMPDIR:-/tmp}/oxred-selftest"
PYTEST_VERSION=9.2.0
PYTEST_COV_VERSION=7.1.0
VITEST_VERSION=5.1.2
# typescript 7 (native) has no stable JS compiler API yet; 6.0.3 is the latest
# with it. TestSelftestTypescriptVersionMatchesFallback keeps this equal to the
# fallback version oxred pins in typescript_fallback.go.
TYPESCRIPT_VERSION=6.0.3

mkdir -p "$cache"
if [[ -z "${OXRED_PYTHON:-}" ]]; then
  if [[ ! -x "$cache/venv/bin/python" ]] || ! "$cache/venv/bin/python" -m pytest --version 2>&1 | grep -q "$PYTEST_VERSION" || ! "$cache/venv/bin/python" -c "import pytest_cov" 2>/dev/null; then
    command -v uv >/dev/null || { echo "selftest: uv is required to build the pytest venv" >&2; exit 1; }
    uv venv --quiet --allow-existing "$cache/venv"
    uv pip install --quiet --python "$cache/venv/bin/python" "pytest==$PYTEST_VERSION" "pytest-cov==$PYTEST_COV_VERSION"
  fi
  export OXRED_PYTHON="$cache/venv/bin/python"
fi
if [[ -z "${OXRED_NODE_MODULES:-}" ]]; then
  js="$cache/js"
  if [[ ! -f "$js/node_modules/vitest/package.json" ]] || ! grep -q "\"version\": \"$VITEST_VERSION\"" "$js/node_modules/vitest/package.json" ||
     ! grep -q "\"version\": \"$VITEST_VERSION\"" "$js/node_modules/@vitest/coverage-v8/package.json" 2>/dev/null ||
     ! grep -q "\"version\": \"$TYPESCRIPT_VERSION\"" "$js/node_modules/typescript/package.json"; then
    mkdir -p "$js"
    (cd "$js" && printf '{"private":true}\n' > package.json &&
      npm install --silent --no-audit --no-fund "vitest@$VITEST_VERSION" "@vitest/coverage-v8@$VITEST_VERSION" "typescript@$TYPESCRIPT_VERSION")
  fi
  export OXRED_NODE_MODULES="$js/node_modules"
fi
cd "$here"
exec nice -n 10 go test -count=1 -timeout 30m "$@" .
