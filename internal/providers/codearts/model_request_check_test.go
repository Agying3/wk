package codearts

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type modelRequestRoundTripper func(*http.Request) (*http.Response, error)

func (f modelRequestRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestModelRequestCheckRunsAfterPacingBeforeSigning(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var unblockOnce sync.Once
	unblock := func() { unblockOnce.Do(func() { close(release) }) }
	defer unblock()
	var calls atomic.Int32
	client, err := New(Config{HTTPClient: &http.Client{Transport: modelRequestRoundTripper(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, errors.New("unexpected model transport")
	})}, BeforeModelRequest: func(ctx context.Context) error {
		close(entered)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	denied := errors.New("model authority changed")
	var checks atomic.Int32
	ctx := WithModelRequestCheck(t.Context(), func(context.Context) error { checks.Add(1); return denied })
	done := make(chan error, 1)
	go func() {
		// Empty signing credentials prove that rejection precedes signing.
		_, err := client.getModelSource(ctx, "http://127.0.0.1/catalog", "", nil, Credential{})
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("model request did not reach pacing")
	}
	if checks.Load() != 0 || calls.Load() != 0 {
		t.Fatal("authority check or transport ran before pacing completed")
	}
	unblock()
	select {
	case err := <-done:
		if !errors.Is(err, denied) || checks.Load() != 1 || calls.Load() != 0 {
			t.Fatal("authority rejection did not precede signing and transport")
		}
	case <-time.After(time.Second):
		t.Fatal("model request did not finish")
	}
}

func TestModelRequestCheckRechecksAgentDetailAfterPacing(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var unblockOnce sync.Once
	unblock := func() { unblockOnce.Do(func() { close(release) }) }
	defer unblock()
	var calls, waits, checks atomic.Int32
	var revoked atomic.Bool
	client, err := New(Config{
		HTTPClient: &http.Client{Transport: modelRequestRoundTripper(func(request *http.Request) (*http.Response, error) {
			calls.Add(1)
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(modelFixture(request.URL.Path))), Request: request}, nil
		})},
		Endpoints: Endpoints{AgentListURL: "http://127.0.0.1/agents", AgentDetailURL: "http://127.0.0.1/detail"},
		BeforeModelRequest: func(ctx context.Context) error {
			if waits.Add(1) == 1 {
				return nil
			}
			close(entered)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	denied := errors.New("model authority changed")
	ctx := WithModelRequestCheck(t.Context(), func(context.Context) error {
		checks.Add(1)
		if revoked.Load() {
			return denied
		}
		return nil
	})
	done := make(chan error, 1)
	credential := testCredential(t)
	go func() { _, err := client.discoverAgentModels(ctx, credential); done <- err }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("agent detail did not reach pacing")
	}
	if calls.Load() != 1 || checks.Load() != 1 {
		t.Fatal("agent list was not the only admitted request")
	}
	revoked.Store(true)
	unblock()
	select {
	case err := <-done:
		if !errors.Is(err, denied) || calls.Load() != 1 || checks.Load() != 2 {
			t.Fatal("agent detail used the authority granted to its earlier list request")
		}
	case <-time.After(time.Second):
		t.Fatal("revoked agent detail did not finish")
	}
}
