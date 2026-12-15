package codearts

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestModelCapabilitiesUseOnlyExplicitMetadata(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/detail":
			_, _ = io.WriteString(w, `{"gpts":{"models":[{"model_name":"vision-name-but-unknown","model_parameters":{"max_tokens":1000}},{"model_name":"text-name-but-explicit-images","model_parameters":{"supports_images":true,"max_tokens":2000}}]}}`)
		case "/builtin":
			_, _ = io.WriteString(w, `{"builtinModels":[{"model_id":"vision-name-explicit-false","supports_images":false,"max_tokens":4096}]}`)
		default:
			_, _ = io.WriteString(w, modelFixture(r.URL.Path))
		}
	}))
	defer s.Close()
	catalog, err := testClient(t, s, Config{}).DiscoverModels(context.Background(), testCredential(t))
	if err != nil {
		t.Fatal(err)
	}
	models := map[string]ModelInfo{}
	for _, source := range catalog.Sources {
		for _, model := range source.Models {
			models[model.ID] = model
		}
	}
	if models["vision-name-but-unknown"].Capabilities.Images.State != CapabilityUnknown || models["text-name-but-explicit-images"].Capabilities.Images.State != CapabilitySupported || models["vision-name-explicit-false"].Capabilities.Images.State != CapabilityUnsupported {
		t.Fatal("capability inferred from name or explicit false lost")
	}
	for _, model := range models {
		if model.Capabilities.Tools.State != CapabilityUnknown || model.Capabilities.Audio.State != CapabilityUnknown || model.Capabilities.Video.State != CapabilityUnknown || model.Capabilities.Files.State != CapabilityUnknown || model.Capabilities.StructuredOutput.State != CapabilityUnknown || model.Capabilities.Reasoning.State != CapabilityUnknown || !model.MetadataObservedAt.Equal(testNow) {
			t.Fatal("unverified capability invented")
		}
	}
	if models["vision-name-explicit-false"].MaxTokens != 4096 {
		t.Fatal("upstream output limit lost")
	}
}

const pricingFixture = `[{"ratio":"0.05","ratio_display":"0.18x","time_slot_id":"default"},{"ratio":"0.025","ratio_display":"0.09x","time_slot_id":"off_peak"}]`
const slotsFixture = `{"default":{"schedule":null,"duration":null},"off_peak":{"timezone":"Asia/Shanghai","schedule":"0 0 21 * * *","duration":11,"timeunit":"hour"}}`

func TestModelPricingCrossDayUsesDisplayAndActualTimeSlot(t *testing.T) {
	for _, tc := range []struct{ at, expected string }{
		{"2026-12-10T12:59:59Z", "0.18x"}, {"2026-12-10T13:00:00Z", "0.09x"}, {"2026-12-10T23:59:59Z", "0.09x"}, {"2026-12-11T00:00:00Z", "0.18x"},
	} {
		at, _ := time.Parse(time.RFC3339, tc.at)
		pricing, err := parseModelPricing(json.RawMessage(pricingFixture), json.RawMessage(slotsFixture), at)
		if err != nil || !pricing.CurrentRateConfirmed || pricing.CurrentRatioDisplay != tc.expected || pricing.Credit[0].Ratio != "0.05" {
			t.Fatalf("cross-day pricing incorrect: %+v %v", pricing, err)
		}
	}
}

func TestModelPricingUnknownSchedulesNeverFallBackToFirstTier(t *testing.T) {
	for _, slots := range []string{
		`{}`,
		`{"default":{"schedule":null,"duration":null},"off_peak":{"timezone":"Asia/Shanghai","schedule":"0 0 21 * * MON","duration":11,"timeunit":"hour"}}`,
		`{"default":{},"off_peak":{"timezone":"Asia/Shanghai","schedule":"0 0 21 * * *","duration":11,"timeunit":"hour"}}`,
		`{"default":{"schedule":null,"duration":null},"off_peak":{"timezone":"Unknown/Private","schedule":"0 0 21 * * *","duration":11,"timeunit":"hour"}}`,
		`{"default":{"schedule":null,"duration":null},"off_peak":{"timezone":"Asia/Shanghai","schedule":"0 0 21 * * *","duration":11,"timeunit":"day"}}`,
	} {
		p, err := parseModelPricing(json.RawMessage(pricingFixture), json.RawMessage(slots), testNow)
		if err != nil || p.CurrentRateConfirmed || p.CurrentRatioDisplay != "" {
			t.Fatal("uninterpreted time rule falsely selected a rate")
		}
	}
	p, err := parseModelPricing(json.RawMessage(`[{"ratio":"0.05"}]`), nil, testNow)
	if err != nil || p.CurrentRateConfirmed {
		t.Fatal("ratio was invented as display multiplier")
	}
}

