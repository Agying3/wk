package codearts

import "time"

// All snapshots are account scoped and contain only selected non-secret fields.
// A nil quantity means unknown, while a pointer to zero means measured zero.
// EndDate is a package date, not a reset instant. The observed protocol does not
// establish ResetAt/ResetTimezone; these deliberately remain unknown.
type AccountSnapshot struct {
	Source        string         `json:"source"`
	FetchedAt     time.Time      `json:"fetched_at"`
	Package       *PackageInfo   `json:"package,omitempty"`
	EndDate       string         `json:"end_date,omitempty"`
	CreditBuckets []CreditBucket `json:"credit_buckets"`
	TokenUsage    *QuotaUsage    `json:"token_usage,omitempty"`
	ResetAt       *time.Time     `json:"reset_at"`
	ResetTimezone string         `json:"reset_timezone,omitempty"`
}

type PackageInfo struct {
	IsCreditPackage *bool  `json:"is_credit_package"`
	IsTokenPackage  *bool  `json:"is_token_package"`
	SpecCode        string `json:"spec_code,omitempty"`
	Name            string `json:"name,omitempty"`
	Status          string `json:"status,omitempty"`
}

// total and the basic/bonus/on_demand buckets are overlapping views, NEVER
// additive resources. Each bucket retains its exact upstream metric source.
type CreditBucket struct {
	Kind      string   `json:"kind"`
	Source    string   `json:"source"`
	Unit      string   `json:"unit"`
	Total     *float64 `json:"total"`
	Used      *float64 `json:"used"`
	Remaining *float64 `json:"remaining"`
	Expiring  *float64 `json:"expiring"`
}

type QuotaUsage struct {
	Source    string   `json:"source"`
	Unit      string   `json:"unit"`
	Total     *float64 `json:"total"`
	Used      *float64 `json:"used"`
	Remaining *float64 `json:"remaining"`
}

type ActivityCatalog struct {
	Source     string     `json:"source"`
	FetchedAt  time.Time  `json:"fetched_at"`
	Activities []Activity `json:"activities"`
}

const ActivityTypeDailyLogin = "USER_LOGIN"

type Activity struct {
	CampaignID         int64    `json:"campaign_id"`
	Type               string   `json:"type,omitempty"`
	Title              string   `json:"title,omitempty"`
	Status             string   `json:"status,omitempty"`
	Claimable          *bool    `json:"claimable"`
	BenefitUnit        string   `json:"benefit_unit,omitempty"`
	BenefitAmount      *float64 `json:"benefit_amount"`
	PendingTotalAmount *float64 `json:"pending_total_amount"`
	StartTime          string   `json:"start_time,omitempty"`
	EndTime            string   `json:"end_time,omitempty"`
}

// RequiresConfirmation is unknown when the claim response omits id. A null id
// explicitly means false; a present scalar id means true. Neither a successful
// claim nor its amount is evidence that confirmation or the balance has settled.
type ActivityClaim struct {
	CampaignID           int64     `json:"campaign_id"`
	Status               string    `json:"status,omitempty"`
	Amount               *float64  `json:"amount"`
	RequiresConfirmation *bool     `json:"requires_confirmation"`
	FetchedAt            time.Time `json:"fetched_at"`
}

type ActivityConfirmation struct {
	CampaignID int64     `json:"campaign_id"`
	Confirmed  bool      `json:"confirmed"`
	FetchedAt  time.Time `json:"fetched_at"`
}

// Success means only that the benefit endpoint acknowledged this POST. It does
// not prove a model exists, is free, or has a particular quota/reset window.
type BenefitClaim struct {
	Success   bool      `json:"success"`
	FetchedAt time.Time `json:"fetched_at"`
}
