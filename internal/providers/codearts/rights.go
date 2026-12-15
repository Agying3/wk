// Wire schemas were independently implemented against the local HITZY and Jet
// Hub reference snapshots. Reference existence is not live-account validation.
package codearts

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const rightsSource = "statistics/plugin"

// rightsRequest makes exactly one bounded SDK-signed request. Unlike the chat
// header template, these endpoints append routing headers AFTER SDK signing
// (Hub codearts-credits.ts SNAP_EXTRA_HEADERS). HITZY differs on this detail;
// real-account validation remains separate. No redirects, claims, or retries
// are implicit in reads, and a write never refreshes credentials by itself.
func (c *Client) rightsRequest(ctx context.Context, cred Credential, method, endpoint string, query url.Values, payload []byte, snap bool) ([]byte, error) {
	if ctx.Err() != nil {
		return nil, discoveryContextError(ctx)
	}
	timeout := 30 * time.Second
	if c.preflightTimeout < timeout {
		timeout = c.preflightTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, localError(KindInvalidRequest)
	}
	u.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(payload))
	if err != nil {
		return nil, localError(KindInvalidRequest)
	}
	req.Header.Set("Content-Type", "application/json")
	if err = signRequest(req, payload, cred, c.now()); err != nil {
		return nil, err
	}
	req.Header.Set("X-Language", "zh-cn")
	if snap {
		req.Header.Set("Agent-Type", "PromptCenter")
	}
	resp, err := c.do(req)
	if err != nil {
		if ctx.Err() != nil {
			err = discoveryContextError(ctx)
		}
		if method != http.MethodGet {
			return nil, uncertainWrite(err)
		}
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := c.readResponseBounded(ctx, resp.Body, responseLimit)
	if err != nil {
		if ctx.Err() != nil {
			err = discoveryContextError(ctx)
		}
		if method != http.MethodGet {
			return nil, uncertainWrite(err)
		}
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		err = responseError(resp.StatusCode, raw)
		if method != http.MethodGet && (resp.StatusCode >= 500 || resp.StatusCode >= 300 && resp.StatusCode < 400 || resp.StatusCode == http.StatusRequestTimeout) {
			err = uncertainWrite(err)
		}
		return nil, err
	}
	return raw, nil
}

func uncertainWrite(err error) error {
	c := Classify(err)
	return &Error{Kind: c.Kind, HTTPStatus: c.HTTPStatus, Code: c.Code, Action: ActionUnknown, Scope: ScopeAccount, UnknownResult: true}
}

// Only selected named metadata enters snapshots; error bodies/messages and
// arbitrary response fields are never retained, even on a successful HTTP code.
func metadataText(obj map[string]json.RawMessage, key string, max int) (string, error) {
	raw := bytes.TrimSpace(obj[key])
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return "", nil
	}
	var s string
	if json.Unmarshal(raw, &s) != nil || len(s) > max || strings.TrimSpace(s) != s {
		return "", localError(KindProtocol)
	}
	for _, ch := range s {
		if unicode.IsControl(ch) || ch == '\u2028' || ch == '\u2029' {
			return "", localError(KindProtocol)
		}
	}
	return s, nil
}

func optionalNumber(raw json.RawMessage) (*float64, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	var text string
	if raw[0] == '"' {
		if json.Unmarshal(raw, &text) != nil {
			return nil, localError(KindProtocol)
		}
	} else {
		text = string(raw)
	}
	if text == "" || strings.TrimSpace(text) != text {
		return nil, localError(KindProtocol)
	}
	n, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 {
		return nil, localError(KindProtocol)
	}
	return &n, nil
}

