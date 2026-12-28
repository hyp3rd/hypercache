#!/usr/bin/env bash
# End-to-end decommission test against a running 5-node hypercache
# cluster. Validates that a node taken out for good:
#
#   1. answers the decommission call with 200 once it has handed its
#      keys over;
#   2. is held as "left" by every other node at once, with no dead
#      timeout to wait out and no death counted;
#   3. is no longer named to clients by any node, itself included;
#   4. refuses writes and reports not ready while it still runs;
#   5. leaves every key readable on the nodes that stay, before and
#      after its container is stopped.
#
# Run after `docker compose -f docker-compose.cluster.yml up -d` and
# `bash scripts/tests/wait-for-cluster.sh`. Run it last: the cluster has
# four nodes when it ends.

set -euo pipefail

readonly TOKEN="${HYPERCACHE_TOKEN:-dev-token}"
readonly COMPOSE_FILE="${COMPOSE_FILE:-docker-compose.cluster.yml}"
readonly LEAVE_NODE="${LEAVE_NODE:-hypercache-5}"
readonly LEAVE_ID="${LEAVE_ID:-node-5}"
readonly LEAVE_API_PORT="${LEAVE_API_PORT:-8085}"
readonly LEAVE_MGMT_PORT="${LEAVE_MGMT_PORT:-9085}"
readonly STAYING_API_PORTS="${STAYING_API_PORTS:-8081 8082 8083 8084}"
readonly STAYING_MGMT_PORTS="${STAYING_MGMT_PORTS:-9081 9082 9083 9084}"
readonly STAYING_COUNT="${STAYING_COUNT:-4}"
readonly KEY_COUNT="${KEY_COUNT:-200}"
readonly PREFIX="${PREFIX:-decommission}"

fail_count=0

log_fail() {
	if [[ -t 1 ]]; then
		printf '\033[31mFAIL\033[0m %s\n' "$1"
	else
		printf 'FAIL %s\n' "$1"
	fi

	fail_count=$((fail_count + 1))
}

log_ok() {
	if [[ -t 1 ]]; then
		printf '\033[32m OK \033[0m %s\n' "$1"
	else
		printf ' OK  %s\n' "$1"
	fi
}

# api_status prints the status of a request to a node's client API.
api_status() {
	local method="$1"
	local port="$2"
	local path="$3"

	curl -sS -o /dev/null -w '%{http_code}' \
		-H "Authorization: Bearer $TOKEN" \
		-X "$method" --data "value" \
		"http://localhost:${port}${path}" || echo "000"
}

# get_json prints the body of an authenticated GET.
get_json() {
	curl -sS -H "Authorization: Bearer $TOKEN" "http://localhost:$1$2" || echo ""
}

# verify_keys_visible asserts every seeded key reads back on a port.
verify_keys_visible() {
	local port="$1"
	local when="$2"

	local missing=0

	for i in $(seq 1 "$KEY_COUNT"); do
		status=$(curl -sS -o /dev/null -w '%{http_code}' \
			-H "Authorization: Bearer $TOKEN" \
			"http://localhost:$port/v1/cache/${PREFIX}-${i}" || echo "000")

		if [[ "$status" != "200" ]]; then
			missing=$((missing + 1))
		fi
	done

	if [[ "$missing" -gt 0 ]]; then
		log_fail "GET ${PREFIX}-* on :$port $when: ${missing}/${KEY_COUNT} keys missing"
		return 1
	fi

	log_ok "GET ${PREFIX}-* on :$port $when: all ${KEY_COUNT} keys visible"
	return 0
}

echo "=== Phase 1: seed ${KEY_COUNT} keys on :8081 ==="
seed_fails=0

for i in $(seq 1 "$KEY_COUNT"); do
	status=$(api_status PUT 8081 "/v1/cache/${PREFIX}-${i}")
	if [[ "$status" != "200" ]]; then
		seed_fails=$((seed_fails + 1))
	fi
done

if [[ "$seed_fails" -gt 0 ]]; then
	log_fail "seeding: ${seed_fails}/${KEY_COUNT} writes failed"
else
	log_ok "seeding: all ${KEY_COUNT} writes succeeded"
fi

