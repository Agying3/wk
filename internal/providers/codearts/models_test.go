package codearts

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func modelFixture(path string) string {
	switch path {
	case "/agents":
		return `{"agents":[{"agent_id":"fallback","is_primary_agent":true},{"agent_id":"codeagent-selected","agent_name":"CodeAgent","alias":{"alias_zh_cn":"智能体"},"show_in_ide":true}]}`
	case "/detail":
		return `{"gpts":{"models":[{"model_id":"not-the-chat-id","model_name":"AgentModel","model_parameters":{"context_window":128000,"max_tokens":8192}}]}}`
	case "/builtin":
		return `{"builtinModels":[{"model_id":"BuiltinModel","model_name":"内置模型","context_window":64000,"max_tokens":4096}]}`
	case "/benefit":
		return `{"error_code":"0000","result":{"base_url":"https://untrusted.invalid/never-follow","models":[{"model_id":"BenefitModel","model_name":"福利模型","context_window":32000,"max_tokens":2048}]}}`
	}
	return `{}`
}

func assertDiscoverySignature(t *testing.T, r *http.Request) {
	t.Helper()
	body, _ := io.ReadAll(r.Body)
	if r.Method != http.MethodGet || len(body) != 0 {
		t.Error("discovery performed a write or sent a body")
	}
	empty := sha256.Sum256(nil)
	emptyHash := hex.EncodeToString(empty[:])
	if r.Header.Get("X-Security-Token") != "test-security" || r.Header.Get("X-Sdk-Content-Sha256") != emptyHash || r.Header.Get("X-Sdk-Date") != "20261208T010203Z" {
		t.Error("discovery credential/hash/date headers missing")
	}
	agentType := ""
	query := ""
	switch r.URL.Path {
	case "/agents":
		agentType, query = "AgentCenter", "is_primary_agent=true&limit=100&offset=0"
	case "/detail":
		agentType, query = "AgentCenter", "agent_id=codeagent-selected"
	case "/builtin":
		agentType = "PromptCenter"
	case "/benefit":
	default:
		t.Errorf("unexpected discovery endpoint: %s", r.URL.Path)
	}
	if r.Header.Get("Agent-Type") != agentType || r.URL.RawQuery != query {
		t.Error("incorrect source Agent-Type or query")
	}
	names := "content-type;host;x-language;x-sdk-content-sha256;x-sdk-date;x-security-token"
	headers := "content-type:application/json\nhost:" + r.Host + "\nx-language:zh-cn\nx-sdk-content-sha256:" + emptyHash + "\nx-sdk-date:20261208T010203Z\nx-security-token:test-security\n"
	if agentType != "" {
		names = "agent-type;" + names
		headers = "agent-type:" + agentType + "\n" + headers
	}
	canonical := "GET\n" + r.URL.Path + "/\n" + query + "\n" + headers + "\n" + names + "\n" + emptyHash
	canonicalHash := sha256.Sum256([]byte(canonical))
	mac := hmac.New(sha256.New, []byte("test-sk"))
	_, _ = mac.Write([]byte("SDK-HMAC-SHA256\n20261208T010203Z\n" + hex.EncodeToString(canonicalHash[:])))
	expected := "SDK-HMAC-SHA256 Access=test-ak, SignedHeaders=" + names + ", Signature=" + hex.EncodeToString(mac.Sum(nil))
	if r.Header.Get("Authorization") != expected {
		t.Error("discovery signature does not match the final GET query and headers")
	}
}

func TestDiscoverModelsThreeSignedSources(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assertDiscoverySignature(t, r)
		_, _ = io.WriteString(w, modelFixture(r.URL.Path))
	}))
	defer server.Close()
	catalog, err := testClient(t, server, Config{}).DiscoverModels(context.Background(), testCredential(t))
	if err != nil || len(catalog.Sources) != 3 || calls.Load() != 4 {
		t.Fatalf("three-source discovery failed: %v", err)
	}
	for i, expected := range []struct {
		source, id      string
		context, tokens int64
		benefit         bool
	}{
		{SourceAgentCenter, "AgentModel", 128000, 8192, false},
		{SourceBuiltin, "BuiltinModel", 64000, 4096, false},
		{SourceBenefit, "BenefitModel", 32000, 2048, true},
	} {
		source := catalog.Sources[i]
		if !source.Success || source.Source != expected.source || source.ErrorCode != "" || len(source.Models) != 1 {
			t.Fatalf("unexpected source result: %+v", source)
		}
		model := source.Models[0]
		if model.ID != expected.id || model.ContextWindow != expected.context || model.MaxTokens != expected.tokens || model.Benefit != expected.benefit {
			t.Fatalf("incorrect model metadata: %+v", model)
		}
	}
}