func optionalBool(raw json.RawMessage) (*bool, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	var b bool
	if json.Unmarshal(raw, &b) == nil {
		return &b, nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil && (s == "true" || s == "false") {
		b = s == "true"
		return &b, nil
	}
	return nil, localError(KindProtocol)
}

func unwrapOps(raw []byte) (map[string]json.RawMessage, error) {
	obj, err := requiredObject(raw)
	if err != nil {
		return nil, err
	}
	var code int64
	codeRaw := bytes.TrimSpace(obj["code"])
	if len(codeRaw) == 0 || bytes.Equal(codeRaw, []byte("null")) || json.Unmarshal(codeRaw, &code) != nil {
		if failure := responseError(200, raw); failure != nil {
			return nil, failure
		}
		return nil, localError(KindProtocol)
	}
	if code != 0 {
		if code == 40001 {
			return nil, &Error{Kind: KindUpstream, Code: "codearts_activity_not_refreshable", Action: ActionNone, Scope: ScopeAccount}
		}
		return nil, &Error{Kind: KindUpstream, Code: "codearts_activity_rejected", Action: ActionNone, Scope: ScopeAccount}
	}
	return requiredObject(obj["data"])
}

func (c *Client) FetchAccountSnapshot(ctx context.Context, cred Credential) (AccountSnapshot, error) {
	raw, err := c.rightsRequest(ctx, cred, http.MethodGet, c.endpoints.StatisticsURL, nil, nil, true)
	if err != nil {
		return AccountSnapshot{}, err
	}
	obj, err := requiredObject(raw)
	if err != nil {
		return AccountSnapshot{}, err
	}
	// statistics/plugin is a direct metrics document and may include an
	// informational `message` alongside metrics. The generic chat response
	// parser treats any message field as an error, so only honor explicit error
	// markers here while preserving its checks for non-metrics envelopes.
	if _, hasMetrics := obj["metrics"]; hasMetrics {
		var envelope map[string]any
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if decoder.Decode(&envelope) != nil {
			return AccountSnapshot{}, localError(KindProtocol)
		}
		code := jsonText(envelope["error_code"])
		if code == "" || code == "0" {
			code = jsonText(envelope["code"])
		}
		if (code != "" && code != "0" && code != "200" && code != "success") || envelope["error"] != nil || jsonText(envelope["error_msg"]) != "" {
			return AccountSnapshot{}, responseError(200, raw)
		}
	} else if failure := responseError(200, raw); failure != nil {
		return AccountSnapshot{}, failure
	}
	metrics, err := requiredArray[map[string]json.RawMessage](obj["metrics"], 256)
	if err != nil {
		return AccountSnapshot{}, err
	}
	out := AccountSnapshot{Source: rightsSource, FetchedAt: c.now().UTC(), CreditBuckets: []CreditBucket{}}
	if out.EndDate, err = metadataText(obj, "end_date", 128); err != nil {
		return AccountSnapshot{}, err
	}
	if p := bytes.TrimSpace(obj["package"]); len(p) > 0 && !bytes.Equal(p, []byte("null")) {
		pkg, e := requiredObject(p)
		if e != nil {
			return AccountSnapshot{}, e
		}
		v := &PackageInfo{}
		if v.IsCreditPackage, err = optionalBool(pkg["is_credit_package"]); err != nil {
			return AccountSnapshot{}, err
		}
		if v.IsTokenPackage, err = optionalBool(pkg["is_token_package"]); err != nil {
			return AccountSnapshot{}, err
		}
		if v.SpecCode, err = metadataText(pkg, "spec_code", 256); err != nil {
			return AccountSnapshot{}, err
		}
		if v.Name, err = metadataText(pkg, "package_name_cn", 512); err != nil {
			return AccountSnapshot{}, err
		}
		if v.Name == "" {
			if v.Name, err = metadataText(pkg, "package_name_en", 512); err != nil {
				return AccountSnapshot{}, err
			}
		}
		if v.Status, err = metadataText(pkg, "status", 64); err != nil {
			return AccountSnapshot{}, err
		}
		out.Package = v
	}
	kinds := map[string]string{"usageTotalPackageCredit": "total", "usageBasicPackageCredit": "basic", "usageBonusPackageCredit": "bonus", "usageOnDemandPackageCredit": "on_demand"}
	seen := map[string]bool{}
	for _, metric := range metrics {
		if metric == nil {
			return AccountSnapshot{}, localError(KindProtocol)
		}
		name, e := metadataText(metric, "name", 128)
		if e != nil {
			return AccountSnapshot{}, e
		}
		kind := kinds[name]
		if kind == "" && name != "usageTokenChatMessages" {
			continue
		}
		if seen[name] {
			return AccountSnapshot{}, localError(KindProtocol)
		}
		seen[name] = true
		if name == "usageTokenChatMessages" {
			used, e := optionalNumber(metric["usage_token_num"])
			if e != nil {
				return AccountSnapshot{}, e
			}
			out.TokenUsage = &QuotaUsage{Source: name, Unit: "token", Used: used}
			continue
		}
		b := CreditBucket{Kind: kind, Source: name, Unit: "credit"}
		for _, field := range []struct {
			key string
			dst **float64
		}{{"package_credit_amount", &b.Total}, {"package_credit_used", &b.Used}, {"package_credit_remain", &b.Remaining}, {"package_credit_expiring_amount", &b.Expiring}} {
			if *field.dst, e = optionalNumber(metric[field.key]); e != nil {
				return AccountSnapshot{}, e
			}
		}
		out.CreditBuckets = append(out.CreditBuckets, b)
	}
	return out, nil
}

func parseCampaignID(raw json.RawMessage) (int64, error) {
	var n int64
	if json.Unmarshal(raw, &n) != nil {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return 0, localError(KindProtocol)
		}
		var err error
		n, err = strconv.ParseInt(s, 10, 64)
		if err != nil {
			return 0, localError(KindProtocol)
		}
	}
	if n <= 0 {
		return 0, localError(KindProtocol)
	}
	return n, nil
}