func TestModelPricingHonorsSourceTimezone(t *testing.T) {
	at, _ := time.Parse(time.RFC3339, "2026-12-10T13:00:00Z")
	for _, tc := range []struct {
		timezone string
		active   bool
	}{{"Asia/Shanghai", true}, {"UTC", false}} {
		slot := ModelTimeSlot{Timezone: tc.timezone, Schedule: stringPointer("0 0 21 * * *"), Duration: floatPointer(11), TimeUnit: "hour"}
		active, known := timeSlotActive(slot, at)
		if !known || active != tc.active {
			t.Fatal("source timezone ignored")
		}
	}
}

func stringPointer(value string) *string  { return &value }
func floatPointer(value float64) *float64 { return &value }

func TestModelMetadataMalformedFailsOnlyItsSource(t *testing.T) {
	for _, payload := range []string{
		`{"builtinModels":[{"model_id":"valid","supports_images":"true"}]}`,
		`{"builtinModels":[{"model_id":"valid","credit":{}}]}`,
		`{"builtinModels":[{"model_id":"valid","credit":[{"ratio_display":"private\nmessage"}]}]}`,
	} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/builtin" {
				_, _ = io.WriteString(w, payload)
			} else {
				_, _ = io.WriteString(w, modelFixture(r.URL.Path))
			}
		}))
		catalog, err := testClient(t, s, Config{}).DiscoverModels(context.Background(), testCredential(t))
		s.Close()
		if err != nil || catalog.Sources[1].Success || catalog.Sources[1].Models != nil || !catalog.Sources[0].Success || !catalog.Sources[2].Success {
			t.Fatal("metadata failure erased other sources or looked empty")
		}
	}
}

func TestModelMergeAndCloneDoNotAliasSnapshots(t *testing.T) {
	p, err := parseModelPricing(json.RawMessage(pricingFixture), json.RawMessage(slotsFixture), testNow)
	if err != nil {
		t.Fatal(err)
	}
	p.Source = SourceBuiltin
	supported, _ := modelCapabilities(SourceBuiltin, testNow, json.RawMessage("true"))
	unsupported, _ := modelCapabilities(SourceBenefit, testNow, json.RawMessage("false"))
	original := ModelInfo{ID: "model", Name: "model", MaxTokens: 8192, Capabilities: supported, Pricing: p}
	next := ModelInfo{ID: "model", Name: "Rich name", MaxTokens: 4096, Benefit: true, Capabilities: unsupported}
	merged := MergeModelInfo(original, next)
	if !merged.Benefit || merged.MaxTokens != 4096 || merged.Name != "Rich name" || merged.Capabilities.Images.State != CapabilityUnknown || merged.Capabilities.Images.Source != "conflicting_metadata" {
		t.Fatal("merge lost routing or contradictory evidence")
	}
	clones := CloneModelInfos([]ModelInfo{merged})
	clones[0].Pricing.Credit[0].RatioDisplay = "changed"
	*clones[0].Pricing.Credit[0].TimeSlotID = "changed"
	slot := clones[0].Pricing.TimeSlots["off_peak"]
	*slot.Schedule = "changed"
	*slot.Duration = 1
	clones[0].Pricing.TimeSlots["new"] = slot
	if original.Pricing.Credit[0].RatioDisplay != "0.18x" || *original.Pricing.Credit[0].TimeSlotID != "default" || *original.Pricing.TimeSlots["off_peak"].Schedule != "0 0 21 * * *" || *merged.Pricing.TimeSlots["off_peak"].Duration != 11 || len(merged.Pricing.TimeSlots) != 2 {
		t.Fatal("nested metadata aliases another account snapshot")
	}
	if CloneModelInfos(nil) != nil {
		t.Fatal("nil source lost")
	}
}
