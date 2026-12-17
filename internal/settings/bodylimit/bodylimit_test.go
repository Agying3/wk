package bodylimit

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestConfigMB(t *testing.T) {
	for _, tc := range []struct {
		name    string
		value   int
		want    int
		wantErr string
	}{
		{name: "default", value: 0, want: 8},
		{name: "minimum", value: 1, want: 1},
		{name: "existing default", value: 8, want: 8},
		{name: "maximum", value: 128, want: 128},
		{name: "negative", value: -1, wantErr: "max_request_body_mb must be 1-128, got -1"},
		{name: "above maximum", value: 129, wantErr: "max_request_body_mb must be 1-128, got 129"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ConfigMB(tc.value)
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("ConfigMB(%d) error = %v, want %q", tc.value, err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("ConfigMB(%d) = (%d, %v), want (%d, nil)", tc.value, got, err, tc.want)
			}
		})
	}
	maxInt := int(^uint(0) >> 1)
	for _, value := range []int{maxInt, -maxInt - 1} {
		if _, err := ConfigMB(value); err == nil {
			t.Errorf("ConfigMB(%d) accepted an extreme out-of-range value", value)
		}
	}
}

func TestSelect(t *testing.T) {
	current, legacy, zero, invalid := 16, 32, 0, -1
	for _, tc := range []struct {
		name   string
		mb     *int
		legacy *int
		want   *int
	}{
		{name: "omitted"},
		{name: "current only", mb: &current, want: &current},
		{name: "legacy only", legacy: &legacy, want: &legacy},
		{name: "current wins", mb: &current, legacy: &legacy, want: &current},
		{name: "explicit current zero wins", mb: &zero, legacy: &legacy, want: &zero},
		{name: "explicit legacy zero", legacy: &zero, want: &zero},
		{name: "invalid current still wins", mb: &invalid, legacy: &legacy, want: &invalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Select(tc.mb, tc.legacy); got != tc.want {
				t.Fatalf("Select(%v, %v) = %v, want original pointer %v", tc.mb, tc.legacy, got, tc.want)
			}
		})
	}
	if current != 16 || legacy != 32 || zero != 0 || invalid != -1 {
		t.Fatal("Select changed an input value")
	}
}

func TestValidMB(t *testing.T) {
	for _, tc := range []struct {
		mb   int
		want bool
	}{
		{mb: -1},
		{mb: 0},
		{mb: 1, want: true},
		{mb: 8, want: true},
		{mb: 128, want: true},
		{mb: 129},
	} {
		if got := ValidMB(tc.mb); got != tc.want {
			t.Errorf("ValidMB(%d) = %t, want %t", tc.mb, got, tc.want)
		}
	}
}

func TestLegacyConfigRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want int
	}{
		{name: "absent", raw: `{}`, want: 8},
		{name: "legacy decimal MB", raw: `{"max_request_body_mib":16}`, want: 16},
		{name: "current wins", raw: `{"max_request_body_mb":2,"max_request_body_mib":16}`, want: 2},
		{name: "current zero uses default", raw: `{"max_request_body_mb":0,"max_request_body_mib":16}`, want: 8},
		{name: "null current falls back", raw: `{"max_request_body_mb":null,"max_request_body_mib":16}`, want: 16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var probe struct {
				MB        *int `json:"max_request_body_mb"`
				LegacyMiB *int `json:"max_request_body_mib"`
			}
			if err := json.Unmarshal([]byte(tc.raw), &probe); err != nil {
				t.Fatal(err)
			}
			value := 0
			if selected := Select(probe.MB, probe.LegacyMiB); selected != nil {
				value = *selected
			}
			mb, err := ConfigMB(value)
			if err != nil || mb != tc.want {
				t.Fatalf("selected config = (%d, %v), want (%d, nil)", mb, err, tc.want)
			}
			var doc map[string]any
			if err := json.Unmarshal([]byte(tc.raw), &doc); err != nil {
				t.Fatal(err)
			}
			if !ValidMB(mb) {
				t.Fatalf("normalized MB %d is invalid", mb)
			}
			Set(doc, mb)
			if got, exists := doc["max_request_body_mib"]; exists {
				t.Fatalf("legacy key retained: %v", got)
			}
			if got := doc["max_request_body_mb"]; got != tc.want {
				t.Fatalf("persisted MB = %v, want %d", got, tc.want)
			}
			if got := Bytes(mb); got != tc.want*1_000_000 {
				t.Fatalf("bytes = %d, want %d decimal bytes", got, tc.want*1_000_000)
			}
		})
	}
}

func TestSetPreservesOtherFields(t *testing.T) {
	const raw = `{"max_request_body_mib":64,"max_request_body_mb":32,"schedule":{"enabled":false,"hours":[9,22]},"unknown":{"nested":[1,"retained"]}}`
	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatal(err)
	}
	var want map[string]any
	if err := json.Unmarshal([]byte(raw), &want); err != nil {
		t.Fatal(err)
	}
	want["max_request_body_mb"] = 2
	delete(want, "max_request_body_mib")
	Set(doc, 2)
	if !reflect.DeepEqual(doc, want) {
		t.Fatalf("Set changed unrelated fields: got %#v, want %#v", doc, want)
	}
	Set(doc, 2)
	if !reflect.DeepEqual(doc, want) {
		t.Fatalf("repeated Set changed document: got %#v, want %#v", doc, want)
	}
}

func TestBytes(t *testing.T) {
	for _, tc := range []struct {
		mb   int
		want int
	}{
		{mb: 1, want: 1_000_000},
		{mb: 8, want: 8_000_000},
		{mb: 16, want: 16_000_000},
		{mb: 128, want: 128_000_000},
	} {
		if got := Bytes(tc.mb); got != tc.want {
			t.Errorf("Bytes(%d) = %d, want %d", tc.mb, got, tc.want)
		}
	}
}