func (c *Client) ListActivities(ctx context.Context, cred Credential) (ActivityCatalog, error) {
	raw, err := c.rightsRequest(ctx, cred, http.MethodGet, c.endpoints.ActivitiesURL, url.Values{"channel": {"IDE"}}, nil, true)
	if err != nil {
		return ActivityCatalog{}, err
	}
	obj, err := unwrapOps(raw)
	if err != nil {
		return ActivityCatalog{}, err
	}
	items, err := requiredArray[map[string]json.RawMessage](obj["items"], 1000)
	if err != nil {
		return ActivityCatalog{}, err
	}
	out := ActivityCatalog{Source: "ops/delivery", FetchedAt: c.now().UTC(), Activities: []Activity{}}
	seen := map[int64]bool{}
	for _, item := range items {
		a := Activity{}
		if a.CampaignID, err = parseCampaignID(item["campaignId"]); err != nil || seen[a.CampaignID] {
			return ActivityCatalog{}, localError(KindProtocol)
		}
		seen[a.CampaignID] = true
		for _, field := range []struct {
			key string
			dst *string
			max int
		}{{"type", &a.Type, 64}, {"title", &a.Title, 512}, {"status", &a.Status, 64}, {"benefitUnit", &a.BenefitUnit, 64}} {
			if *field.dst, err = metadataText(item, field.key, field.max); err != nil {
				return ActivityCatalog{}, err
			}
		}
		if a.Claimable, err = optionalBool(item["claimable"]); err != nil {
			return ActivityCatalog{}, err
		}
		if a.BenefitAmount, err = optionalNumber(item["benefitAmount"]); err != nil {
			return ActivityCatalog{}, err
		}
		if a.PendingTotalAmount, err = optionalNumber(item["pendingTotalAmount"]); err != nil {
			return ActivityCatalog{}, err
		}
		if extra := bytes.TrimSpace(item["extra"]); len(extra) > 0 && !bytes.Equal(extra, []byte("null")) {
			x, e := requiredObject(extra)
			if e != nil {
				return ActivityCatalog{}, e
			}
			if a.StartTime, err = metadataText(x, "startTime", 128); err != nil {
				return ActivityCatalog{}, err
			}
			if a.EndTime, err = metadataText(x, "endTime", 128); err != nil {
				return ActivityCatalog{}, err
			}
		}
		out.Activities = append(out.Activities, a)
	}
	return out, nil
}

