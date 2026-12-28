// Package freshconn lets an HTTP server shut down without waiting for
// the connections that never sent it anything.
//
// A graceful shutdown waits for the requests in progress. A connection
// that was accepted and has not sent a byte holds no request, yet the
// server library keeps it for five seconds from the moment it was
// accepted before it will close it, in case a request is on its way. An
// HTTP client opens such connections all the time: it dials one for a
// request, another connection becomes free first, and the dialed one
// goes to the pool unused. A node that shuts down then waits up to five
// seconds for a peer that will never send anything.
//
// A Tracker follows the connections of one server and, once the server
// has started shutting down, closes the ones that are still silent after
// a short grace.
package freshconn

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"time"

	fiber "github.com/gofiber/fiber/v3"
	"github.com/valyala/fasthttp"
)

// Grace is how long a shutdown leaves a silent connection alone. A
// request that was already on its way when the shutdown began has
// reached the server by then and is served like any other.
const Grace = 100 * time.Millisecond

// Tracker knows which connections of a server have not sent anything.
type Tracker struct {
	// silent mirrors len(conns), so that the state changes of a busy
	// connection, two per request, cost one atomic load while no
	// connection is waiting to send its first byte.
	silent atomic.Int64

	mu    sync.Mutex
	conns map[net.Conn]struct{}
}

// Attach returns a tracker that follows the connections of app. Call it
// before the app listens.
func Attach(app *fiber.App) *Tracker {
	tracker := &Tracker{conns: make(map[net.Conn]struct{})}

	app.Server().ConnState = tracker.observe

	return tracker
}

// Shutdown shuts app down gracefully: requests in progress finish,
// within ctx. Connections that have sent nothing by the time Grace has
// passed are closed, since there is nothing of theirs to finish.
func (t *Tracker) Shutdown(ctx context.Context, app *fiber.App) error {
	timer := time.AfterFunc(Grace, t.closeSilent)
	defer timer.Stop()

	return app.ShutdownWithContext(ctx)
}

// observe records a connection when it is accepted and forgets it at its
// first byte, or when it closes.
func (t *Tracker) observe(conn net.Conn, state fasthttp.ConnState) {
	if state == fasthttp.StateNew {
		t.mu.Lock()

		t.conns[conn] = struct{}{}
		t.silent.Store(int64(len(t.conns)))

		t.mu.Unlock()

		return
	}

	if t.silent.Load() == 0 {
		return
	}

	t.mu.Lock()

	delete(t.conns, conn)
	t.silent.Store(int64(len(t.conns)))

	t.mu.Unlock()
}

// closeSilent closes the connections that have not sent anything.
func (t *Tracker) closeSilent() {
	t.mu.Lock()

	silent := make([]net.Conn, 0, len(t.conns))
	for conn := range t.conns {
		silent = append(silent, conn)
	}

	t.mu.Unlock()

	// Closed outside the lock: the server reports each close back
	// through observe.
	for _, conn := range silent {
		_ = conn.Close()
	}
}