func TestDiscoverModelsPartialFailureHasNoAuthoritativeEmpty(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/builtin" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error_code":"TM.000010051","error_msg":"private-refresh-material"}`)
			return
		}
		_, _ = io.WriteString(w, modelFixture(r.URL.Path))
	}))
	defer server.Close()
	catalog, err := testClient(t, server, Config{}).DiscoverModels(context.Background(), testCredential(t))
	if err != nil || len(catalog.Sources) != 3 || !catalog.Sources[0].Success || !catalog.Sources[2].Success {
		t.Fatal("one failed source discarded successful sources")
	}
	failure := catalog.Sources[1]
	if failure.Success || failure.Models != nil || failure.ErrorCode != "TM.000010051" || strings.Contains(fmt.Sprint(catalog), "private-refresh-material") {
		t.Fatal("failed source looked empty or leaked upstream detail")
	}
}

func TestDiscoverModelsEmptySourcesAreAuthoritative(t *testing.T) {
	for _, emptyList := range []bool{true, false} {
		t.Run(fmt.Sprint(emptyList), func(t *testing.T) {
			var detailCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				payload := ""
				switch r.URL.Path {
				case "/agents":
					payload = modelFixture("/agents")
					if emptyList {
						payload = `{"agents":[]}`
					}
				case "/detail":
					detailCalls.Add(1)
					payload = `{"gpts":{"models":[]}}`
				case "/builtin":
					payload = `{"builtinModels":[]}`
				case "/benefit":
					payload = `{"error_code":"0000","result":{"models":[]}}`
				}
				_, _ = io.WriteString(w, payload)
			}))
			defer server.Close()
			catalog, err := testClient(t, server, Config{}).DiscoverModels(context.Background(), testCredential(t))
			if err != nil {
				t.Fatal(err)
			}
			for _, source := range catalog.Sources {
				if !source.Success || source.Models == nil || len(source.Models) != 0 || source.ErrorCode != "" {
					t.Fatal("known empty source was not authoritative")
				}
			}
			if emptyList && detailCalls.Load() != 0 {
				t.Fatal("empty agent list still requested a detail")
			}
		})
	}
}

func TestDiscoverModelsMalformedSourcesFailClosed(t *testing.T) {
	cases := []struct {
		path, payload string
		index         int
	}{
		{"/agents", `{}`, 0},
		{"/agents", `{"agents":null}`, 0},
		{"/detail", `{"gpts":{}}`, 0},
		{"/detail", `{"gpts":{"models":[{"model_name":"../bad-model"}]}}`, 0},
		{"/builtin", `{"builtinModels":null}`, 1},
		{"/builtin", `{"builtinModels":[{"model_id":"safe","max_tokens":-1}]}`, 1},
		{"/builtin", `{"builtinModels":[{"model_id":"safe"},{"model_id":"SAFE"}]}`, 1},
		{"/builtin", `{"builtinModels":[]} {"extra":true}`, 1},
		{"/benefit", `{"result":{"models":[]}}`, 2},
		{"/benefit", `{"error_code":"0000","result":{}}`, 2},
		{"/benefit", `{"error_code":"0000","result":{"models":[{"model_id":"codearts/injected"}]}}`, 2},
	}
	for _, item := range cases {
		t.Run(item.path+item.payload, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				payload := modelFixture(r.URL.Path)
				if r.URL.Path == item.path {
					payload = item.payload
				}
				_, _ = io.WriteString(w, payload)
			}))
			defer server.Close()
			catalog, err := testClient(t, server, Config{}).DiscoverModels(context.Background(), testCredential(t))
			if err != nil {
				t.Fatal("partial failure should retain other sources")
			}
			failed := catalog.Sources[item.index]
			if failed.Success || failed.Models != nil || failed.ErrorCode != string(KindProtocol) {
				t.Fatalf("unknown structure became authoritative: %+v", failed)
			}
		})
	}
}

func TestDiscoverModelsAllFailuresReturnSafeError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error_code":"private-token-not-a-code","error_msg":"private-refresh-material"}`)
	}))
	defer server.Close()
	catalog, err := testClient(t, server, Config{}).DiscoverModels(context.Background(), testCredential(t))
	if err == nil || Classify(err).Action == ActionRefresh || strings.Contains(err.Error(), "private-") {
		t.Fatal("all-failed discovery lost its safe error")
	}
	for _, source := range catalog.Sources {
		if source.Success || source.Models != nil || source.ErrorCode != string(KindUpstream) {
			t.Fatal("failed source was incorrectly published")
		}
	}
}

