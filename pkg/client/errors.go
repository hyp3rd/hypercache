package client

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/hyp3rd/ewrap"
)

// Sentinel errors returned by the client. Match them with errors.Is:
// command methods return them wrapped, either inside the server's
// *StatusError or next to the failures of the endpoints that were
// tried.
var (
	// ErrNotFound means the cache holds no value for the key. It is
	// reported only when the server said so in its own error envelope
	// (code NOT_FOUND): a bare 404 from a port, path or proxy that does
	// not serve the client API is not a miss and does not match.
	ErrNotFound = ewrap.New("hypercache: key not found")
	// ErrUnauthorized means the credentials presented (bearer, Basic,
	// OIDC token, or certificate) were not accepted. Asking another
	// endpoint does not help, so the call ends at the first one.
	ErrUnauthorized = ewrap.New("hypercache: unauthorized")
	// ErrForbidden means the credentials resolved to an identity whose
	// scopes do not cover the route.
	ErrForbidden = ewrap.New("hypercache: forbidden")
	// ErrDraining means a node refused the request because it is
	// draining ahead of a shutdown. The client moves on to another
	// endpoint by itself, so callers see this only together with
	// ErrAllEndpointsFailed: some endpoint was draining and no other
	// served the call.
	ErrDraining = ewrap.New("hypercache: cluster draining")
	// ErrBadRequest means the request was rejected for its shape: by
	// the server (malformed key, invalid TTL, unparseable body) or by
	// the client before sending anything (empty key, nil context).
	// Sending it again cannot succeed.
	ErrBadRequest = ewrap.New("hypercache: bad request")
	// ErrInternal means a server-side failure: the cache's own
	// INTERNAL answers, and 5xx answers from anything in front of it.
	ErrInternal = ewrap.New("hypercache: internal server error")
	// ErrQuorumFailed means fewer owners acknowledged a write or a
	// delete than the cluster's write consistency level asks for,
	// whichever endpoint coordinated it. The nodes are answering; the
	// cluster is short of reachable owners for the key. The write is not
	// undone: it stays on the owners that took it and reaches the others
	// when they return, so a later read may or may not see it. Sending
	// it again is safe.
	ErrQuorumFailed = ewrap.New("hypercache: write missed its consistency level")
	// ErrClusterTooSmall means a node refused the request because it
	// sees fewer cluster members than its configured minimum: it is
	// alone or on the small side of a partition and serves nothing until
	// that ends. The node did nothing with the request. The client moves
	// on to another endpoint by itself, so callers see this only
	// together with ErrAllEndpointsFailed.
	ErrClusterTooSmall = ewrap.New("hypercache: node is below its minimum cluster size")
	// ErrRedirect means an endpoint answered with a redirect. The
	// client never follows one: the request carries credentials meant
	// for the configured endpoints only, and following a 301 or 302
	// would resend a write as a read. Point the client at the address
	// that serves the API.
	ErrRedirect = ewrap.New("hypercache: endpoint answered with a redirect")
	// ErrAllEndpointsFailed means no endpoint served the call, however
	// often the retry setting had the client go over them. The failure of
	// every endpoint the last time it was asked stays reachable through
	// errors.Is and errors.As on the same error.
	ErrAllEndpointsFailed = ewrap.New("hypercache: all endpoints failed")
	// ErrPartialBatch means a batch command was served in part. The batch
	// went out as several requests, at least one of which was answered
	// and at least one of which failed. The command returns this error
	// together with the results: the items of a request that failed carry
	// its failure in their Err field, the others are as the cluster
	// answered them. The failure of the request that carried the earliest
	// of those items stays reachable through errors.Is and errors.As on
	// the same error.
	ErrPartialBatch = ewrap.New("hypercache: batch served in part")
	// ErrNoEndpoints is returned by New when the seed list is empty.
	ErrNoEndpoints = ewrap.New("hypercache: at least one endpoint required")
	// ErrTokenAcquisition means the client could not obtain an access
	// token from the identity provider, so the request was not sent to
	// any endpoint. The provider's answer, when there is one, is
	// reachable with errors.As as an *oauth2.RetrieveError.
	ErrTokenAcquisition = ewrap.New("hypercache: cannot obtain an access token")
	// ErrTopologyUnsupported is returned by RefreshTopology when the
	// endpoints it asked do not serve the topology route, as servers
	// older than the route do not. The client keeps working with the
	// endpoints it already has.
	ErrTopologyUnsupported = ewrap.New("hypercache: cluster topology not served")
	// ErrClosed is returned by every command after Close.
	ErrClosed = ewrap.New("hypercache: client closed")
)

// Errors raised before a request is sent. They are wrapped in the
// sentinel that tells the caller what to do about them.
var (
	errNilContext    = ewrap.New("nil context")
	errEmptyKey      = ewrap.New("empty key")
	errRouteKey      = ewrap.New(`the keys ".", ".." and "keys" have no single-key route; use the batch commands for them`)
	errTopologyEmpty = ewrap.New("topology answer lists no live member")
	errBodyTooLarge  = ewrap.New("response body exceeds the limit for this route")
	errNoAccessToken = ewrap.New("identity provider returned no usable access token")
)

