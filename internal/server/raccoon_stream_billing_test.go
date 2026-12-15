package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/provider"
	rc "workbuddy2api/internal/providers/raccoon"
)

func TestRaccoonErrorFrameBillingSettlement(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, late := range []bool{false, true} {
			for _, cost := range []struct {
				name, usage string
				points      float64
				unknown     int
			}{
				{"positive", `,"usage":{"credit":2.5}`, 2.5, 0},
				{"zero", `,"usage":{"credit":0}`, 0, 0},
				{"missing", "", 0, 1},
				{"invalid", `,"usage":{"credit":-1}`, 0, 1},
			} {
				t.Run(fmt.Sprintf("stream=%t/late=%t/%s", stream, late, cost.name), func(t *testing.T) {
					rt := testRaccoon()
					id, err := rt.Import(t.Context(), fakeRaccoon("billing"), "", "")
					if err != nil {
						t.Fatal(err)
					}
					if err = rt.Control(t.Context(), id, "enable", ""); err != nil {
						t.Fatal(err)
					}
					calls := 0
					rt.Transport = func(context.Context, string, string) (*http.Client, error) {
						return &http.Client{Transport: raccoonStub(func(r *http.Request) (*http.Response, error) {
							body := `{"data":{"categories":[{"models":[{"name":"demo","billing_effective_multiplier":1}]}]}}`
							if r.URL.Path == rc.ChatPath {
								calls++
								body = ""
								if late {
									body = "data: " + `{"model":"demo","choices":[{"delta":{"content":"ok"}}]}` + "\n\n"
								}
								body += "data: " + `{"error":{"code":"user_model_rate_limited","message":"private-marker"}` + cost.usage + "}\n\n"
								// Scanner can buffer this entire suffix. It must never affect billing.
								body += "data: " + `{"model":"demo","usage":{"credit":99}}` + "\n\ndata: [DONE]\n\n"
							}
							return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
						})}, nil
					}
					if err = rt.Refresh(t.Context(), id, "models", false); err != nil {
						t.Fatal(err)
					}
					gs, err := groups.New(t.TempDir())
					if err != nil {
						t.Fatal(err)
					}
					if err = gs.ChangeAccountGroups(provider.GroupKey(provider.Raccoon, id), provider.Raccoon, groups.RegionCN, []string{"default"}, "replace"); err != nil {
						t.Fatal(err)
					}
					key, err := gs.CreateKeyWithProviders("billing", "default", []string{provider.Raccoon})
					if err != nil {
						t.Fatal(err)
					}
					h := newTestHandler(t, Config{APIKey: testAPIKey, Groups: gs, Raccoon: rt, RaccoonEnabled: true})
					w := codeArtsRequest(h, "POST", "/v1/chat/completions", key.Key, fmt.Sprintf(`{"model":"raccoon/demo","stream":%t,"messages":[{"role":"user","content":"hi"}]}`, stream))
					if strings.Contains(w.Body.String(), "private-marker") || !strings.Contains(w.Body.String(), "model_rate_limited") {
						t.Fatalf("error not sanitized: %s", w.Body.String())
					}
					a, err := rt.Get(t.Context(), id)
					if err != nil {
						t.Fatal(err)
					}
					if calls != 1 || a.Spent != cost.points || a.UnknownCharges != cost.unknown || a.ChargeRevision != 1 || a.InFlight() != 0 {
						t.Fatalf("calls=%d spent=%v unknown=%d revision=%d inflight=%d", calls, a.Spent, a.UnknownCharges, a.ChargeRevision, a.InFlight())
					}
				})
			}
		}
	}
}

func TestRaccoonBillingStopsAtConsumedFrame(t *testing.T) {
	first := "data: " + `{"model":"demo","usage":{"credit":3},"choices":[]}` + "\n\n"
	st := &chatStat{creditSource: "unknown"}
	s, err := newRaccoonBillingStream(strings.NewReader(first+"data: "+`{"model":"demo","usage":{"credit":99}}`+"\n\n"), "demo", st)
	if err != nil {
		t.Fatal(err)
	}
	// A downstream cancellation can stop without requesting the next frame.
	// Even though bufio.Scanner has read ahead, only the first frame is billed.
	if st.creditsConsumed != 3 || st.creditSource != "upstream" {
		t.Fatal("first-frame charge lost")
	}
	p := make([]byte, 1)
	if _, err = s.Read(p); err != nil {
		t.Fatal(err)
	}
	if st.creditsConsumed != 3 {
		t.Fatal("read-ahead contaminated charge")
	}
}

func TestRaccoonLateErrorCreditPrecedence(t *testing.T) {
	for _, tc := range []struct {
		usage string
		want  float64
	}{
		{"", 3},
		{`,"usage":{"credit":-1}`, 3},
		{`,"usage":{"credit":0}`, 0},
		{`,"usage":{"credit":2}`, 2},
	} {
		st := &chatStat{creditSource: "unknown"}
		body := "data: " + `{"model":"demo","usage":{"credit":3},"choices":[]}` + "\n\ndata: " + `{"error":{"message":"private-marker"}` + tc.usage + "}\n\n"
		s, err := newRaccoonBillingStream(strings.NewReader(body), "demo", st)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = io.Copy(io.Discard, s); err != nil {
			t.Fatal(err)
		}
		if s.Failure == nil || st.creditsConsumed != tc.want || st.creditSource != "upstream" {
			t.Fatalf("usage=%s credit=%v source=%s", tc.usage, st.creditsConsumed, st.creditSource)
		}
	}
}
