package codearts

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

type CapabilityState string

const (
	CapabilityUnknown     CapabilityState = "unknown"
	CapabilitySupported   CapabilityState = "supported"
	CapabilityUnsupported CapabilityState = "unsupported"
)

// This is account-specific evidence, not the gateway's conversion capability or
// a probe result. A model name never supplies evidence for any of these fields.
type CapabilityEvidence struct {
	State      CapabilityState `json:"state"`
	Source     string          `json:"source"`
	ObservedAt time.Time       `json:"observed_at"`
}

type ModelCapabilities struct {
	Images           CapabilityEvidence `json:"images"`
	Tools            CapabilityEvidence `json:"tools"`
	Reasoning        CapabilityEvidence `json:"reasoning"`
	StructuredOutput CapabilityEvidence `json:"structured_output"`
	Audio            CapabilityEvidence `json:"audio"`
	Video            CapabilityEvidence `json:"video"`
	Files            CapabilityEvidence `json:"files"`
}

func modelCapabilities(source string, observed time.Time, images json.RawMessage) (ModelCapabilities, error) {
	unknown := CapabilityEvidence{State: CapabilityUnknown, Source: source, ObservedAt: observed}
	out := ModelCapabilities{Images: unknown, Tools: unknown, Reasoning: unknown, StructuredOutput: unknown, Audio: unknown, Video: unknown, Files: unknown}
	raw := bytes.TrimSpace(images)
	if len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		var supported bool
		if json.Unmarshal(raw, &supported) != nil {
			return ModelCapabilities{}, localError(KindProtocol)
		}
		out.Images.Source = source + ".supports_images"
		out.Images.State = CapabilityUnsupported
		if supported {
			out.Images.State = CapabilitySupported
		}
	}
	return out, nil
}

type ModelCredit struct {
	// Ratio is a raw upstream calculation field, not a display multiplier.
	Ratio              string  `json:"ratio,omitempty"`
	RatioDisplay       string  `json:"ratio_display,omitempty"`
	BeforeDisplayRatio string  `json:"before_display_ratio,omitempty"`
	TimeSlotID         *string `json:"time_slot_id"`
}

type ModelTimeSlot struct {
	Timezone string   `json:"timezone,omitempty"`
	Schedule *string  `json:"schedule"`
	Duration *float64 `json:"duration"`
	TimeUnit string   `json:"timeunit,omitempty"`
	// Default is true only for an explicitly null schedule AND duration.
	Default bool `json:"default"`
}

type ModelPricing struct {
	Source               string                   `json:"source"`
	Credit               []ModelCredit            `json:"credit"`
	TimeSlots            map[string]ModelTimeSlot `json:"time_slots,omitempty"`
	CurrentRatioDisplay  string                   `json:"current_ratio_display,omitempty"`
	CurrentRateConfirmed bool                     `json:"current_rate_confirmed"`
	ObservedAt           time.Time                `json:"observed_at"`
}

// CloneModelInfo detaches every nested slice, map and scalar pointer so cached
// account snapshots and concurrent discovery callers cannot mutate each other.
func CloneModelInfo(in ModelInfo) ModelInfo {
	out := in
	if in.Pricing == nil {
		return out
	}
	p := *in.Pricing
	p.Credit = append([]ModelCredit(nil), in.Pricing.Credit...)
	if in.Pricing.Credit != nil && p.Credit == nil {
		p.Credit = []ModelCredit{}
	}
	for i := range p.Credit {
		if p.Credit[i].TimeSlotID != nil {
			v := *p.Credit[i].TimeSlotID
			p.Credit[i].TimeSlotID = &v
		}
	}
	if in.Pricing.TimeSlots != nil {
		p.TimeSlots = make(map[string]ModelTimeSlot, len(in.Pricing.TimeSlots))
		for key, value := range in.Pricing.TimeSlots {
			if value.Schedule != nil {
				v := *value.Schedule
				value.Schedule = &v
			}
			if value.Duration != nil {
				v := *value.Duration
				value.Duration = &v
			}
			p.TimeSlots[key] = value
		}
	}
	out.Pricing = &p
	return out
}

func CloneModelInfos(in []ModelInfo) []ModelInfo {
	if in == nil {
		return nil
	}
	out := make([]ModelInfo, len(in))
	for i := range in {
		out[i] = CloneModelInfo(in[i])
	}
	return out
}

