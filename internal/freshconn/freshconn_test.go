package freshconn

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	fiber "github.com/gofiber/fiber/v3"
)

// slowHandlerTime is how long the test handler takes: well past Grace,
// so a request in progress is still running when silent connections are
// closed.
const slowHandlerTime = 4 * Grace

// serve starts an app with one slow route on a loopback port and returns
// it with its tracker and address.
func serve(t *testing.T) (*fiber.App, *Tracker, string) {
	t.Helper()

	app := fiber.New()
	tracker := Attach(app)

	app.Get("/slow", func(c fiber.Ctx) error {
		time.Sleep(slowHandlerTime)

		return c.SendString("done")
	})

	var listenCfg net.ListenConfig

	ln, err := listenCfg.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	go func() { _ = app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true}) }()

	t.Cleanup(func() { _ = app.ShutdownWithContext(context.Background()) })

	return app, tracker, ln.Addr().String()
}

// A connection that never sends anything is closed by the shutdown, and
// the shutdown does not wait for it.
func TestShutdown_ClosesAConnectionThatSentNothing(t *testing.T) {
	t.Parallel()

	app, tracker, addr := serve(t)

	var dialer net.Dialer

	silent, err := dialer.DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}

	defer func() { _ = silent.Close() }()

	time.Sleep(Grace / 2) // let the server accept it

	start := time.Now()

	err = tracker.Shutdown(context.Background(), app)
	if err != nil {
		t.Fatalf("shutdown: %v", err)
	}

	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("shutdown took %v with only a silent connection open", elapsed)
	}

	// The server closed its end: a read reports the end of the stream.
	_ = silent.SetReadDeadline(time.Now().Add(time.Second))

	_, err = silent.Read(make([]byte, 1))
	if !errors.Is(err, io.EOF) {
		t.Fatalf("read on the silent connection after the shutdown: %v, want it closed by the server", err)
	}
}

// A request in progress is not a silent connection. The shutdown waits
// for it and the client gets its answer, however much longer than the
// grace the handler takes.
func TestShutdown_LetsARequestInProgressFinish(t *testing.T) {
	t.Parallel()

	app, tracker, addr := serve(t)

	type answer struct {
		status int
		body   string
		err    error
	}

	answered := make(chan answer, 1)

	go func() {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+addr+"/slow", nil)
		if err != nil {
			answered <- answer{err: err}

			return
		}

		resp, err := (&http.Client{}).Do(req)
		if err != nil {
			answered <- answer{err: err}

			return
		}

		defer func() { _ = resp.Body.Close() }()

		body, err := io.ReadAll(resp.Body)
		answered <- answer{status: resp.StatusCode, body: string(body), err: err}
	}()

	time.Sleep(Grace / 2) // the request is in the handler by now

	err := tracker.Shutdown(context.Background(), app)
	if err != nil {
		t.Fatalf("shutdown: %v", err)
	}

	got := <-answered
	if got.err != nil || got.status != http.StatusOK || got.body != "done" {
		t.Fatalf("the request in progress got %d %q, %v; want its full answer", got.status, got.body, got.err)
	}
}

// A connection is silent only until its first byte. Once it has served a
// request, the tracker has forgotten it, and the steady state of a busy
// server holds nothing.
func TestTracker_ForgetsAConnectionAtItsFirstRequest(t *testing.T) {
	t.Parallel()

	app := fiber.New()
	tracker := Attach(app)

	app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })

	var listenCfg net.ListenConfig

	ln, err := listenCfg.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	go func() { _ = app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true}) }()

	t.Cleanup(func() { _ = app.ShutdownWithContext(context.Background()) })

	client := &http.Client{}
	defer client.CloseIdleConnections()

	for range 3 {
		req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+ln.Addr().String()+"/", nil)
		if reqErr != nil {
			t.Fatalf("build request: %v", reqErr)
		}

		resp, doErr := client.Do(req)
		if doErr != nil {
			t.Fatalf("request: %v", doErr)
		}

		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}

	if silent := tracker.silent.Load(); silent != 0 {
		t.Fatalf("the tracker holds %d silent connections after three served requests, want none", silent)
	}
}
