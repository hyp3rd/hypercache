---
title: Client SDK
description:
  Go SDK for hypercache-server clusters — multi-endpoint HA, owner-aware routing, typed errors, and four
  authentication modes.
---

# Client SDK

Go client for `hypercache-server` clusters. It speaks the REST API that
[every node serves at `/v1/openapi.yaml`](api.md), authenticates, rides out node failures by trying other
endpoints and trying again, and can follow the cluster's membership so that a request for a key, and every
item of a batch, goes straight to a node that owns it.

## Quickstart

```go
import (
    "context"
    "log"
    "os"
    "time"

    "github.com/hyp3rd/hypercache/pkg/client"
)

func main() {
    c, err := client.New(
        []string{"https://cache-0.example.com:8080", "https://cache-1.example.com:8080"},
        client.WithBearerAuth(os.Getenv("HYPERCACHE_TOKEN")),
        client.WithTopologyRefresh(30 * time.Second),
    )
    if err != nil {
        log.Fatal(err)
    }
    defer c.Close()

    ctx := context.Background()

    err = c.Set(ctx, "session:user-42", []byte("payload"), 5*time.Minute)
    if err != nil {
        log.Fatal(err)
    }

    value, err := c.Get(ctx, "session:user-42")
    if err != nil {
        log.Fatal(err)
    }

    log.Println(string(value))
}
```

### Seeds

Each seed is the base URL of a node's client API, or of something in front of the cluster. `New` validates
them: a seed must be an absolute `http://` or `https://` URL with a host. A path prefix is allowed (for a
gateway that routes by path); a query string or a fragment is not. A bare `host:port` is rejected, with the
position of the offending seed in the error. Blank entries are ignored and a repeated seed is kept once.

Credentials in a seed URL (`https://user:pass@host`) are sent as Basic auth to that seed only, when no auth
option is set. They never appear in errors, logs or `Endpoints()`.

## Authentication

The server resolves bearer tokens, Basic credentials, client certificates and OIDC tokens
(`pkg/httpauth/policy.go`). The SDK has an option for three of them; a client certificate lives in an
`*http.Client` you supply through `WithHTTPClient`.

Options do not depend on their order. An auth option applies on top of the HTTP client you supply, so a
client certificate combines with a bearer token, a Basic credential or an OIDC token. Of several auth
options, the **last one** is in effect.

Credentials go only to the cache. The identity provider's token endpoint receives the client credentials of
the OIDC configuration and nothing else, and the client never follows a redirect, so a token is not carried
to wherever an endpoint points.

### Static bearer token

```go
client.WithBearerAuth(os.Getenv("HYPERCACHE_TOKEN"))
```

For tokens served from `HYPERCACHE_AUTH_CONFIG`'s `tokens:` block. Static — use OIDC for tokens that expire.
A token that is not a valid header value (it contains a line break, for instance) is rejected by `New`.

### HTTP Basic (Redis-style `AUTH user pass`)

```go
client.WithBasicAuth("svc-billing", os.Getenv("CACHE_PASSWORD"))
```

For credentials served from `HYPERCACHE_AUTH_CONFIG`'s `users:` block (bcrypted server-side; see the
[server README](../cmd/hypercache-server/README.md) for the YAML shape).

The server refuses Basic over plaintext by default — make sure your endpoint URLs are `https://`, or set
`allow_basic_without_tls: true` in the auth config for dev stacks. The SDK does not enforce TLS client-side;
the server does.

### OIDC client credentials

```go
import "golang.org/x/oauth2/clientcredentials"

client.WithOIDCClientCredentials(clientcredentials.Config{
    ClientID:     os.Getenv("OIDC_CLIENT_ID"),
    ClientSecret: os.Getenv("OIDC_CLIENT_SECRET"),
    TokenURL:     tokenURL, // resolve from .well-known/openid-configuration
    Scopes:       []string{"openid"},
    EndpointParams: url.Values{
        "audience": {os.Getenv("OIDC_AUDIENCE")},
    },
})
```

