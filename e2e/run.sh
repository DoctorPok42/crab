#!/usr/bin/env bash
# End-to-end tests: runs the real crab binary against a throwaway CrabS3 (compose.yml).
# Uses Kiri when it is installed, Docker otherwise (CI). KEEP=1 leaves the stack up afterwards.
# CRABS3_IMAGE picks the CrabS3 image to test (default: doctorpok/crabs3:latest); a local build
# also needs CRABS3_PLATFORM (e.g. linux/arm64) and CRAB_E2E_PULL=0.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)

engine=${CRAB_E2E_ENGINE:-$(command -v kiri >/dev/null && echo kiri || echo docker)}
compose() { "$engine" compose -f "$here/compose.yml" "$@"; } # works from any folder, cleanup included
url=http://localhost:3300 # not 3000: that is where CrabS3 runs in development

cleanup() {
  status=$?
  if [[ "$status" -ne 0 ]]; then compose logs web --tail 60 || true; fi
  if [[ "${KEEP:-}" != 1 ]]; then compose down -v --remove-orphans >/dev/null 2>&1 || true; fi
  exit "$status"
}
trap cleanup EXIT

echo "› starting CrabS3 with $engine"
[[ "${CRAB_E2E_PULL:-1}" = 0 ]] || compose pull -q web
compose down -v --remove-orphans >/dev/null 2>&1 || true # a stack left by KEEP=1 would hold the old seed
compose up -d
for _ in $(seq 120); do curl -sf "$url/api/health" >/dev/null && break; sleep 1; done
curl -sf "$url/api/health" >/dev/null || { echo "CrabS3 did not start"; exit 1; }

echo "› migrating and seeding"
compose exec -T web npx prisma migrate deploy >/dev/null
# One admin user with two tokens: ADMIN to change settings below, WRITE for crab, as a real user would have.
compose exec -T db psql -v ON_ERROR_STOP=1 -q -U crab crabs3 <<'SQL'
INSERT INTO users (name, email, "passwordHash", "isAdmin") VALUES ('e2e', 'e2e@crab.test', 'no-login', true);
INSERT INTO user_access_tokens (name, token, scopes, expires_at, user_id) VALUES
  ('e2e admin', 'e2e-admin-token', '{ADMIN}', now() + interval '1 day', 1),
  ('e2e write', 'e2e-write-token', '{WRITE}', now() + interval '1 day', 1);
SQL
# No ClamAV in this stack: unscanned files could not be downloaded.
curl -sf -X PATCH "$url/api/admin/settings" -H 'Authorization: Bearer e2e-admin-token' \
  -H 'Content-Type: application/json' -d '{"key":"security_clamav_enabled","value":false}' >/dev/null

echo "› running the tests"
cd "$here/.."
CRAB_E2E_URL=$url CRAB_E2E_TOKEN=e2e-write-token go test -tags e2e -count=1 -v ./e2e/
