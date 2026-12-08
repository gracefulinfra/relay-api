#!/usr/bin/env bash
# Runs the S3 upload test (internal/platform/staffauth/media_s3_test.go) against the Compose dev stack's
# SeaweedFS: an interrupted, resumed upload whose checksum and immutable master key are verified.
#
#   scripts/test-upload-s3.sh [bytes]     default 16 MiB; `make test-upload-large` passes 2 GiB
#
# Needs only the S3 service of the dev stack (relay-infra: `make dev`, or
# `docker compose ... up -d --wait seaweedfs seaweedfs-buckets`). Docker is also needed for PostgreSQL.
set -euo pipefail
RELAY_HOME="${RELAY_HOME:-$HOME/.relay-local}"
env_file="$RELAY_HOME/dev/.env"
[ -f "$env_file" ] || { echo "$env_file not found: run \`make dev\` in relay-infra first" >&2; exit 1; }
# shellcheck disable=SC1090
set -a; source "$env_file"; set +a
endpoint="${RELAY_TEST_S3_ENDPOINT:-http://127.0.0.1:18333}"
nc -z "$(echo "$endpoint" | sed -E 's#^https?://([^:/]+).*#\1#')" "$(echo "$endpoint" | sed -E 's#^https?://[^:]+:([0-9]+).*#\1#')" 2>/dev/null \
  || { echo "no S3 at $endpoint: start the dev stack's SeaweedFS (relay-infra \`make dev\`)" >&2; exit 1; }
export RELAY_TEST_S3_ENDPOINT="$endpoint"
export RELAY_TEST_S3_BUCKET="${RELAY_TEST_S3_BUCKET:-relay-media}"
export RELAY_TEST_S3_ACCESS_KEY_ID="$S3_WORKFLOWS_ACCESS_KEY_ID"
export RELAY_TEST_S3_SECRET_ACCESS_KEY="$S3_WORKFLOWS_SECRET_ACCESS_KEY"
export RELAY_TEST_UPLOAD_BYTES="${1:-${RELAY_TEST_UPLOAD_BYTES:-16777216}}"
exec go test -tags s3test -count=1 -v -timeout 30m -run TestLargeUploadResumesOnS3 ./internal/platform/staffauth/
