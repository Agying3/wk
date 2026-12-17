package codearts

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestModelDiscoveryPacesEachSignedRequest(t *testing.T) {
	var calls, waits atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) > waits.Load() {
			t.Error("unpaced request")
		}
		assertDiscoverySignature(t, r)
		_, _ = io.WriteString(w, modelFixture(r.URL.Path))
	}))
	defer s.Close()
	client := testClient(t, s, Config{BeforeModelRequest: func(context.Context) error { waits.Add(1); return nil }})
	if _, err := client.DiscoverModels(t.Context(), testCredential(t)); err != nil || waits.Load() != 4 || calls.Load() != 4 {
		t.Fatalf("catalog calls=%d waits=%d err=%v", calls.Load(), waits.Load(), err)
	}
	denied := testClient(t, s, Config{BeforeModelRequest: func(context.Context) error { return context.Canceled }})
	if _, err := denied.DiscoverModels(t.Context(), testCredential(t)); err == nil || calls.Load() != 4 {
		t.Fatal("rejected catalog reached transport")
	}
}
