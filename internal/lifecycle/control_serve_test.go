package lifecycle

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
)

type failedControlListener struct {
	failure error
	closed  atomic.Int32
}

func (l *failedControlListener) Accept() (net.Conn, error) { return nil, l.failure }
func (l *failedControlListener) Close() error              { l.closed.Add(1); return nil }
func (l *failedControlListener) Addr() net.Addr {
	return &net.UnixAddr{Name: "synthetic-control", Net: "unix"}
}

func TestControlServeFailureIsObservableAndJoined(t *testing.T) {
	failure := errors.New("injected control accept failure")
	l := &failedControlListener{failure: failure}
	srv, done := serveControl(l, http.NotFoundHandler())
	if err := <-done; !errors.Is(err, failure) {
		t.Fatalf("control failure was discarded: %v", err)
	}
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if l.closed.Load() != 1 {
		t.Fatalf("listener closed %d times", l.closed.Load())
	}
	if _, open := <-done; open {
		t.Fatal("control completion channel not closed")
	}
}
