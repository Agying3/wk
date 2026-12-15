// Package accountpolicy contains decisions that never access credentials or I/O.
package accountpolicy

import (
	"math/rand/v2"
	"slices"
	"sort"
	"time"
)

type Scheduling struct {
	Weight         float64  `json:"weight,omitempty"`
	ReserveCredits *float64 `json:"reserve_credits,omitempty"`
	DisabledModels []string `json:"disabled_models,omitempty"`
}

func (s Scheduling) WeightFactor() float64 {
	if s.Weight > 0 {
		return s.Weight
	}
	return 1
}

func (s Scheduling) Custom() bool {
	return s.WeightFactor() != 1 || s.ReserveCredits != nil || len(s.DisabledModels) > 0
}

func (s Scheduling) Clone() Scheduling {
	s.DisabledModels = slices.Clone(s.DisabledModels)
	if s.ReserveCredits != nil {
		v := *s.ReserveCredits
		s.ReserveCredits = &v
	}
	return s
}

func (s Scheduling) Block(model string, balance float64, known, free bool) string {
	if model != "" && slices.Contains(s.DisabledModels, model) {
		return "model_disabled"
	}
	if !free && s.ReserveCredits != nil && *s.ReserveCredits > 0 && (!known || balance <= *s.ReserveCredits) {
		return "reserve_credits"
	}
	return ""
}

// BreakerDelay saturates without overflowing on long failure streaks.
func BreakerDelay(base, ceiling time.Duration, attempts int) time.Duration {
	if base <= 0 {
		base = 30 * time.Minute
	}
	if ceiling <= 0 {
		ceiling = 6 * time.Hour
	}
	delay := min(base, ceiling)
	for i := 0; i < attempts && delay < ceiling; i++ {
		delay += min(delay, ceiling-delay)
	}
	return delay
}

type Candidate[T any] struct {
	Value    T
	ID       string
	LastUsed time.Time
	Score    float64
}

// Choose ranks eligible accounts in one currency and scope. It owns the input slice.
// Expand beyond the shortlist only if all five entries are too recent.
func Choose[T any](items []Candidate[T], now time.Time, gap time.Duration, draw func(int64) int64) T {
	if len(items) == 0 {
		var zero T
		return zero
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Score == items[j].Score {
			return items[i].ID < items[j].ID
		}
		return items[i].Score > items[j].Score
	})
	oldest := items[0]
	eligible := items[:0]
	for i, c := range items {
		if i == 5 && len(eligible) > 0 {
			break
		}
		if c.LastUsed.Before(oldest.LastUsed) {
			oldest = c
		}
		if now.Sub(c.LastUsed) < gap {
			continue
		}
		eligible = append(eligible, c)
	}
	if len(eligible) == 0 {
		return oldest.Value
	}
	return Draw(eligible, draw)
}

// Draw preserves the score of each candidate, including scores computed
// relative to accounts outside the shortlist.
func Draw[T any](eligible []Candidate[T], draw func(int64) int64) T {
	if len(eligible) == 0 {
		var zero T
		return zero
	}
	if draw == nil {
		draw = rand.Int64N
	}
	// The extended shortlist can contain the entire pool. Scale large
	// scores before converting to integers so the total cannot wrap.
	scale := 1e6
	var top float64
	for _, c := range eligible {
		top = max(top, c.Score)
	}
	if top > 0 {
		scale = min(scale, 4e18/float64(len(eligible))/top)
	}
	weight := func(c Candidate[T]) int64 { return max(int64(1), int64(c.Score*scale)) }
	var total int64
	for _, c := range eligible {
		total += weight(c)
	}
	ticket := draw(total)
	for _, c := range eligible {
		ticket -= weight(c)
		if ticket < 0 {
			return c.Value
		}
	}
	return eligible[len(eligible)-1].Value
}

// A provider may decline a retry even for a known refusal. Unknown delivery
// and started streams are never replayable, regardless of the remaining budget.
type Delivery uint8

const (
	Uncertain Delivery = iota
	NotSent
	Refused
	Started
)

func CanRotate(delivery Delivery, attempted, limit int) bool {
	return attempted < limit && (delivery == NotSent || delivery == Refused)
}

const DefaultRenewBefore = 10 * time.Minute

func Due(expiry int64, now time.Time, before time.Duration) bool {
	return expiry <= 0 || expiry <= now.Add(before).Unix()
}
