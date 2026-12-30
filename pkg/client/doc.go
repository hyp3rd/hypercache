// Package client provides a Go client for hypercache-server clusters.
// It wraps the REST API with a typed surface, authenticates (bearer,
// Basic, OIDC client-credentials, or a caller-supplied HTTP client for
// mutual TLS), rides out node failures by trying other endpoints and
// trying again, and can follow the cluster's membership so that each
// request for a key, and each item of a batch, goes straight to a node
// that owns it.
//
// # Quickstart
//
// Construct a client with one or more seed endpoints and an auth
// option, then send commands:
//
//	c, err := client.New(
//	    []string{"https://cache-0.example.com:8080", "https://cache-1.example.com:8080"},
//	    client.WithBearerAuth(os.Getenv("HYPERCACHE_TOKEN")),
//	    client.WithTopologyRefresh(30 * time.Second),
//	)
//	if err != nil {
//	    log.Fatal(err)
//	}
//	defer c.Close()
//
//	err = c.Set(ctx, "session:user-42", payload, 5*time.Minute)
//	value, err := c.Get(ctx, "session:user-42")
//
// # Authentication
//
//   - WithBearerAuth(token): a static token, e.g. from the tokens:
//     block of HYPERCACHE_AUTH_CONFIG.
//   - WithBasicAuth(user, password): HTTP Basic against the server's
//     users: block.
//   - WithOIDCClientCredentials(cfg): the OAuth2 client-credentials
//     flow. The token is renewed ahead of its expiry in the background;
//     a request waits for a token only when there is none it may send,
//     and then no longer than its own context allows.
//   - WithHTTPClient(c): your own *http.Client, for mutual TLS, a
//     private CA or a custom transport.
//
// Options do not depend on their order: an auth option applies on top
// of the HTTP client you supply, so a client certificate combines with
// a bearer token. Of several auth options the last one is in effect.
// Credentials are attached only to requests for the cache; the token
// endpoint of an identity provider never sees them, and the client
// follows no redirect (ErrRedirect), so they are not carried to
// wherever an endpoint points.
//
// # Endpoints, failover and routing
//
// The seeds given to New are where the client starts and what it falls
// back to for as long as it lives. WithTopologyRefresh makes it ask the
// cluster for its members (GET /v1/cluster/topology) at once and then
// on every interval. From then on it prefers the members reported
// alive, then the suspect ones, then the seeds, and it sends a request
// for a single key to the key's owners first, primary first, using the
// same hash ring as the nodes. A refresh asks several endpoints and
// keeps the widest answer, so one node that has lost sight of its peers
// cannot become the client's whole view. Servers that do not serve the
// route are fine: the client keeps working with its seeds.
//
// A call tries the endpoints in that order until one settles it:
//
//   - A success, or an answer every endpoint would repeat (400, 401,
//     403, a miss), ends the call there.
//   - An endpoint that is unreachable, draining, redirecting or not
//     serving the API is passed over and then left alone for a while,
//     so that a dead node does not cost every call an attempt. The pause
//     starts at half a second and doubles up to thirty; when it is over,
//     one request probes the endpoint, with a bounded share of its time.
//   - When every endpoint has failed, the call waits and goes over them
//     again, twice by default. The first wait is 50 ms, the next twice
//     that, and each is shortened by up to half so that callers which
//     failed together do not return together. WithRetry sets both
//     numbers, or switches the retries off. A call does not wait into a
//     deadline it can see: when its deadline falls before the next retry
//     it returns the failure it has.
//   - When the caller's context ends, the call ends with the context's
//     error. It does not go on to the remaining endpoints, and it does
//     not wait for a retry.
//
// Every command of this package is safe to deliver twice, which is what
// allows a request that may have reached one endpoint to be sent to
// another, or to the same one again.
//
// # Batches
//
// BatchSet, BatchGet and BatchDelete take any number of items. A client
// that knows the ring groups them by the node that owns their key and
// sends each group to its owner, the groups side by side, so that no
// node has to pass an item on to another; a batch whose keys all belong
// to one node stays one request. Without the ring the batch is one
// group, sent to one node. A request carries at most MaxBatchItems
// items, the most a node takes: a larger group goes out in several
// requests, one after the other, all asking the same node first. The
// items of a group keep their order, so a key written twice in one
// batch ends with the later value.
//
// Each request of a batch is a call like any other: it moves on to
// other endpoints and is retried. The results mirror the input, one per
// item and in its order. When some requests were answered and others
// failed, the command returns the results together with an error
// matching ErrPartialBatch, and the items of the failed requests carry
// the failure in their Err.
//
// # Errors
//
// Match errors with errors.Is against the sentinels:
//
//   - ErrNotFound: the key is not in the cache. Only the server's own
//     NOT_FOUND answer counts; a 404 from a wrong port or path does not.
//   - ErrUnauthorized, ErrForbidden: credentials rejected, or lacking
//     the scope.
//   - ErrBadRequest: the request was refused for its shape, by the
//     server or before it was sent.
//   - ErrInternal: a server-side failure.
//   - ErrDraining: a node refused because it is shutting down.
//   - ErrRedirect: an endpoint answered with a redirect.
//   - ErrAllEndpointsFailed: no endpoint served the call, on the last
//     of its walks over them. The same error still matches what each
//     endpoint answered.
//   - ErrPartialBatch: a batch was answered in part. The results come
//     with the error, and the same error still matches the failure.
//   - ErrTokenAcquisition: no access token could be obtained.
//   - ErrTopologyUnsupported: the cluster does not serve its topology.
//   - ErrClosed: the client was closed.
//
// Use errors.As with *StatusError for the server's code and message.
//
// # See also
//
// The wire protocol is the OpenAPI document every node serves at
// /v1/openapi.yaml.
package client
