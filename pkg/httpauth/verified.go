package httpauth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"runtime"
	"sync"
	"sync/atomic"

	"golang.org/x/crypto/bcrypt"
)

// verifiedPasswords remembers which Basic passwords have passed bcrypt.
//
// bcrypt is slow by design, tens of milliseconds of CPU at the usual
// cost, so that guessing a password is expensive. Paid on every request
// it also caps a caller that holds the password at a few dozen requests
// a second per core, which is the wrong price for a cache. So the first
// request of a caller pays it, and the ones after are recognized by a
// keyed digest of what they present.
//
// What is kept is HMAC-SHA-256 of the username and password under a key
// drawn at random when the process starts and never stored: one entry
// per configured username, and only for a password that was verified.
// A wrong password is never remembered and always goes through bcrypt.
type verifiedPasswords struct {
	key [sha256.Size]byte

	mu     sync.RWMutex
	byUser map[string][sha256.Size]byte

	// slots bounds the bcrypt comparisons running at once. A stream of
	// wrong passwords is a way to burn CPU; holding it to a share of
	// the processors leaves the rest to serve the cache.
	slots chan struct{}
	// compares counts the bcrypt comparisons made.
	compares atomic.Int64
}

func newVerifiedPasswords() *verifiedPasswords {
	const share = 2 // bcrypt may take one processor in two

	v := &verifiedPasswords{
		byUser: map[string][sha256.Size]byte{},
		slots:  make(chan struct{}, max(1, runtime.GOMAXPROCS(0)/share)),
	}

	// crypto/rand.Read does not fail.
	_, _ = rand.Read(v.key[:])

	return v
}

// digest is what is remembered of a username and password. The two are
// joined the way they travel, with a colon, which a username cannot
// contain; entries are looked up by username anyway, so two passwords
// are only ever compared under the same name.
func (v *verifiedPasswords) digest(username, password string) [sha256.Size]byte {
	mac := hmac.New(sha256.New, v.key[:])

	mac.Write([]byte(username))
	mac.Write([]byte{':'})
	mac.Write([]byte(password))

	var out [sha256.Size]byte

	mac.Sum(out[:0])

	return out
}

// recognizes reports whether this password passed bcrypt for username
// before.
func (v *verifiedPasswords) recognizes(username, password string) bool {
	v.mu.RLock()

	known, ok := v.byUser[username]

	v.mu.RUnlock()

	if !ok {
		return false
	}

	presented := v.digest(username, password)

	return hmac.Equal(known[:], presented[:])
}

// compare runs bcrypt, waiting for one of the slots.
func (v *verifiedPasswords) compare(hash []byte, password string) bool {
	v.slots <- struct{}{}

	defer func() { <-v.slots }()

	v.compares.Add(1)

	return bcrypt.CompareHashAndPassword(hash, []byte(password)) == nil
}

// remember records that password passed bcrypt for username.
func (v *verifiedPasswords) remember(username, password string) {
	verified := v.digest(username, password)

	v.mu.Lock()

	v.byUser[username] = verified

	v.mu.Unlock()
}

// Prepared returns the policy ready to serve requests: with the memory
// of verified Basic passwords that every copy made of it afterwards
// shares. The loaders return prepared policies and Middleware prepares
// the one it is given, so calling it matters only to code that builds a
// Policy by hand and calls Verify directly, or that wants several
// middlewares to share one memory.
func (p Policy) Prepared() Policy {
	prepared := p

	if prepared.verified == nil && len(prepared.BasicIdentities) > 0 {
		prepared.verified = newVerifiedPasswords()
	}

	return prepared
}