// MergeModelInfo merges the SAME upstream ID for the SAME account. Benefit is
// OR (HITZY's benefit ID membership rule); explicit contradictory capabilities
// become unknown. Output caps use the smaller known positive limit. Pricing
// tiers are never concatenated: builtin pricing wins, otherwise newest evidence
// wins. Per-source catalogs should also be retained for inspecting alternatives.
// Both arguments and the returned result are independent owned copies.
func MergeModelInfo(current, next ModelInfo) ModelInfo {
	if current.ID == "" {
		return CloneModelInfo(next)
	}
	out := CloneModelInfo(current)
	if next.ID != "" && next.ID != current.ID {
		return out
	}
	if out.Name == "" || out.Name == out.ID && next.Name != "" {
		out.Name = next.Name
	}
	if next.ContextWindow > out.ContextWindow {
		out.ContextWindow = next.ContextWindow
	}
	if next.MaxTokens > 0 && (out.MaxTokens == 0 || next.MaxTokens < out.MaxTokens) {
		out.MaxTokens = next.MaxTokens
	}
	out.Benefit = out.Benefit || next.Benefit
	if next.MetadataObservedAt.After(out.MetadataObservedAt) {
		out.MetadataObservedAt = next.MetadataObservedAt
	}
	for _, pair := range []struct {
		dst   *CapabilityEvidence
		other CapabilityEvidence
	}{
		{&out.Capabilities.Images, next.Capabilities.Images}, {&out.Capabilities.Tools, next.Capabilities.Tools},
		{&out.Capabilities.Reasoning, next.Capabilities.Reasoning}, {&out.Capabilities.StructuredOutput, next.Capabilities.StructuredOutput},
		{&out.Capabilities.Audio, next.Capabilities.Audio}, {&out.Capabilities.Video, next.Capabilities.Video}, {&out.Capabilities.Files, next.Capabilities.Files},
	} {
		*pair.dst = mergeCapability(*pair.dst, pair.other)
	}
	if next.Pricing != nil && (out.Pricing == nil || next.Pricing.Source == SourceBuiltin && out.Pricing.Source != SourceBuiltin || out.Pricing.Source != SourceBuiltin && next.Pricing.ObservedAt.After(out.Pricing.ObservedAt)) {
		out.Pricing = CloneModelInfo(next).Pricing
	}
	return out
}

func mergeCapability(a, b CapabilityEvidence) CapabilityEvidence {
	if a.Source == "conflicting_metadata" || b.Source == "conflicting_metadata" {
		if b.ObservedAt.After(a.ObservedAt) {
			a.ObservedAt = b.ObservedAt
		}
		a.State = CapabilityUnknown
		a.Source = "conflicting_metadata"
		return a
	}
	knownA := a.State == CapabilitySupported || a.State == CapabilityUnsupported
	knownB := b.State == CapabilitySupported || b.State == CapabilityUnsupported
	if !knownA {
		if knownB || b.ObservedAt.After(a.ObservedAt) {
			return b
		}
		return a
	}
	if !knownB {
		return a
	}
	if a.State != b.State {
		if b.ObservedAt.After(a.ObservedAt) {
			a.ObservedAt = b.ObservedAt
		}
		a.State = CapabilityUnknown
		a.Source = "conflicting_metadata"
		return a
	}
	if b.ObservedAt.After(a.ObservedAt) {
		return b
	}
	return a
}

