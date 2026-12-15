package raccoon

import (
	"context"
	"regexp"
	"time"
)

const (
	BillsPath    = "/api/web/points/v2/bills"
	SettingsPath = "/api/web/office/v3/setting_info"
	UserInfoPath = "/api/web/auth/v1/user_info"
)

// Keep only a bounded, typed projection. Bills may contain user content,
// internal identifiers and other data that do not belong in snapshots.
type Bill struct {
	Kind   string  `json:"biz_type"`
	Points float64 `json:"points"`
	At     int64   `json:"created_at"`
}
type Claim struct {
	Status string   `json:"status"`
	Points *float64 `json:"points,omitempty"`
}

var billKind = regexp.MustCompile("^[a-z][a-z0-9_]{0,47}$")

func (c Client) Bills(ctx context.Context) ([]Bill, error) {
	var data struct {
		Items []struct {
			Kind    string   `json:"biz_type"`
			Points  *float64 `json:"points"`
			Created string   `json:"created_at"`
			Grant   string   `json:"grant_at"`
		} `json:"items"`
	}
	if err := c.read(ctx, BillsPath+"?paging.limit=60&type=all", &data); err != nil {
		return nil, err
	}
	if data.Items == nil || len(data.Items) > 60 {
		return nil, Fail(502, "invalid_raccoon_bills")
	}
	out := make([]Bill, 0, len(data.Items))
	for _, row := range data.Items {
		if row.Points == nil || !billKind.MatchString(row.Kind) {
			return nil, Fail(502, "invalid_raccoon_bills")
		}
		date := row.Created
		if date == "" {
			date = row.Grant
		}
		at, e := time.Parse(time.RFC3339Nano, date)
		if e != nil {
			return nil, Fail(502, "invalid_raccoon_bills")
		}
		out = append(out, Bill{Kind: row.Kind, Points: *row.Points, At: at.Unix()})
	}
	return out, nil
}
func (c Client) DailyClaim(ctx context.Context) (Claim, error) {
	var data struct {
		Daily *Claim `json:"daily_point_claim"`
	}
	if err := c.read(ctx, SettingsPath, &data); err != nil {
		return Claim{}, err
	}
	if data.Daily == nil || (data.Daily.Status != "claimed" && data.Daily.Status != "claimable") {
		return Claim{}, Fail(502, "daily_claim_status_unknown")
	}
	if data.Daily.Points != nil && *data.Daily.Points < 0 {
		return Claim{}, Fail(502, "invalid_claim_points")
	}
	return *data.Daily, nil
}

// An authenticated session read may update last_seen_at. It neither renews
// credentials nor claims any benefits, and no profile data is retained.
func (c Client) CheckSession(ctx context.Context) (bool, error) {
	var data struct {
		Trusted *bool `json:"trusted_device"`
	}
	if err := c.read(ctx, UserInfoPath, &data); err != nil {
		return false, err
	}
	if data.Trusted == nil {
		return false, Fail(502, "session_state_unknown")
	}
	return *data.Trusted, nil
}
