package main

import (
	"bytes"
	"crypto/sha256"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/hyp3rd/ewrap"

	"github.com/hyp3rd/hypercache/pkg/httpauth"
)

// errProviderDocumentTooLarge reports a provider document over the
// limit: not something an identity provider serves.
var errProviderDocumentTooLarge = ewrap.New("oidc: provider document exceeds the size limit")

// providerDocuments is the HTTP transport of the OIDC verifier. It
// answers a repeated GET of one of the provider's documents from memory
// until the document is a given age.
//
// The reason is the key set. When a token does not verify, the library
// fetches the provider's keys again in case they were rotated — for any
// token, including one a stranger made up. Without a floor between two
// fetches, every forged token is a request from this node to the
// identity provider, and a wait for its answer.
type providerDocuments struct {
	base   http.RoundTripper
	maxAge time.Duration

	mu   sync.Mutex
	docs map[string]providerDocument
}

// providerDocument is one fetched document.
type providerDocument struct {
	fetched time.Time
	header  http.Header
	body    []byte
}

// providerDocumentsKept bounds the documents remembered. A provider has
// two that matter, its configuration and its key set.
const providerDocumentsKept = 8

func newProviderDocuments(base http.RoundTripper, maxAge time.Duration) *providerDocuments {
	return &providerDocuments{base: base, maxAge: maxAge, docs: map[string]providerDocument{}}
}

// RoundTrip implements http.RoundTripper.
func (p *providerDocuments) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet {
		resp, err := p.base.RoundTrip(req)
		if err != nil {
			return nil, ewrap.Wrap(err, "oidc: provider request")
		}

		return resp, nil
	}

	target := req.URL.String()

	if doc, fresh := p.fresh(target); fresh {
		return doc.response(req), nil
	}

	resp, err := p.base.RoundTrip(req)
	if err != nil {
		return nil, ewrap.Wrap(err, "oidc: fetch provider document")
	}

	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, oidcDocumentLimit+1))
	if err != nil {
		return nil, ewrap.Wrap(err, "oidc: read provider document")
	}

	if len(body) > oidcDocumentLimit {
		return nil, errProviderDocumentTooLarge
	}

	doc := providerDocument{fetched: time.Now(), header: resp.Header.Clone(), body: body}

	if resp.StatusCode == http.StatusOK {
		p.keep(target, doc)
	}

	answer := doc.response(req)

	answer.Status, answer.StatusCode = resp.Status, resp.StatusCode

	return answer, nil
}

// fresh returns the document kept for target when it is young enough to
// answer with.
func (p *providerDocuments) fresh(target string) (providerDocument, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	doc, kept := p.docs[target]

	return doc, kept && time.Since(doc.fetched) < p.maxAge
}

func (p *providerDocuments) keep(target string, doc providerDocument) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if len(p.docs) >= providerDocumentsKept {
		clear(p.docs)
	}

	p.docs[target] = doc
}

// response builds a 200 answer to req from the document.
func (d providerDocument) response(req *http.Request) *http.Response {
	return &http.Response{
		Status:        http.StatusText(http.StatusOK),
		StatusCode:    http.StatusOK,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        d.header.Clone(),
		Body:          io.NopCloser(bytes.NewReader(d.body)),
		ContentLength: int64(len(d.body)),
		Request:       req,
	}
}

// verifiedTokens remembers the tokens that verified, by their SHA-256,
// with the identity each stands for.
//
// A client sends the same token with every request until it expires, and
// checking its signature costs tens of microseconds of CPU each time. A
// token is remembered until it expires or for ttl, whichever is shorter:
// the ceiling is how long a key the provider has withdrawn keeps being
// honoured. A token that fails is not remembered.
type verifiedTokens struct {
	ttl  time.Duration
	size int

	mu     sync.Mutex
	tokens map[[sha256.Size]byte]verifiedToken
}

type verifiedToken struct {
	identity httpauth.Identity
	until    time.Time
}

func newVerifiedTokens(ttl time.Duration, size int) *verifiedTokens {
	return &verifiedTokens{ttl: ttl, size: size, tokens: map[[sha256.Size]byte]verifiedToken{}}
}

// get returns the identity of a token that verified and is still within
// its remembered lifetime.
func (v *verifiedTokens) get(raw string, now time.Time) (httpauth.Identity, bool) {
	if v == nil {
		return httpauth.Identity{}, false
	}

	digest := sha256.Sum256([]byte(raw))

	v.mu.Lock()
	defer v.mu.Unlock()

	token, known := v.tokens[digest]
	if !known {
		return httpauth.Identity{}, false
	}

	if !now.Before(token.until) {
		delete(v.tokens, digest)

		return httpauth.Identity{}, false
	}

	return token.identity, true
}

// put remembers a token that verified.
func (v *verifiedTokens) put(raw string, identity httpauth.Identity, expiry, now time.Time) {
	if v == nil {
		return
	}

	until := now.Add(v.ttl)
	if !expiry.IsZero() && expiry.Before(until) {
		until = expiry
	}

	if !until.After(now) {
		return
	}

	digest := sha256.Sum256([]byte(raw))

	v.mu.Lock()
	defer v.mu.Unlock()

	if len(v.tokens) >= v.size {
		v.makeRoom(now)
	}

	v.tokens[digest] = verifiedToken{identity: identity, until: until}
}

// makeRoom drops what has expired and, when that frees nothing, drops
// everything: the entries are a saving, never a record, and the memory
// must stay bounded whatever is presented. The caller holds mu.
func (v *verifiedTokens) makeRoom(now time.Time) {
	for digest, token := range v.tokens {
		if !now.Before(token.until) {
			delete(v.tokens, digest)
		}
	}

	if len(v.tokens) >= v.size {
		clear(v.tokens)
	}
}

// len returns the number of tokens remembered.
func (v *verifiedTokens) len() int {
	v.mu.Lock()
	defer v.mu.Unlock()

	return len(v.tokens)
}