The standard `oauth2/clientcredentials` flow, with the token kept by the client:

- A request that finds a current token takes it without waiting or locking.
- Once four fifths of the token's usable life have passed, one request starts a renewal in the background.
  Requests keep using the current token until the new one arrives.
- Only when there is no token that may still be sent do requests wait. They all wait on the same exchange,
  and each of them for no longer than its own context allows: a caller with a 100 ms deadline gets its
  deadline back after 100 ms, whatever the identity provider is doing.
- The exchange belongs to the client, not to the caller that started it. If that caller gives up, the
  exchange carries on (for at most 30 seconds) and the next caller uses its result.
- A failed exchange is not repeated for one second. Requests in that second fail at once with the same
  error instead of each sending the provider another request.
- A token the cache refuses before its expiry (its signing keys were rotated, or the token was revoked) is
  dropped and replaced, and the request is sent once more to the same endpoint: the caller sees a served
  call. Requests refused with the same token share one exchange. A token refused within 30 seconds of its
  issue is not replaced; the cache is then refusing the client, not the token, and the call returns
  `ErrUnauthorized`. That also keeps a cache that refuses everything from costing the provider more than
  one exchange per 30 seconds.

A failure to obtain a token ends the call with `ErrTokenAcquisition`. No endpoint is tried: none could
serve a request without credentials. The provider's answer is reachable with `errors.As` as an
`*oauth2.RetrieveError`.

**The `audience` parameter is non-obvious.** Most IdPs (Auth0, Okta, Keycloak with the audience mapper)
require it at token-exchange time for the resulting JWT's `aud` claim to populate to a value the cache's
verifier will accept. Set it via `EndpointParams`, not `Scopes`. See the
[OIDC example](../__examples/distributed-oidc-client/) for the full discovery flow that produces `tokenURL`.

### Custom HTTP client (mTLS, custom transport)

```go
tlsConfig := &tls.Config{...} // your CAs, cert, key
client.WithHTTPClient(&http.Client{
    Transport: &http.Transport{
        TLSClientConfig:     tlsConfig,
        MaxIdleConnsPerHost: 64,
        IdleConnTimeout:     45 * time.Second,
    },
    Timeout: 10 * time.Second,
})
```

Use it for everything the auth options do not cover, alone or together with one of them:

```go
client.New(seeds,
    client.WithHTTPClient(mtlsClient),          // the certificate
    client.WithBearerAuth(os.Getenv("TOKEN")),  // and a token on top
)
```

What the SDK does with your client:

- It works on a copy. Your `*http.Client` is not modified, and `Close` does not close its connections.
- Its `Transport`, `Timeout` and `Jar` are used as they are. `Timeout` bounds each attempt against one
  endpoint; zero means only the caller's context does.
- Its redirect policy is not used: the SDK never follows a redirect (see `ErrRedirect`).
- The OIDC token endpoint is reached through the same client.