// errBatchAnswer reports a batch answer that does not hold one result
// for every item of the request.
var errBatchAnswer = ewrap.New("the answer does not match the request")

// Codes of the server's error envelope.
const (
	codeNotFound     = "NOT_FOUND"
	codeBadRequest   = "BAD_REQUEST"
	codeDraining     = "DRAINING"
	codeInternal     = "INTERNAL"
	codeUnauthorized = "UNAUTHORIZED"
	codeForbidden    = "FORBIDDEN"
	// codeNoRoute is how a cache node says it does not serve the path or
	// method, as opposed to codeNotFound, a key that is not in the cache.
	codeNoRoute = "NO_ROUTE"
	// codeQuorumFailed is a write or a delete that too few owners
	// acknowledged for the write consistency level.
	codeQuorumFailed = "QUORUM_FAILED"
	// codeClusterTooSmall is a node that serves no cache data because it
	// sees fewer cluster members than its minimum.
	codeClusterTooSmall = "CLUSTER_TOO_SMALL"
)

// First status of each class the client tells apart.
const (
	statusRedirectFloor    = 300
	statusClientErrorFloor = 400
	statusServerErrorFloor = 500
)

// StatusError is a non-2xx answer from an endpoint. When the body was
// the cache's error envelope, Code and Message carry it; otherwise Code
// is empty and Message holds the start of whatever the endpoint sent.
// Use errors.As to reach it for the fields the sentinels do not carry.
type StatusError struct {
	// HTTPStatus is the response status (e.g. 404, 401, 503). Zero for
	// a per-item batch failure whose code the client does not know.
	HTTPStatus int
	// Code is the machine-readable identifier from the server's error
	// envelope: "NOT_FOUND", "BAD_REQUEST", "UNAUTHORIZED", "FORBIDDEN",
	// "NO_ROUTE", "DRAINING", "QUORUM_FAILED", "CLUSTER_TOO_SMALL",
	// "INTERNAL". Empty when the answer was not an envelope: anything a
	// proxy answers, and the 401, 403 and 404 of servers older than the
	// envelope for those.
	Code string
	// Message is the human-readable summary the endpoint sent.
	Message string
	// Details is an optional free-form field of the envelope.
	Details string
}

// Error renders the status, code, and message into a single string.
func (e *StatusError) Error() string {
	if e == nil {
		return "<nil>"
	}

	if e.Details != "" {
		return fmt.Sprintf("hypercache: %d [%s]: %s (%s)", e.HTTPStatus, e.Code, e.Message, e.Details)
	}

	return fmt.Sprintf("hypercache: %d [%s]: %s", e.HTTPStatus, e.Code, e.Message)
}

// Is reports whether the answer belongs to the family target names. An
// answer belongs to one family at most: the envelope's code decides
// when the client knows it, the status class decides otherwise.
func (e *StatusError) Is(target error) bool {
	if e == nil {
		return false
	}

	family := e.family()

	return family != nil && family == target
}

// family returns the sentinel this answer stands for, or nil.
func (e *StatusError) family() error {
	switch e.Code {
	case codeNotFound:
		return ErrNotFound
	case codeBadRequest:
		return ErrBadRequest
	case codeDraining:
		return ErrDraining
	case codeInternal:
		return ErrInternal
	case codeUnauthorized:
		return ErrUnauthorized
	case codeForbidden:
		return ErrForbidden
	case codeQuorumFailed:
		return ErrQuorumFailed
	case codeClusterTooSmall:
		return ErrClusterTooSmall
	default:
		return e.familyOfStatus()
	}
}

// familyOfStatus maps an answer without a known code. A 404 is left
// out on purpose: without the envelope it says the route is missing,
// not that a key is.
func (e *StatusError) familyOfStatus() error {
	switch {
	case e.HTTPStatus == http.StatusUnauthorized:
		return ErrUnauthorized
	case e.HTTPStatus == http.StatusForbidden:
		return ErrForbidden
	case e.HTTPStatus == http.StatusBadRequest:
		return ErrBadRequest
	case e.HTTPStatus >= statusRedirectFloor && e.HTTPStatus < statusClientErrorFloor:
		return ErrRedirect
	case e.HTTPStatus >= statusServerErrorFloor:
		return ErrInternal
	default:
		return nil
	}
}

// routeMissing reports whether the endpoint does not serve the route at
// all: a 404 or 405 that says so with the NO_ROUTE code, or a 404 with
// no envelope, which is how older nodes and other services answer.
func (e *StatusError) routeMissing() bool {
	if e.Code == codeNoRoute {
		return true
	}

	return e.HTTPStatus == http.StatusNotFound && e.Code == ""
}

// endpointError is one endpoint's failure to serve a call.
type endpointError struct {
	endpoint string
	err      error
}