func TestDiscoverModelsRejectsRedirectsAndExternalOverrides(t *testing.T) {
	var escaped atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { escaped.Add(1) }))
	defer target.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/capture", http.StatusFound)
	}))
	defer server.Close()
	catalog, err := testClient(t, server, Config{}).DiscoverModels(context.Background(), testCredential(t))
	if err == nil || escaped.Load() != 0 {
		t.Fatal("discovery followed a credential-bearing redirect")
	}
	for _, source := range catalog.Sources {
		if source.Success {
			t.Fatal("redirect was accepted as an empty source")
		}
	}
	for _, endpoints := range []Endpoints{
		{AgentListURL: "https://external.invalid/agents"}, {AgentDetailURL: "https://external.invalid/detail"},
		{BuiltinModelsURL: "https://external.invalid/builtin"}, {BenefitConfigURL: "https://external.invalid/config"},
	} {
		if _, err := New(Config{Endpoints: endpoints}); err == nil {
			t.Fatal("non-loopback model override accepted")
		}
	}
}

func TestDiscoverModelsBoundsBodiesAndReadTime(t *testing.T) {
	t.Run("bytes", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, strings.Repeat("x", responseLimit+1))
		}))
		defer server.Close()
		catalog, err := testClient(t, server, Config{}).DiscoverModels(context.Background(), testCredential(t))
		if err == nil {
			t.Fatal("oversized sources accepted")
		}
		for _, source := range catalog.Sources {
			if source.Success || source.ErrorCode != string(KindProtocol) {
				t.Fatal("oversized source became authoritative")
			}
		}
	})
	t.Run("read-time", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}))
		defer server.Close()
		catalog, err := testClient(t, server, Config{PreflightTimeout: 20 * time.Millisecond}).DiscoverModels(context.Background(), testCredential(t))
		if err == nil {
			t.Fatal("stalled model response had no read deadline")
		}
		for _, source := range catalog.Sources {
			if source.Success || source.ErrorCode != string(KindTimeout) {
				t.Fatalf("stalled source not timed out: %+v", source)
			}
		}
	})
}

func TestDiscoverModelsHonorsCancellationAndHeaderDeadline(t *testing.T) {
	t.Run("already-canceled", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
		defer server.Close()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		catalog, err := testClient(t, server, Config{}).DiscoverModels(ctx, testCredential(t))
		if Classify(err).Kind != KindCanceled || calls.Load() != 0 {
			t.Fatal("canceled discovery sent a request")
		}
		for _, source := range catalog.Sources {
			if source.Success || source.ErrorCode != string(KindCanceled) {
				t.Fatal("canceled source became authoritative")
			}
		}
	})
	t.Run("waiting-for-headers", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
		defer server.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		_, err := testClient(t, server, Config{}).DiscoverModels(ctx, testCredential(t))
		if Classify(err).Kind != KindTimeout {
			t.Fatalf("header wait ignored caller deadline: %v", err)
		}
	})
}

func TestDiscoverModelsDoesNotCacheAcrossCredentials(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path == "/agents" {
			_, _ = io.WriteString(w, `{"agents":[]}`)
			return
		}
		id := "FirstAccount"
		if r.Header.Get("X-Security-Token") == "other-test-security" {
			id = "SecondAccount"
		}
		if r.URL.Path == "/builtin" {
			_, _ = fmt.Fprintf(w, `{"builtinModels":[{"model_id":%q}]}`, id)
			return
		}
		_, _ = io.WriteString(w, `{"error_code":"0000","result":{"models":[]}}`)
	}))
	defer server.Close()
	client, cred := testClient(t, server, Config{}), testCredential(t)
	first, err := client.DiscoverModels(context.Background(), cred)
	if err != nil {
		t.Fatal(err)
	}
	cred.SecurityToken = "other-test-security"
	second, err := client.DiscoverModels(context.Background(), cred)
	if err != nil || calls.Load() != 6 || first.Sources[1].Models[0].ID != "FirstAccount" || second.Sources[1].Models[0].ID != "SecondAccount" {
		t.Fatal("model catalog leaked across account credentials")
	}
}