echo ""
echo "=== Phase 2: decommission ${LEAVE_NODE} through its management port ==="
answer=$(curl -sS -w '\n%{http_code}' \
	-H "Authorization: Bearer $TOKEN" \
	-X POST "http://localhost:${LEAVE_MGMT_PORT}/cluster/decommission?timeout=60s" || echo $'\n000')
status="${answer##*$'\n'}"
body="${answer%$'\n'*}"

if [[ "$status" == "200" && "$body" == *'"decommissioned":true'* ]]; then
	log_ok "decommission answered 200: $body"
else
	log_fail "decommission answered $status: $body"
fi

# No sleep here on purpose: the members were told, they did not have to
# notice. Waiting would let the failure detector cover for a missing
# announcement.
echo ""
echo "=== Phase 3: every other node holds ${LEAVE_ID} as left, at once ==="
for port in $STAYING_MGMT_PORTS; do
	members=$(get_json "$port" /cluster/members)

	if [[ "$members" =~ \"ID\":\"${LEAVE_ID}\"[^}]*\"State\":\"left\" ]]; then
		log_ok "mgmt :$port holds ${LEAVE_ID} as left"
	else
		log_fail "mgmt :$port does not hold ${LEAVE_ID} as left: $members"
	fi

	metrics=$(get_json "$port" /dist/metrics)

	if [[ "$metrics" == *'"MembersDead":0'* && "$metrics" == *'"MembersLeft":1'* ]]; then
		log_ok "mgmt :$port counts no dead member and one that left"
	else
		log_fail "mgmt :$port member counts are off (want MembersDead 0, MembersLeft 1)"
	fi
done

echo ""
echo "=== Phase 4: no node names ${LEAVE_ID} to clients ==="
for port in $STAYING_API_PORTS $LEAVE_API_PORT; do
	topology=$(get_json "$port" /v1/cluster/topology)
	listed=$(grep -o '"id":"' <<<"$topology" | wc -l | tr -d ' ')

	if [[ "$listed" == "$STAYING_COUNT" && "$topology" != *"\"id\":\"${LEAVE_ID}\""* ]]; then
		log_ok "topology on :$port lists the ${STAYING_COUNT} nodes that stay"
	else
		log_fail "topology on :$port lists ${listed} members: $topology"
	fi
done

echo ""
echo "=== Phase 5: ${LEAVE_NODE} refuses writes and reports not ready ==="
status=$(api_status PUT "$LEAVE_API_PORT" "/v1/cache/${PREFIX}-late")
if [[ "$status" == "503" ]]; then
	log_ok "a write through :${LEAVE_API_PORT} is refused with 503"
else
	log_fail "a write through :${LEAVE_API_PORT} answered $status, want 503"
fi

status=$(curl -sS -o /dev/null -w '%{http_code}' "http://localhost:${LEAVE_API_PORT}/readyz" || echo "000")
if [[ "$status" == "503" ]]; then
	log_ok "/readyz on :${LEAVE_API_PORT} answers 503"
else
	log_fail "/readyz on :${LEAVE_API_PORT} answered $status, want 503"
fi

echo ""
echo "=== Phase 6: the nodes that stay serve every key ==="
for port in $STAYING_API_PORTS; do
	verify_keys_visible "$port" "after the decommission" || true
done

echo ""
echo "=== Phase 7: stop ${LEAVE_NODE}; nothing changes for the others ==="
docker compose -f "$COMPOSE_FILE" stop "$LEAVE_NODE" >/dev/null
log_ok "${LEAVE_NODE} stopped"

for port in $STAYING_API_PORTS; do
	verify_keys_visible "$port" "with ${LEAVE_NODE} stopped" || true
done

echo ""
if [[ "$fail_count" -gt 0 ]]; then
	if [[ -t 1 ]]; then
		printf '\033[31m=== %d assertion(s) failed ===\033[0m\n' "$fail_count"
	else
		printf '=== %d assertion(s) failed ===\n' "$fail_count"
	fi

	exit 1
fi

if [[ -t 1 ]]; then
	printf '\033[32m=== decommission test passed ===\033[0m\n'
else
	printf '=== decommission test passed ===\n'
fi