// These POST methods require the caller's durable intent/fencing and an actual
// delivery-derived campaign ID. They do not claim that a preflight, 40001, or a
// generated client key establishes upstream idempotency. Never replay uncertain
// results; query delivery first and require explicit recovery when still unknown.
func (c *Client) ClaimActivity(ctx context.Context, cred Credential, campaignID int64) (ActivityClaim, error) {
	if campaignID <= 0 {
		return ActivityClaim{}, localError(KindInvalidRequest)
	}
	payload, _ := json.Marshal(struct {
		CampaignID int64  `json:"campaignId"`
		Channel    string `json:"channel"`
	}{campaignID, "IDE"})
	raw, err := c.rightsRequest(ctx, cred, http.MethodPost, c.endpoints.ActivityClaimURL, nil, payload, true)
	if err != nil {
		return ActivityClaim{}, err
	}
	obj, err := unwrapOps(raw)
	if err != nil {
		if Classify(err).Kind == KindProtocol {
			err = uncertainWrite(err)
		}
		return ActivityClaim{}, err
	}
	out := ActivityClaim{CampaignID: campaignID, FetchedAt: c.now().UTC()}
	if out.Status, err = metadataText(obj, "status", 64); err != nil {
		return ActivityClaim{}, uncertainWrite(err)
	}
	if out.Amount, err = optionalNumber(obj["totalAmount"]); err != nil {
		return ActivityClaim{}, uncertainWrite(err)
	}
	if id, exists := obj["id"]; exists {
		id = bytes.TrimSpace(id)
		need := !bytes.Equal(id, []byte("null"))
		if need {
			var scalar any
			if json.Unmarshal(id, &scalar) != nil {
				return ActivityClaim{}, uncertainWrite(localError(KindProtocol))
			}
			switch v := scalar.(type) {
			case string:
				if len(v) == 0 || len(v) > 256 {
					return ActivityClaim{}, uncertainWrite(localError(KindProtocol))
				}
			case float64:
				if math.IsInf(v, 0) || v < 0 {
					return ActivityClaim{}, uncertainWrite(localError(KindProtocol))
				}
			default:
				return ActivityClaim{}, uncertainWrite(localError(KindProtocol))
			}
		}
		out.RequiresConfirmation = &need
	}
	return out, nil
}

func (c *Client) ConfirmActivity(ctx context.Context, cred Credential, campaignID int64) (ActivityConfirmation, error) {
	if campaignID <= 0 {
		return ActivityConfirmation{}, localError(KindInvalidRequest)
	}
	payload, _ := json.Marshal(struct {
		CampaignID int64 `json:"campaignId"`
	}{campaignID})
	raw, err := c.rightsRequest(ctx, cred, http.MethodPost, c.endpoints.ActivityConfirmURL, nil, payload, true)
	if err != nil {
		return ActivityConfirmation{}, err
	}
	if _, err = unwrapOps(raw); err != nil {
		if Classify(err).Kind == KindProtocol {
			err = uncertainWrite(err)
		}
		return ActivityConfirmation{}, err
	}
	return ActivityConfirmation{CampaignID: campaignID, Confirmed: true, FetchedAt: c.now().UTC()}, nil
}

func (c *Client) ClaimBenefit(ctx context.Context, cred Credential) (BenefitClaim, error) {
	raw, err := c.rightsRequest(ctx, cred, http.MethodPost, c.endpoints.BenefitClaimURL, nil, []byte("{}"), false)
	if err != nil {
		return BenefitClaim{}, err
	}
	obj, err := requiredObject(raw)
	if err != nil {
		return BenefitClaim{}, uncertainWrite(err)
	}
	var code string
	if json.Unmarshal(obj["error_code"], &code) != nil {
		return BenefitClaim{}, uncertainWrite(localError(KindProtocol))
	}
	if code != "0000" {
		err = responseError(200, raw)
		if err == nil {
			err = localError(KindProtocol)
		}
		return BenefitClaim{}, err
	}
	return BenefitClaim{Success: true, FetchedAt: c.now().UTC()}, nil
}