When you supply a client, its connection pool is yours to size (see [Connection pool](#connection-pool)).

## Endpoints, failover and routing

### Where a call goes

A call tries endpoints in order of preference until one settles it:

1. For a single-key command (`Set`, `Get`, `GetItem`, `Delete`), when the topology is known: the nodes that
   own the key, primary first. For a request of a batch command: the node that owns its keys (see
   [Batch operations](#batch-operations)).
1. The members the cluster reports alive.
1. The members it reports suspect.
1. The seeds.

Within a group the starting point rotates from call to call, which spreads the commands that have no owner
to go to (`Identity`, `Can`, and batches while the topology is unknown). Without `WithTopologyRefresh` only
the seeds exist, and calls rotate over them.

### What ends a call

| Outcome from an endpoint                                  | What the client does                                 |
| --------------------------------------------------------- | ---------------------------------------------------- |
| 2xx                                                       | Returns the result                                   |
| 400, 401, 403, a miss (`NOT_FOUND`), other 4xx, 501       | Returns that answer: every endpoint would repeat it  |
| Connection refused or reset, timeout                      | Tries the next endpoint                              |
| 503 (draining, or anything else), 502, 504                | Tries the next endpoint                              |
| 500 and other 5xx                                         | Tries the next endpoint                              |
| A redirect (3xx)                                          | Tries the next endpoint; never follows it            |
| 404 that is not the cache's `NOT_FOUND` (wrong port/path) | Tries the next endpoint                              |
| 408, 421, 429                                             | Tries the next endpoint                              |
| Every endpoint failed in one of the ways above            | Waits and goes over the endpoints again (retries)    |
| The caller's context is cancelled or its deadline passes  | Stops and returns the context's error                |
| 401 for an OIDC token that is not fresh                   | Fetches a new token and asks once more               |
| No token could be obtained (OIDC)                         | Stops with `ErrTokenAcquisition`; no endpoint is hit |

When every endpoint has failed and the [retries](#retries) are used up, the error matches
`ErrAllEndpointsFailed` **and** what each endpoint answered the last time it was asked:
`errors.Is(err, client.ErrDraining)` is true if any of them was draining, `errors.As` finds a `*StatusError`
or a `*net.OpError` from any of them, and the message names every endpoint with its failure.

Every command of the SDK is safe to deliver twice (a repeated `Set` or `Delete` leaves the same state), which
is what allows a request that may have reached one endpoint to be sent to another, or to the same one again
after a pause. A write delivered twice
is still two writes: the second one carries a newer version, so it can land after a value another client
wrote in between and replace it. That is inherent in retrying a write on a last-write-wins store.

### Health memory

An endpoint that is unreachable, draining, redirecting or not serving the API is left alone for a while,
so that a dead node does not cost every call an attempt:

- The pause starts at 500 ms and doubles with each consecutive failure, up to 30 s.
- When it is over, exactly one request probes the endpoint. While the call has another endpoint to fall back
  on, the probe gets at most half of the call's remaining time and never more than one second.
- A success puts the endpoint back in rotation at once.
- A caller's deadline that expires on an endpoint counts against it only the second time in a row: one slow
  answer under a tight deadline says more about the deadline than about the endpoint. A caller that
  cancels says nothing about it.
- When every endpoint is resting, they are tried anyway. A pause is a reason to prefer another endpoint,
  not to fail a call when there is none.

### Retries

```go
client.WithRetry(2, 50*time.Millisecond) // the default: 2 retries, the first after 50 ms
client.WithRetry(0, 0)                   // no retries: a call fails once every endpoint has
```

What takes every endpoint away at once is usually short: a blip of the network between the caller and the
cluster, or the moment of a rolling restart in which the node that came back is not ready yet. A call that
has asked every endpoint without being served therefore waits and goes over them again, up to `retries`
more times:

- The wait before the first retry is `backoff`. It doubles before each further retry and never exceeds one
  second.
- Every wait is then shortened by up to half, by an amount that differs from call to call, so that the
  callers one outage failed do not all come back in the same instant.
- The caller's context bounds the waits as it bounds the attempts. A call whose deadline falls before the
  next retry could start does not sleep into the timeout: it returns the failure it has, at once, matching
  `ErrAllEndpointsFailed`. A context that is cancelled during a wait ends the call there; the error matches
  the context's error and still carries the failure the call was waiting on.
- Only a call that every endpoint failed is retried. An answer that settles a call (a miss, a refused
  credential, a bad request) ends it at the first endpoint, as before.
- A retry sends the request to endpoints that have had it already. That is allowed under the rule that lets
  a request move from one endpoint to the next: always when no endpoint can have acted on it, and otherwise
  only for a request that is safe to deliver twice, which every command of the SDK is.

`New` rejects a negative number of retries, a negative backoff, and a backoff below one millisecond together
with retries. A backoff above one second is used as one second. With the defaults a call that is never
served spends between 75 and 150 ms waiting, on top of three walks over the endpoints. Each retry is logged
at Debug through `WithLogger`, with the wait and the failure it follows.

### Time limits

The caller's context bounds a call. With a client the SDK built, each attempt against one endpoint is also
bounded by a 10 second HTTP timeout and connections by a 5 second dial timeout. A call with no deadline of
its own can therefore take up to one attempt timeout per endpoint on each of its walks, three by default;
set a deadline on the context to bound the call as a whole.

## Topology refresh

```go
client.WithTopologyRefresh(30 * time.Second)
```

With this option the client asks the cluster for its members right away and then on every interval, through
`GET /v1/cluster/topology` on the client API. From each answer it takes:

- every member's advertised client API URL (`api_url`) and state (`alive`, `suspect`, `dead`);
- the ring parameters (`replication`, `virtual_nodes`), from which it builds the same consistent-hash ring
  as the nodes, to route single-key commands to a key's owners and to divide a batch among the owners of its
  keys.

Rules the refresh follows:

- **The seeds are never dropped.** They close every view as the last resort, whatever an answer says.
- **One answer does not replace everything.** A refresh asks up to three endpoints at once — two current
  members and a seed when they are in good standing — and keeps the answer that reports the most members
  alive. A node that has lost sight of its peers cannot shrink the client's view to itself unless it is the
  only one answering.
- **Dead members are not dialed**, and a member without an `api_url` is not either; its keys go to their
  next owner.
- **Addresses are vetted.** A member URL must be a plain `http(s)` base URL without credentials or a query
  string. When every seed is `https`, a member advertising `http` is ignored: an answer cannot move the
  client, and its credentials, off TLS.
- **A failed refresh changes nothing.** The view stays as it was.

**Servers without the route.** A server that predates `/v1/cluster/topology` answers 404. The client then
keeps working with its seeds, logs a warning once, and `RefreshTopology` returns an error matching
`ErrTopologyUnsupported`. Such a node stays in rotation for the routes it does serve.

**Floor: 1 second.** Intervals below 1s are rejected at construction.

Call `c.RefreshTopology(ctx)` to refresh now, for example after a known membership change.
`c.Endpoints()` returns the current view in dialing order.

## Errors

Every command returns an error that works with `errors.Is` against the package's sentinels. The underlying
`*StatusError` carries the server's `{ error, code }` envelope for callers that need more, via `errors.As`.

### Sentinels

| Sentinel                        | When it matches                                                                |
| ------------------------------- | ------------------------------------------------------------------------------ |
| `client.ErrNotFound`            | The key is not in the cache: the server's own `NOT_FOUND` answer, nothing else |
| `client.ErrUnauthorized`        | Credentials rejected (401)                                                     |
| `client.ErrForbidden`           | Credentials valid but missing the scope (403)                                  |
| `client.ErrBadRequest`          | Request refused for its shape, by the server (400) or before sending           |
| `client.ErrInternal`            | Server-side failure: the cache's `INTERNAL`, or a 5xx from anything before it  |
| `client.ErrQuorumFailed`        | Too few owners acknowledged a write for its level (`QUORUM_FAILED`)            |
| `client.ErrDraining`            | A node refused because it is shutting down (`DRAINING`)                        |
| `client.ErrClusterTooSmall`     | A node sees too few members and serves nothing (`CLUSTER_TOO_SMALL`)           |
| `client.ErrRedirect`            | An endpoint answered with a redirect; the client does not follow it            |
| `client.ErrAllEndpointsFailed`  | No endpoint served the call, retries included                                  |
| `client.ErrPartialBatch`        | A batch was answered in part; the results come with the error                  |
| `client.ErrTokenAcquisition`    | No OIDC access token could be obtained                                         |
| `client.ErrTopologyUnsupported` | `RefreshTopology`: the endpoints do not serve the topology route               |
| `client.ErrClosed`              | The client was closed                                                          |
| `client.ErrNoEndpoints`         | `New` called with no seed                                                      |

An answer stands for one sentinel at most. The envelope's `code` decides when there is one; the HTTP status
decides only when there is none — which is the case for anything a proxy answers, and for the 401 and 403 of
servers that predate the envelope on those. A 404 that is not about a key — a path the server does not serve
(`NO_ROUTE`), or a bare 404 from something that is not a cache node — matches **no** sentinel: it is not a
miss.

`ErrDraining` reaches a caller only together with `ErrAllEndpointsFailed`, because a draining node is
passed over: it means some endpoint was draining and no other served the call. `ErrClusterTooSmall` works the
same way. A node configured with a minimum cluster size answers it for reads as well as writes while it is
alone or on the small side of a network partition; the client rests that endpoint and asks the others.

`ErrQuorumFailed` is about the cluster, not about the endpoint that reported it: the node coordinated the
write and fewer owners acknowledged it than the write consistency level asks for. The client asks the other
endpoints, since another coordinator may reach owners the first could not, and keeps the endpoint in
rotation. When none succeeds the error matches both `ErrQuorumFailed` and `ErrAllEndpointsFailed`. The write
is not undone: it stays on the owners that took it and reaches the others when they return, so a later read
may or may not see it, and sending it again is safe.

### Recipes

**Most common path — sentinel match:**

```go
value, err := c.Get(ctx, key)
if errors.Is(err, client.ErrNotFound) {
    // miss path
    return cacheMiss(key)
}
if err != nil {
    return err
}
```

**When you need the code or the message:**

```go
err := c.Set(ctx, key, value, ttl)

var se *client.StatusError
if errors.As(err, &se) {
    log.Warnf("cache rejected write: status=%d code=%s message=%s", se.HTTPStatus, se.Code, se.Message)
}
```

**When no endpoint served the call:**

```go
_, err := c.Get(ctx, key)
if errors.Is(err, client.ErrAllEndpointsFailed) {
    // The message lists every endpoint with its failure.
    log.Errorf("cluster unreachable: %v", err)

    if errors.Is(err, client.ErrDraining) {
        // At least one node is shutting down: a rolling restart is likely in progress.
    }
}
```

**When the caller's context ended:**

```go
_, err := c.Get(ctx, key)
if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
    // The call stopped where it was.
}
```

Check for the context first. A call that is cancelled during an attempt is not reported as a cluster
failure. One that is cancelled while it waits to [retry](#retries) had every endpoint fail before that, and
its error matches `ErrAllEndpointsFailed` as well.

## Commands

| Method                      | Returns                      | Notable errors                                    |
| --------------------------- | ---------------------------- | ------------------------------------------------- |
| `Set(ctx, key, value, ttl)` | `error`                      | `ErrForbidden`, `ErrBadRequest`                   |
| `Get(ctx, key)`             | `[]byte, error`              | `ErrNotFound`                                     |
| `GetItem(ctx, key)`         | `*Item, error`               | `ErrNotFound`; `Item` carries metadata            |
| `Delete(ctx, key)`          | `error`                      | A missing key is not an error                     |
| `BatchSet(ctx, items)`      | `[]BatchPutResult, error`    | Per-item `Err`; `ErrPartialBatch` with results    |
| `BatchGet(ctx, keys)`       | `[]BatchGetResult, error`    | Per-key `Found`; misses are not errors            |
| `BatchDelete(ctx, keys)`    | `[]BatchDeleteResult, error` | Per-item `Err`; a missing key is not an error     |
| `Identity(ctx)`             | `*Identity, error`           | `ErrUnauthorized` if the credentials are rejected |
| `Can(ctx, capability)`      | `bool, error`                | `ErrBadRequest` on unknown capability strings     |
| `Endpoints()`               | `[]string`                   | Current view, in dialing order                    |
| `RefreshTopology(ctx)`      | `error`                      | `ErrTopologyUnsupported` on servers without it    |
| `Close()`                   | `error`                      | Later calls fail with `ErrClosed`                 |

`*Item` carries the full envelope — `Value` (raw bytes; base64 unwound for you), `Version`, `Owners`, `Node`,
`ExpiresAt`. Use `Get` when you only need bytes; `GetItem` when you need metadata.

### Keys

A key is sent as one escaped path segment, so `/`, spaces, `?`, `%` and non-ASCII characters are safe.
Four keys have no single-key route and are refused before anything is sent, with `ErrBadRequest`: the empty
key, `"."` and `".."` (the server resolves them as path segments) and `"keys"` (the name of the listing
route). The batch commands accept `"."`, `".."` and `"keys"`.

### TTL

`ttl <= 0` means the entry does not expire. The wire carries whole milliseconds, so a TTL is rounded **up**
to the next millisecond: a positive TTL below one millisecond becomes 1 ms instead of 0, which the server
would read as "does not expire". `Set` and `BatchSet` round the same way.

### Identity

`*Identity` carries `ID`, `Scopes`, and `Capabilities`. The canonical canary at startup:

```go
id, err := c.Identity(ctx)
if err != nil {
    log.Fatalf("auth doesn't work: %v", err)
}
if !id.HasCapability("cache.write") {
    log.Fatal("this credential cannot write")
}
```

Prefer `HasCapability("cache.write")` over `slices.Contains(id.Scopes, "write")` — capability strings stay
stable if a scope is later split across multiple capabilities, while raw scope checks break on the rename.

### Probing a single capability with `Can`

When a caller just needs "does this credential have write?" — and not the full scopes/capabilities slice —
`Client.Can` is the focused probe:

```go
canWrite, err := c.Can(ctx, "cache.write")
if err != nil {
    return err
}
if !canWrite {
    return fmt.Errorf("this credential cannot write to the cluster")
}
```

The method maps to `GET /v1/me/can?capability=<name>`. Denial (`allowed=false`) returns `(false, nil)` —
a successful probe, not an error. Spelling mistakes (an unknown capability string) come back as
`errors.Is(err, ErrBadRequest)` so the typo surfaces rather than silently degrading to "I guess I can't".
Use this for at-startup gating; use `Identity` when you need the full picture.

### Close

`Close` stops the topology refresh and a token exchange in progress, and releases the idle connections of a
transport the SDK created. It returns promptly: it does not wait for calls in flight and does not cancel
them. It may be called more than once and from several goroutines. Calls made afterwards fail with
`ErrClosed`.

## Token-refresh visibility

With `WithOIDCClientCredentials`, every token the client obtains is logged at Info through `WithLogger`:

```text
{"time":"...","level":"INFO","msg":"oidc token rotated","expires_at":"2026-05-12T15:42:01Z","token_type":"Bearer"}
```

One line per token fetched; requests that reuse the current token log nothing. A failed exchange is logged
at Warn (`oidc token fetch failed`). The token itself is never logged.

```go
c, _ := client.New(
    endpoints,
    client.WithLogger(slog.Default()),
    client.WithOIDCClientCredentials(cfg),
)
```

The order of `WithLogger` and the OIDC option does not matter.

## Batch operations

The single-key methods (`Set`/`Get`/`Delete`) are one HTTP round-trip per call. For hot loops or fan-in
ingest paths, the `Batch*` methods carry many keys per round-trip. The wire endpoints are
`POST /v1/cache/batch/{put,get,delete}` — see [api.md](api.md) for the raw shapes.

### Where a batch goes

A node that receives an item for a key it does not own has to send the item on to the nodes that do, one
more request between nodes for every such item. The SDK therefore sends every item to an owner in the first
place:

- **With the topology known** (`WithTopologyRefresh`), the items are grouped by the node that owns their key,
  and every group is a request of its own to that node. The groups are in flight together. A batch whose
  keys all belong to one node stays one request and goes to that node.
- **Without it**, the client cannot tell the owners apart: the batch is one group, sent to one node, which
  coordinates it.
- **A request carries at most `client.MaxBatchItems` items** (10,000, the most a node takes in one request).
  A group with more goes out in several requests, one after the other, all of which ask the same node
  first. A batch can therefore hold any number of items. The limit the SDK divides by is the number of
  items, not their size: a request must still fit the request body a node accepts (4 MiB unless the
  server is built otherwise), and one that does not is refused with a 413.
- **Each request is a call like any other.** It goes to the node its keys belong to first, moves on to the
  other endpoints when that node fails (any node can serve any key by forwarding), and is
  [retried](#retries) when all of them did.

A member the client cannot address is passed over, as for single-key commands: its keys go to their next
owner, and keys none of whose owners can be addressed travel together to whichever node the client reaches.

### Ordering

The returned results match input order, one result per input item: index `i` of the result is the outcome
for index `i` of `BatchSet`'s items or of `BatchGet`/`BatchDelete`'s keys, however the batch was divided.

The items of one group are sent, and applied, in the order you gave them. A batch that writes one key more
than once therefore leaves it with the value named last. Writes to *different* keys of one batch have no
order between them.

That order is kept by the node that coordinates the group, which stamps its writes with increasing
versions. A request that fails on one node and is served by another is a second delivery of its writes,
stamped by another node's clock: what [What ends a call](#what-ends-a-call) says about a write delivered
twice applies to it.

An answer that does not hold exactly one result for every item sent is refused: the request fails with an
error saying that the answer does not match the request, instead of results that cannot be told apart.

### Per-item granularity

Batch results carry **per-item outcomes**. A call can succeed while individual items are refused (an empty
key, a value that is not valid base64). The outer error is about the requests the batch went out as.

```go
results, err := c.BatchSet(ctx, []client.BatchSetItem{
    {Key: "k1", Value: []byte("v1"), TTL: 5 * time.Minute},
    {Key: "k2", Value: []byte("v2"), TTL: 5 * time.Minute},
    {Key: "k3", Value: []byte("v3"), TTL: 5 * time.Minute},
})
if err != nil && !errors.Is(err, client.ErrPartialBatch) {
    return err // nothing of the batch was answered; results is nil
}

for _, r := range results {
    if r.Err != nil {
        log.Warnf("batch item %s failed: %v", r.Key, r.Err)
    }
}
```

`r.Err` is an `error`: nil for an item that went through, and otherwise the reason, which works with the
same shortcuts as the error of a single-key call: `errors.Is(r.Err, client.ErrBadRequest)`, or `errors.As`
for a `*StatusError` with the code and the message.

### When part of a batch fails

A batch that went out as several requests can be answered in part. What the error and the results say
together:

| Error                            | Results    | Meaning                                                           |
| -------------------------------- | ---------- | ----------------------------------------------------------------- |
| `nil`                            | every item | Every request was answered; an item may still carry its own `Err` |
| matches `client.ErrPartialBatch` | every item | Some requests were answered and some failed                       |
| anything else                    | `nil`      | No request was answered                                           |

With `ErrPartialBatch`:

- The items of a request that failed carry that request's failure in their `Err`: for a write or a delete
  such an item may or may not have been applied, and for a read `Found` is false and says nothing about the
  key.
- The other items are exactly as the cluster answered them.
- The error itself also wraps the failure of the request that carried the earliest such item, so
  `errors.Is(err, client.ErrAllEndpointsFailed)`, `errors.Is(err, client.ErrDraining)` and `errors.As` for a
  `*StatusError` work on it as they do on the error of a single-key call.

```go
results, err := c.BatchGet(ctx, keys)
if errors.Is(err, client.ErrPartialBatch) {
    for _, r := range results {
        if r.Err != nil {
            retry = append(retry, r.Key) // not answered: neither a hit nor a miss
        }
    }
} else if err != nil {
    return err
}
```

A batch that is one request, as every batch without the topology and under the item limit is, cannot be
answered in part: it returns results and a nil error, or nil results and an error.

### Draining nodes

A node that is shutting down refuses writes. For a batch write that means the node took nothing, so the
client sends the request to another node, exactly as it does for a single-key write. It recognizes both ways
a node says so: a 503 with code `DRAINING` for the whole request, and a 200 in which every item failed with
`DRAINING`. Only when every endpoint refuses does the request fail, with an error matching `ErrDraining`.

An answer in which only *some* items report `DRAINING` is returned as it is: the node did take part of the
request.

### `BatchGet` — partial misses

Missing keys are **not errors**. Every requested key gets a result; `Found` flags whether the key was
present. `Item` is populated only when `Found` is true.

```go
results, err := c.BatchGet(ctx, []string{"a", "b", "c"})
if err != nil && !errors.Is(err, client.ErrPartialBatch) {
    return err
}

for _, r := range results {
    switch {
    case r.Err != nil:
        log.Printf("%s not answered: %v", r.Key, r.Err)
    case r.Found:
        log.Printf("%s = %q (v%d)", r.Key, r.Item.Value, r.Item.Version)
    default:
        log.Printf("%s missing", r.Key)
    }
}
```

`Found` is false as well for a key whose request failed in a batch that was answered in part, so do not
drop the error of the call: without `r.Err`, a key the cache was not heard on reads as a miss.

### Empty input is a no-op

Calling any batch method with an empty slice returns an empty result slice and nil error without
dispatching an HTTP request. Saves a round-trip on degenerate callers that conditionally build batches.

## Production caveats

### Connection pool

A client that builds its own HTTP client sizes the pool for its workload: up to 256 idle connections per
node, retired after 45 seconds of idleness (before the server's 60 second keep-alive timeout can close one
under a request), with a 5 second dial timeout. Callers that overlap reuse connections instead of dialing
per request.

A client you supply through `WithHTTPClient` is left alone, so its pool is yours to size. `net/http` keeps
only **two** idle connections per host by default; under concurrency that means a new connection for most
requests. Set `MaxIdleConnsPerHost` to at least the number of calls you expect to overlap, and
`IdleConnTimeout` below 60 seconds.

### Other

- **Retry policy.** A call that every endpoint failed is retried, twice by default, with a short backoff;
  see [Retries](#retries) and `WithRetry`. Each request of a divided batch is retried on its own. The SDK
  does not retry an answer that settles a call, and it does not retry a batch that was answered in part:
  the results say which items to send again.
- **Request bodies are held in memory** and sent with a known length. A write that lands on a keep-alive
  connection the server has just closed is resent by the transport on a fresh connection; when the transport
  cannot tell that this is safe, the call moves on to another endpoint.
- **Observability.** Propagate trace context by setting your tracing middleware on the request context —
  it flows into the `http.Request.Context()`, and a transport you supply can add a `traceparent` header.
  The SDK itself does not add OTel instrumentation. `WithLogger` shows each failover and each retry at Debug,
  refresh failures at Warn and token rotations at Info.

## See also

- [`__examples/distributed-oidc-client/`](https://github.com/hyp3rd/hypercache/tree/main/__examples/distributed-oidc-client)
  — the SDK in action.
- [`__examples/distributed-oidc-client-raw/`](https://github.com/hyp3rd/hypercache/tree/main/__examples/distributed-oidc-client-raw)
  — the hand-rolled HTTP version. Useful when you need to understand what wire bytes the SDK is sending.
- [API reference](api.md) — the OpenAPI spec the SDK implements.
- [On-call cheatsheet — auth failures](oncall.md#auth-failures) — debugging 401/403s.
- [RFC 0003](rfcs/0003-client-sdk-and-redis-style-affordances.md) — the design decisions behind the SDK shape.
- Package source: [`pkg/client/`](https://github.com/hyp3rd/hypercache/tree/main/pkg/client).