// Error names the endpoint and the cause. net/http wraps transport
// failures in a *url.Error that repeats the method and the full URL;
// the endpoint is named here already, so only its cause is printed.
func (e *endpointError) Error() string {
	cause := e.err

	urlErr, ok := errors.AsType[*url.Error](cause)
	if ok && urlErr.Err != nil {
		cause = urlErr.Err
	}

	return e.endpoint + ": " + cause.Error()
}

func (e *endpointError) Unwrap() error { return e.err }

// allEndpointsError reports that no endpoint served a call. It keeps
// every endpoint's failure, so errors.Is and errors.As see all of them
// and not only the last one tried.
type allEndpointsError struct {
	failures []error
}

func (e *allEndpointsError) Error() string {
	var sb strings.Builder

	sb.WriteString(ErrAllEndpointsFailed.Error())
	sb.WriteString(" (")
	sb.WriteString(strconv.Itoa(len(e.failures)))
	sb.WriteString(" tried)")

	for i, failure := range e.failures {
		if i == 0 {
			sb.WriteString(": ")
		} else {
			sb.WriteString("; ")
		}

		sb.WriteString(failure.Error())
	}

	return sb.String()
}

// Unwrap exposes ErrAllEndpointsFailed and each endpoint's failure.
func (e *allEndpointsError) Unwrap() []error {
	out := make([]error, 0, len(e.failures)+1)

	out = append(out, error(ErrAllEndpointsFailed))

	return append(out, e.failures...)
}

// mayHaveLanded reports whether one of the endpoints failed in a way
// that leaves open whether it acted on the request.
func (e *allEndpointsError) mayHaveLanded() bool {
	for _, failure := range e.failures {
		retry, _ := classify(failure)
		if retry == retryIfIdempotent {
			return true
		}
	}

	return false
}

// terminalError marks a failure no endpoint is to blame for and no
// other endpoint would avoid: a request that could not be built, or a
// successful answer that could not be decoded.
type terminalError struct {
	err error
}

func (e *terminalError) Error() string { return e.err.Error() }

func (e *terminalError) Unwrap() error { return e.err }

// retryClass says whether another endpoint should be asked after one
// attempt failed.
type retryClass uint8

const (
	// retryNever: every endpoint would give the same answer.
	retryNever retryClass = iota
	// retryAlways: this endpoint did not act on the request, so sending
	// it elsewhere cannot apply it twice.
	retryAlways
	// retryIfIdempotent: this endpoint may have acted on the request.
	// Only a request that is safe to deliver twice goes elsewhere.
	retryIfIdempotent
)

// healthSignal says what one attempt revealed about its endpoint.
type healthSignal uint8

const (
	// healthUnknown: the attempt says nothing about the endpoint.
	healthUnknown healthSignal = iota
	// healthGood: the endpoint answered as a cache node does.
	healthGood
	// healthBad: the endpoint is unreachable, shutting down, or is not
	// serving the client API.
	healthBad
)

// classify decides what a failed attempt means for the rest of the call
// and for the endpoint.
func classify(err error) (retryClass, healthSignal) {
	if _, ok := errors.AsType[*terminalError](err); ok {
		return retryNever, healthUnknown
	}

	if statusErr, ok := errors.AsType[*StatusError](err); ok {
		return classifyStatus(statusErr)
	}

	// Anything else is a transport failure. A failed dial never
	// delivered the request; a failure after that may have.
	opErr, ok := errors.AsType[*net.OpError](err)
	if ok && opErr.Op == "dial" {
		return retryAlways, healthBad
	}

	return retryIfIdempotent, healthBad
}

// classifyStatus is classify for a non-2xx answer.
func classifyStatus(e *StatusError) (retryClass, healthSignal) {
	switch {
	case e.Code == codeNoRoute:
		// A cache node that does not serve this route, which a node of
		// another version might. The node itself is answering.
		return retryAlways, healthGood
	case e.Code == codeQuorumFailed:
		// The node coordinated the write and too few owners acknowledged
		// it. Another coordinator may reach owners this one cannot, and
		// the node itself is answering.
		return retryIfIdempotent, healthGood
	case e.HTTPStatus < statusClientErrorFloor, e.routeMissing():
		// A redirect, or a 404 from something that is not a cache
		// handler: the address is wrong, and another one may be right.
		return retryAlways, healthBad
	case e.HTTPStatus == http.StatusRequestTimeout,
		e.HTTPStatus == http.StatusMisdirectedRequest,
		e.HTTPStatus == http.StatusTooManyRequests:
		return retryAlways, healthBad
	case e.HTTPStatus < statusServerErrorFloor, e.HTTPStatus == http.StatusNotImplemented:
		// The request itself was refused. The endpoint is fine.
		return retryNever, healthGood
	case e.HTTPStatus == http.StatusServiceUnavailable:
		// Draining, below its minimum cluster size, or no ring yet: the
		// node says it did nothing.
		return retryAlways, healthBad
	case e.HTTPStatus == http.StatusBadGateway, e.HTTPStatus == http.StatusGatewayTimeout:
		return retryIfIdempotent, healthBad
	default:
		// A failure handling this request. Another node may do better,
		// and this one is answering.
		return retryIfIdempotent, healthGood
	}
}