func parseModelPricing(credit, slots json.RawMessage, at time.Time) (*ModelPricing, error) {
	if len(bytes.TrimSpace(credit)) == 0 || bytes.Equal(bytes.TrimSpace(credit), []byte("null")) {
		return nil, nil
	}
	entries, err := requiredArray[map[string]json.RawMessage](credit, 64)
	if err != nil {
		return nil, err
	}
	out := &ModelPricing{Credit: []ModelCredit{}, ObservedAt: at}
	for _, entry := range entries {
		if entry == nil {
			return nil, localError(KindProtocol)
		}
		v := ModelCredit{}
		for _, field := range []struct {
			key string
			dst *string
		}{{"ratio", &v.Ratio}, {"ratio_display", &v.RatioDisplay}, {"before_display_ratio", &v.BeforeDisplayRatio}} {
			if *field.dst, err = metadataText(entry, field.key, 128); err != nil {
				return nil, err
			}
		}
		if raw := bytes.TrimSpace(entry["time_slot_id"]); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
			id, e := metadataText(entry, "time_slot_id", 128)
			if e != nil || !validDiscoveryID(id, 128) {
				return nil, localError(KindProtocol)
			}
			v.TimeSlotID = &id
		}
		out.Credit = append(out.Credit, v)
	}
	if raw := bytes.TrimSpace(slots); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		items, e := requiredObject(raw)
		if e != nil || len(items) > 64 {
			return nil, localError(KindProtocol)
		}
		out.TimeSlots = map[string]ModelTimeSlot{}
		for id, rawSlot := range items {
			if !validDiscoveryID(id, 128) {
				return nil, localError(KindProtocol)
			}
			obj, e := requiredObject(rawSlot)
			if e != nil {
				return nil, e
			}
			v := ModelTimeSlot{}
			if v.Timezone, err = metadataText(obj, "timezone", 128); err != nil {
				return nil, err
			}
			if v.TimeUnit, err = metadataText(obj, "timeunit", 32); err != nil {
				return nil, err
			}
			schedule, scheduleExists := obj["schedule"]
			if s := bytes.TrimSpace(schedule); len(s) > 0 && !bytes.Equal(s, []byte("null")) {
				text, e := metadataText(obj, "schedule", 256)
				if e != nil {
					return nil, e
				}
				v.Schedule = &text
			}
			if v.Duration, err = optionalNumber(obj["duration"]); err != nil {
				return nil, err
			}
			_, durationExists := obj["duration"]
			v.Default = scheduleExists && durationExists && bytes.Equal(bytes.TrimSpace(schedule), []byte("null")) && bytes.Equal(bytes.TrimSpace(obj["duration"]), []byte("null"))
			out.TimeSlots[id] = v
		}
	}
	out.CurrentRatioDisplay, out.CurrentRateConfirmed = out.RateAt(at)
	return out, nil
}

// RateAt recognizes only the observed fixed daily six-field cron plus an hour
// duration. It honors each actual IANA timezone (including DST) and previous-day
// windows. Unknown schedules, missing joins and overlapping active tiers remain
// unconfirmed; no fallback to credit[0] and no ratio-derived display value.
func (p ModelPricing) RateAt(at time.Time) (string, bool) {
	if len(p.Credit) == 0 {
		return "", false
	}
	var active, defaults []ModelCredit
	for _, entry := range p.Credit {
		if entry.RatioDisplay == "" {
			return "", false
		}
		if entry.TimeSlotID == nil {
			if len(p.Credit) == 1 && len(p.TimeSlots) == 0 {
				return entry.RatioDisplay, true
			}
			return "", false
		}
		slot, ok := p.TimeSlots[*entry.TimeSlotID]
		if !ok {
			return "", false
		}
		if slot.Default {
			defaults = append(defaults, entry)
			continue
		}
		on, known := timeSlotActive(slot, at)
		if !known {
			return "", false
		}
		if on {
			active = append(active, entry)
		}
	}
	if len(active) == 1 {
		return active[0].RatioDisplay, true
	}
	if len(active) > 1 {
		return "", false
	}
	if len(defaults) == 1 {
		return defaults[0].RatioDisplay, true
	}
	return "", false
}

func timeSlotActive(slot ModelTimeSlot, at time.Time) (bool, bool) {
	if slot.Schedule == nil || slot.Duration == nil || *slot.Duration <= 0 || *slot.Duration > 24 || slot.TimeUnit != "hour" || slot.Timezone == "" {
		return false, false
	}
	parts := strings.Fields(*slot.Schedule)
	if len(parts) != 6 || parts[3] != "*" || parts[4] != "*" || parts[5] != "*" {
		return false, false
	}
	values := make([]int, 3)
	for i, max := range []int{59, 59, 23} {
		if len(parts[i]) == 0 {
			return false, false
		}
		for _, ch := range parts[i] {
			if ch < '0' || ch > '9' {
				return false, false
			}
		}
		n, err := strconv.Atoi(parts[i])
		if err != nil || n < 0 || n > max {
			return false, false
		}
		values[i] = n
	}
	loc, err := time.LoadLocation(slot.Timezone)
	if err != nil {
		return false, false
	}
	local := at.In(loc)
	duration := time.Duration(*slot.Duration * float64(time.Hour))
	for _, day := range []time.Time{local, local.AddDate(0, 0, -1)} {
		start := time.Date(day.Year(), day.Month(), day.Day(), values[2], values[1], values[0], 0, loc)
		// A nonexistent wall time during a DST gap is not interpreted silently.
		if start.Hour() != values[2] || start.Minute() != values[1] || start.Second() != values[0] {
			return false, false
		}
		if !at.Before(start) && at.Before(start.Add(duration)) {
			return true, true
		}
	}
	return false, true
}
