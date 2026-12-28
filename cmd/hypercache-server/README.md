# hypercache-server

Production binary that runs a single HyperCache node configured for
the distributed in-memory backend (DistMemory). One process per node;
multiple processes form a cluster via the dist HTTP transport.

## Listeners

The binary exposes three independent HTTP listeners on every node:

| Listener | Default | Purpose |
|---|---|---|
| Client API | `:8080` | Apps `PUT`/`GET`/`DELETE` keys here |
| Management | `:8081` | Admin + observability (`/health`, `/stats`, `/config`, `/dist/metrics`, `/cluster/*`) |
| Dist | `:7946` | Peer-to-peer replication, anti-entropy, heartbeat |

Override any of them via `HYPERCACHE_API_ADDR`, `HYPERCACHE_MGMT_ADDR`,
`HYPERCACHE_DIST_ADDR` (each a `host:port` or `:port` string). A value
that is not `host:port` is refused at startup, and so is an address
that cannot be bound: the node does not come up without one of its
listeners.

## Configuration

All configuration is via environment variables — 12-factor style, so
the same binary runs unchanged in Docker, k8s, and bare-metal.

### Cluster + transport

| Variable | Default | Description |
|---|---|---|
| `HYPERCACHE_NODE_ID` | `<hostname>` | Stable identifier for this node within the cluster |
| `HYPERCACHE_API_ADDR` | `:8080` | Bind address for the client REST API |
| `HYPERCACHE_MGMT_ADDR` | `:8081` | Bind address for the management HTTP server |
| `HYPERCACHE_DIST_ADDR` | `:7946` | Listen address of the peer port |
| `HYPERCACHE_DIST_ADVERTISE` | _(derived)_ | Address peers use to reach this node. Defaults to `HYPERCACHE_DIST_ADDR`, with the hostname filled in when that address has no host |
| `HYPERCACHE_API_ADVERTISE` | _(derived)_ | Base URL clients use to reach this node's API, announced to the cluster and served by `/v1/cluster/topology`. Defaults to the advertised peer host on the API port |
| `HYPERCACHE_SEEDS` | _(empty)_ | Comma-separated nodes to find the cluster through: `id@host:port` or `host:port` (see [Seeds](#seeds)) |
| `HYPERCACHE_REPLICATION` | `3` | Replicas per key |
| `HYPERCACHE_READ_CONSISTENCY` | `one` | Owners that must answer a read: `one`, `quorum` or `all`. `one` is answered by the node itself when it owns the key |
| `HYPERCACHE_WRITE_CONSISTENCY` | `quorum` | Owners that must acknowledge a write or delete: `one`, `quorum` or `all` |
| `HYPERCACHE_MIN_CLUSTER_SIZE` | `0` | Members the node must see, itself included, to serve cache data. Below that it answers the data routes and `/readyz` with 503 (see [Network partitions](#network-partitions)). `0` turns the check off |
| `HYPERCACHE_CAPACITY` | `100000` | Items this node holds at most, primaries and replicas together; `0` removes the bound. A node over it evicts least recently used items |
| `HYPERCACHE_SYNC_INTERVAL` | `30s` | How often the node reconciles the keys it shares with each peer; `0` disables |
| `HYPERCACHE_SHUTDOWN_GRACE` | `0s` | How long the node keeps serving after it starts draining |
| `HYPERCACHE_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, or `error` |
| `HYPERCACHE_HEARTBEAT` | `1s` | Heartbeat probe interval |
| `HYPERCACHE_INDIRECT_PROBE_K` | `2` | SWIM indirect-probe relay count (0 disables) |
| `HYPERCACHE_HINT_TTL` | `30s` | How long failed forwards stay queued for retry |
| `HYPERCACHE_HINT_REPLAY` | `200ms` | Hint replay loop tick |
| `HYPERCACHE_REBALANCE_INTERVAL` | `250ms` | Ownership-rebalance scan interval |

### Seeds

`HYPERCACHE_SEEDS` tells a node where to find the cluster. Each entry is
`id@host:port` or a bare `host:port`:

- `id@host:port` names the node expected at the address. It is placed
  on the hash ring from the start, so a cluster whose seed lists name
  every node has a complete ring from its first request.
- `host:port` only says where to look; the node listening there is
  asked who it is.

Seeds are contacted when the node starts and again, with a growing
delay, whenever the node is not in touch with them. A seed that starts
later is found, and a node cut off from the cluster finds it again.

### Peer port security

The peer port carries every read, write and membership change between
nodes. Whoever can reach it unauthenticated can read and rewrite the
whole cache and add members to the cluster.

| Variable | Default | Description |
|---|---|---|
| `HYPERCACHE_DIST_TOKEN` | `HYPERCACHE_AUTH_TOKEN` | Bearer every node presents to its peers. Set the same value on every node |
| `HYPERCACHE_DIST_TLS_CERT` | _(empty)_ | PEM cert for the peer listener. Cert and key together enable TLS |
| `HYPERCACHE_DIST_TLS_KEY` | _(empty)_ | PEM key |
| `HYPERCACHE_DIST_TLS_CA` | _(empty)_ | PEM CA bundle. When set, peers must present a certificate signed by it, and the peers this node dials are verified against it (mutual TLS) |
| `HYPERCACHE_DIST_ALLOW_INSECURE` | `false` | Start with an unauthenticated peer port even though client auth is configured |

A node started with no auth settings at all keeps an open peer port,
with a warning, like its open client API. A node whose client API is
protected by `HYPERCACHE_AUTH_CONFIG` or OIDC refuses to start unless
the peer port has a token or mutual TLS, or
`HYPERCACHE_DIST_ALLOW_INSECURE=true` states that the port is protected
by other means (a private network, a service mesh).

### TLS / mTLS (client API)

| Variable | Default | Description |
|---|---|---|
| `HYPERCACHE_API_TLS_CERT` | _(empty)_ | PEM cert for the client API listener. Both cert + key must be set to enable HTTPS. |
| `HYPERCACHE_API_TLS_KEY` | _(empty)_ | PEM key. |
| `HYPERCACHE_API_TLS_CLIENT_CA` | _(empty)_ | PEM CA bundle. When set, the listener verifies client certs (mTLS); the peer CN surfaces as the resolved identity. |
| `HYPERCACHE_API_TLS_CLIENT_AUTH` | `require` | What the listener does with client certs once the CA is set. `require`: every caller must present one, so only certificate holders reach the API. `optional`: a certificate is verified when presented, and callers without one get through the handshake to authenticate with a token, a password or OIDC. |

### Auth — bearer / scopes / OIDC

The cache supports three authentication shapes layered through
`pkg/httpauth.Policy`'s resolve chain — bearer match → mTLS peer cert →
`ServerVerify` hook (OIDC). The first match wins; on no match the
listener returns 401.

| Variable | Default | Description |
|---|---|---|
| `HYPERCACHE_AUTH_TOKEN` | _(empty)_ | Single shared bearer for the client API, and the peer token unless `HYPERCACHE_DIST_TOKEN` is set. When `HYPERCACHE_AUTH_CONFIG` is also set, the policy file governs the client API and this token is used for peers only. |
| `HYPERCACHE_AUTH_CONFIG` | _(empty)_ | Path to a YAML file with the policy: tokens, users (HTTP Basic, bcrypt hashes), certificate identities, each with its scopes (`read`, `write`, `admin`). Fail-closed on a missing or malformed file (no silent fallback to open mode). |
| `HYPERCACHE_OIDC_ISSUER` | _(empty)_ | OIDC IdP issuer URL. The verifier discovers JWKS via `<issuer>/.well-known/openid-configuration`. Pairs with `HYPERCACHE_OIDC_AUDIENCE` — both required when enabled. |
| `HYPERCACHE_OIDC_AUDIENCE` | _(empty)_ | Expected `aud` claim on incoming JWTs. Must match the IdP-registered client_id. |
| `HYPERCACHE_OIDC_IDENTITY_CLAIM` | `sub` | Claim mapped to the resolved identity. Common alternatives: `email`, `preferred_username`. |
| `HYPERCACHE_OIDC_SCOPE_CLAIM` | `scope` | Claim mapped to scopes. Standard OAuth2 is a space-separated string at `scope`; custom IdPs may expose an array claim like `cache_scopes`. Unknown scope values are dropped silently — only the three canonical scopes (`read` / `write` / `admin`) survive. |

When `HYPERCACHE_OIDC_ISSUER` is set, the binary attaches an OIDC
verifier to the listener's `ServerVerify` hook. JWTs that don't match
the static-bearer table fall through to the verifier; the resolved
identity + scopes drive every per-route policy gate (see
[docs/operations.md](../../docs/operations.md) for the full per-route
matrix).

The verifier's dealings with the provider are bounded: a request to it
times out after 10 s, its key set is fetched at most every 30 s — a key
the provider starts signing with sooner than that after the last fetch
is unknown for that long — and a token that verified is honoured until
it expires, for a minute at most, before its signature is checked
again. That minute is also how long a key the provider withdraws keeps
being honoured.

What the policy file is checked for when the node starts, and what the
listener then does:

- **Ambiguous entries are refused.** One token under two identities,
  one username or certificate name listed twice, a token containing
  whitespace: the node does not start. Two tokens under one `id` are
  fine; that is how a token is rotated.
- **Anonymous access says what it grants.** `allow_anonymous: true`
  serves callers that present no credential as the identity
  `anonymous`. Next to credentials it needs `anonymous_scopes`, for
  example `[read]` for a cache anyone may read and only token holders
  may write; without it the node does not start, because the anonymous
  identity would otherwise hold every scope the credentials guard.
- **A wrong credential is a 401,** never an anonymous request. A 401
  carries `WWW-Authenticate` naming the schemes the policy accepts.
- **A Basic password is hashed once per caller.** bcrypt costs tens of
  milliseconds of CPU; after a password has been verified, later
  requests presenting it are recognized without it. Wrong passwords
  always pay the full cost, on at most half of the processors.

Per-cluster IdP federation is **not supported** — one IdP across all
clusters by design. Operators with multiple IdPs need one HyperCache
deployment per IdP. (Per-cluster federation is a documented v2
follow-up — see the monitor's CHANGELOG.)

## Client API

Auth applies whenever any of `HYPERCACHE_AUTH_TOKEN`,
`HYPERCACHE_AUTH_CONFIG`, or `HYPERCACHE_OIDC_ISSUER` is set; with none
of them set the API is open. Add an `Authorization: Bearer TOKEN`
header to every request — the bearer can be a static token entry, an
operator-issued multi-token entry, or an IdP-issued JWT, and the
listener picks the right resolver via the `pkg/httpauth.Policy` chain.

`GET /v1/me` returns the resolved identity and granted scopes for the
presented bearer — useful for cluster pickers and login probes:

```sh
curl -H 'Authorization: Bearer dev-token' \
     'http://localhost:8080/v1/me'
# { "id": "ops-rw", "scopes": ["read", "write"] }
```

```sh
# Set a key (raw bytes, optional ttl).
curl -H 'Authorization: Bearer dev-token' \
     -X PUT --data 'hello' \
     'http://localhost:8080/v1/cache/greeting?ttl=5m'

# Fetch it back.
curl -H 'Authorization: Bearer dev-token' \
     'http://localhost:8080/v1/cache/greeting'

# Delete it.
curl -H 'Authorization: Bearer dev-token' \
     -X DELETE \
     'http://localhost:8080/v1/cache/greeting'

# Liveness probe (no auth).
curl 'http://localhost:8080/healthz'

# Readiness probe (no auth): 503 while the node is still pulling its
# data after a start, and once it drains.
curl 'http://localhost:8080/readyz'

# Cluster members, their client API URLs and the ring parameters.
curl -H 'Authorization: Bearer dev-token' \
     'http://localhost:8080/v1/cluster/topology'
```

Bodies are treated as opaque bytes; `Content-Type` round-trips as
`application/octet-stream`. Strings round-trip cleanly; structured
values are JSON-encoded on response.

Keys are opaque too. On the single-key routes a key is one
percent-encoded path segment (`/v1/cache/a%2Fb` is the key `a/b`), and
it names the same key a batch request does. Three keys have no
single-key route and go through the batch routes: `keys`, which is the
name of the listing route — a `PUT` or `DELETE` of it is refused with
400 rather than storing a value its `GET` could not return — and `.`
and `..`, which HTTP resolves as path segments. A key is at most 1024
bytes; a longer one is refused with 400.

Every 4xx and 5xx answer is JSON with an `error` message and a stable
`code`: `BAD_REQUEST`, `UNAUTHORIZED`, `FORBIDDEN`, `NOT_FOUND` (the
key is not in the cache), `NO_ROUTE` (the path or method is not part of
the API), `DRAINING`, `QUORUM_FAILED`, `CLUSTER_TOO_SMALL`, `INTERNAL`.

A write or a delete that fewer owners acknowledged than the write
consistency level asks for is answered 503 with `QUORUM_FAILED`. The
node is working and the cluster is short of reachable owners for the
key, so this is not an `INTERNAL` error. The write is not undone: it
stays on the owners that took it and reaches the others when they
return. Sending it again is safe.

### Metadata inspection

`HEAD` returns the value's metadata in `X-Cache-*` response headers
(no body — fast existence + TTL check):

```sh
curl -I -H 'Authorization: Bearer dev-token' \
     'http://localhost:8080/v1/cache/greeting'
# X-Cache-Version: 1
# X-Cache-Origin: node-1
# X-Cache-Last-Updated: 2026-05-06T10:00:00Z
# X-Cache-Ttl-Ms: 28412
# X-Cache-Expires-At: 2026-05-06T10:30:00Z
# X-Cache-Owners: node-1,node-2,node-3
# X-Cache-Node: node-1
```

`GET` with `Accept: application/json` returns the same metadata as
a JSON envelope (value is base64 for binary fidelity):

```sh
curl -H 'Authorization: Bearer dev-token' \
     -H 'Accept: application/json' \
     'http://localhost:8080/v1/cache/greeting'
# {
#   "key": "greeting",
#   "value": "d29ybGQ=",
#   "value_encoding": "base64",
#   "ttl_ms": 28412,
#   "expires_at": "2026-05-06T10:30:00Z",
#   "version": 1,
#   "origin": "node-1",
#   "last_updated": "2026-05-06T10:00:00Z",
#   "node": "node-1",
#   "owners": ["node-1", "node-2", "node-3"]
# }
```

### Batch operations

Three endpoints over `POST /v1/cache/batch/{get,put,delete}`. Each
returns a `results` array with one entry per requested item, in the
order of the request; per-item errors are surfaced without failing the
whole batch.

A batch holds at most 10,000 items; a larger one is refused with 400.
The node works on up to 16 items of a batch at once. A batch that
writes one key more than once is applied in order, so the key ends with
the value listed last. A batch has 30 seconds: an item not reached by
then is reported as failed and is not attempted.

```sh
# Batch put — mixed UTF-8 strings and base64-encoded byte payloads.
curl -H 'Authorization: Bearer dev-token' \
     -X POST -H 'Content-Type: application/json' \
     --data '{
       "items": [
         {"key": "greet-en", "value": "hello", "ttl_ms": 60000},
         {"key": "greet-bin", "value": "d29ybGQ=", "value_encoding": "base64"}
       ]
     }' \
     'http://localhost:8080/v1/cache/batch/put'

# Batch get — fetches many keys in one round-trip; results carry
# the same envelope shape as the single-key Accept:json GET.
curl -H 'Authorization: Bearer dev-token' \
     -X POST -H 'Content-Type: application/json' \
     --data '{"keys": ["greet-en", "greet-bin", "missing"]}' \
     'http://localhost:8080/v1/cache/batch/get'

# Batch delete.
curl -H 'Authorization: Bearer dev-token' \
     -X POST -H 'Content-Type: application/json' \
     --data '{"keys": ["greet-en", "greet-bin"]}' \
     'http://localhost:8080/v1/cache/batch/delete'
```

Default `value_encoding` for batch-put items is the literal UTF-8
string. Pass `"value_encoding": "base64"` for binary payloads.

## Graceful shutdown

On `SIGTERM` / `SIGINT` the binary runs:

1. Drain: `/readyz` returns 503 and writes are refused with HTTP 503
   and code `DRAINING`, single or batched. Reads still work.
1. Keep serving for `HYPERCACHE_SHUTDOWN_GRACE`, so load balancers
   watching `/readyz` stop sending traffic first. A second signal
   skips the rest of the grace.
1. Shut down the client API listener (in-flight requests get up to
   30 s to finish).
1. Stop the cache, which also stops the management and peer listeners
   and waits for the node's background work to end.

Drain → Stop is one-way; restart the process to clear it.

## Restarting a node

A node that starts with peers pulls the data it shares with them
before `/readyz` answers 200. An orchestrator that waits for readiness
between restarts (a StatefulSet rolling update does) therefore keeps
the cache's content through a rolling restart, provided
`HYPERCACHE_REPLICATION` is 2 or more.

## Taking a node out for good

Stopping a node and decommissioning it are different things. A stopped
node keeps its place: its peers wait out the failure detector, then
re-create its copies from the replicas that remain, and whatever only
that node held is gone. That is right for a restart, where the node
comes back. To remove a node for good, for instance before scaling the
cluster down, decommission it first:

```sh
curl -X POST 'http://<node>:8081/cluster/decommission?timeout=5m'
# {"decommissioned":true,"members":4,"informed":4,"handed_over":18231}
```

The node stops accepting writes, tells every member it is leaving, and
hands each key it holds to the key's new owners. The members take it
off their rings at once, with no wait for the failure detector and no
death counted. The call answers when the hand-over is complete; then
stop the node, and take it out of the other nodes' `HYPERCACHE_SEEDS`.

| Status | Meaning |
|---|---|
| 200 | The node has left and holds nothing that was not delivered. Stop it. |
| 409 | It is the only node: there is nobody to hand the data to. Nothing changed. |
| 503 | The time ran out with keys still to deliver. The node has left the cluster and keeps those keys; call again to finish. |

`timeout` is optional (default 5 minutes, at most one hour). A caller
that disconnects does not interrupt the hand-over, and calling again
waits for the one in progress. When auth is configured the call needs
a credential with the `admin` scope, like the other control routes of
the management port.

A decommissioned node that keeps running stays out. It still answers
reads and `/v1/cluster/topology`, where no node lists it any more, so a
client that only knew its address finds the others through it. A node
started again under the same ID rejoins the cluster.

Remove one node at a time and wait for each call to answer. With a
replication factor of 1 the hand-over is the only copy of the node's
keys; with more, the remaining owners also re-create them, and the
hand-over covers the writes only this node had received.

## Network partitions

A node cut off from its peers declares them dead after the dead
timeout (six heartbeats), takes them off its ring and carries on with
the members it still sees. Consistency levels are counted over that
ring. Left at that, both sides of a partition accept writes for the
same keys, and a side that missed a delete keeps serving the deleted
value until the partition heals; the newer write then wins on every
owner. That is the default, and it favors availability.

`HYPERCACHE_MIN_CLUSTER_SIZE` favors consistency instead. A node that
sees fewer members than that number, itself included, stops serving
cache data: the data routes answer 503 with the code
`CLUSTER_TOO_SMALL`, reads included, because what the node holds may
have been replaced on the other side, and `/readyz` answers 503 so
load balancers move traffic away. `/healthz`, `/v1/cluster/topology`
and `/v1/owners` keep answering. Set it to a majority of the cluster's
intended size, 2 of 3 or 3 of 5: at most one side of a partition can
be that large. The node serves again by itself once it sees enough
members.

Two things follow from the setting. A cluster serves nothing until
that many nodes are up, so start them together. And a cluster that
loses more nodes than it can spare stops serving instead of carrying
on with what is left.

## Local 5-node cluster

A ready-to-run Compose file lives at the repo root:

```sh
docker compose -f docker-compose.cluster.yml up --build
```

Five nodes join via the shared `hypercache-cluster` network. Client
APIs are exposed on host ports `8081..8085`; management HTTP on
`9081..9085`. See [docker-compose.cluster.yml](../../docker-compose.cluster.yml)
for the per-node port map.

End-to-end smoke test (from another terminal):

```sh
# Write to node-1.
curl -H 'Authorization: Bearer dev-token' \
     -X PUT --data 'world' \
     'http://localhost:8081/v1/cache/hello'

# Read from node-5 — same value, served by whichever owner the ring
# routed to.
curl -H 'Authorization: Bearer dev-token' \
     'http://localhost:8085/v1/cache/hello'

# Inspect cluster membership from node-2.
curl -H 'Authorization: Bearer dev-token' \
     'http://localhost:9082/cluster/members'
```

## Local OIDC stack (Keycloak + cache + monitor)

For a working end-to-end OIDC integration — same 5-node cluster
above, plus a pre-seeded Keycloak realm and the
[hypercache-monitor](https://github.com/hyp3rd/hypercache-monitor)
UI — clone the monitor repo as a sibling and run:

```sh
make start-oidc      # from this repo; thin passthrough to the monitor
make stop-oidc
make clean-oidc
```

The stack itself lives in the monitor at `examples/oidc/` so the
cache cluster definition stays canonical here. See that example's
README for the full walkthrough including the one-time
`/etc/hosts` entry the OIDC redirect requires.

## Operational notes

See [`docs/operations.md`](../../docs/operations.md) for the full
runbook covering split-brain, hint-queue overflow, rebalance under
load, and replica loss. Each failure mode maps to specific metrics
exposed by this binary's management HTTP server and OpenTelemetry
pipeline.
