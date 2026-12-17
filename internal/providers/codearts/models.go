// Read-only model discovery adapted from HITZY2002/codearts2api (MIT).
package codearts

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

const modelDiscoveryTimeout = 30 * time.Second
const maxDiscoveredModels = 2000

type modelRequestCheckKey struct{}

// WithModelRequestCheck binds a discovery attempt to its runtime authority.
// The check runs after pacing and immediately before signing each request.
// It must be safe for concurrent sources and release any locks before returning.
func WithModelRequestCheck(ctx context.Context, check func(context.Context) error) context.Context {
	return context.WithValue(ctx, modelRequestCheckKey{}, check)
}

// DiscoverModels reads the three independent account-specific sources. It
// never claims benefits, probes a model, retries authentication or caches data.
// Partial success returns nil error; every result still reports its own status.
// All-source failure or cancellation returns a safe error alongside the results.
func (c *Client) DiscoverModels(ctx context.Context, cred Credential) (ModelCatalog, error) {
	ctx, cancel := context.WithTimeout(ctx, modelDiscoveryTimeout)
	defer cancel()
	jobs := []struct {
		source string
		fetch  func(context.Context, Credential) ([]ModelInfo, error)
	}{
		{SourceAgentCenter, c.discoverAgentModels},
		{SourceBuiltin, c.discoverBuiltinModels},
		{SourceBenefit, c.discoverBenefitModels},
	}
	catalog := ModelCatalog{Sources: make([]ModelSourceResult, len(jobs))}
	failures := make([]error, len(jobs))
	var pending sync.WaitGroup
	for i, job := range jobs {
		pending.Add(1)
		go func(i int, source string, fetch func(context.Context, Credential) ([]ModelInfo, error)) {
			defer pending.Done()
			models, err := fetch(ctx, cred)
			result := ModelSourceResult{Source: source, Success: err == nil}
			if err == nil {
				result.Models = models
			} else {
				class := Classify(err)
				result.ErrorCode = class.Code
				if result.ErrorCode == "" {
					result.ErrorCode = string(class.Kind)
				}
				failures[i] = err
			}
			catalog.Sources[i] = result
		}(i, job.source, job.fetch)
	}
	pending.Wait()
	if ctx.Err() != nil {
		return catalog, discoveryContextError(ctx)
	}
	for _, source := range catalog.Sources {
		if source.Success {
			return catalog, nil
		}
	}
	return catalog, failures[0]
}

func discoveryContextError(ctx context.Context) error {
	if ctx.Err() == context.DeadlineExceeded {
		return &Error{Kind: KindTimeout, Action: ActionWait, Scope: ScopeRequest}
	}
	return localError(KindCanceled)
}

func (c *Client) getModelSource(ctx context.Context, endpoint, agentType string, query url.Values, cred Credential) ([]byte, error) {
	if ctx.Err() != nil {
		return nil, discoveryContextError(ctx)
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, localError(KindInvalidRequest)
	}
	u.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, localError(KindInvalidRequest)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Language", "zh-cn")
	if agentType != "" {
		req.Header.Set("Agent-Type", agentType)
	}
	if c.beforeModelRequest != nil {
		if err := c.beforeModelRequest(ctx); err != nil {
			if ctx.Err() != nil {
				return nil, discoveryContextError(ctx)
			}
			return nil, err
		}
		if ctx.Err() != nil {
			return nil, discoveryContextError(ctx)
		}
	}
	if check, _ := ctx.Value(modelRequestCheckKey{}).(func(context.Context) error); check != nil {
		if err := check(ctx); err != nil {
			return nil, err
		}
	}
	if ctx.Err() != nil {
		return nil, discoveryContextError(ctx)
	}
	if err := signRequest(req, nil, cred, c.now()); err != nil {
		return nil, err
	}
	resp, err := c.do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, discoveryContextError(ctx)
		}
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := c.readResponseBounded(ctx, resp.Body, responseLimit)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, responseError(resp.StatusCode, raw)
	}
	return raw, nil
}

// requiredObject/requiredArray distinguish a recognized empty result from
// missing, null or changed response shapes. Unknown shapes cannot erase a cache.
func requiredObject(raw []byte) (map[string]json.RawMessage, error) {
	var value map[string]json.RawMessage
	if json.Unmarshal(raw, &value) != nil || value == nil {
		return nil, localError(KindProtocol)
	}
	return value, nil
}

func requiredArray[T any](raw json.RawMessage, max int) ([]T, error) {
	var values []T
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' || json.Unmarshal(trimmed, &values) != nil || len(values) > max {
		return nil, localError(KindProtocol)
	}
	return values, nil
}

type discoveredAgent struct {
	ID        string `json:"agent_id"`
	Name      string `json:"agent_name"`
	Primary   bool   `json:"is_primary_agent"`
	ShowInIDE bool   `json:"show_in_ide"`
	Alias     struct {
		ZhCN string `json:"alias_zh_cn"`
	} `json:"alias"`
}

func (c *Client) discoverAgentModels(ctx context.Context, cred Credential) ([]ModelInfo, error) {
	raw, err := c.getModelSource(ctx, c.endpoints.AgentListURL, "AgentCenter", url.Values{"offset": {"0"}, "limit": {"100"}, "is_primary_agent": {"true"}}, cred)
	if err != nil {
		return nil, err
	}
	if err := responseError(200, raw); err != nil {
		return nil, err
	}
	obj, err := requiredObject(raw)
	if err != nil {
		return nil, err
	}
	agents, err := requiredArray[discoveredAgent](obj["agents"], 100)
	if err != nil {
		return nil, err
	}
	if len(agents) == 0 {
		return []ModelInfo{}, nil
	}
	selected := agents[0]
	for _, agent := range agents {
		if !validDiscoveryID(agent.ID, 256) {
			return nil, localError(KindProtocol)
		}
		if agent.Primary {
			selected = agent
			break
		}
	}
	for _, agent := range agents {
		if agent.Name == "CodeAgent" && agent.Alias.ZhCN == "智能体" && agent.ShowInIDE {
			selected = agent
			break
		}
	}
	if !validDiscoveryID(selected.ID, 256) {
		return nil, localError(KindProtocol)
	}
	raw, err = c.getModelSource(ctx, c.endpoints.AgentDetailURL, "AgentCenter", url.Values{"agent_id": {selected.ID}}, cred)
	if err != nil {
		return nil, err
	}
	if err := responseError(200, raw); err != nil {
		return nil, err
	}
	obj, err = requiredObject(raw)
	if err != nil {
		return nil, err
	}
	gpts, err := requiredObject(obj["gpts"])
	if err != nil {
		return nil, err
	}
	models, err := requiredArray[agentModel](gpts["models"], maxDiscoveredModels)
	if err != nil {
		return nil, err
	}
	out := make([]ModelInfo, 0, len(models))
	for _, model := range models {
		id := firstModelText(model.Name, model.ID, model.Alias, model.Params.ID)
		at := c.now().UTC()
		capabilities, e := modelCapabilities(SourceAgentCenter, at, model.Params.SupportsImages)
		if e != nil {
			return nil, e
		}
		out = append(out, ModelInfo{ID: id, Name: id, ContextWindow: model.Params.ContextWindow, MaxTokens: model.Params.MaxTokens, Capabilities: capabilities, MetadataObservedAt: at})
	}
	return validateDiscoveredModels(out)
}

type agentModel struct {
	Name   string `json:"model_name"`
	ID     string `json:"model_id"`
	Alias  string `json:"model_alias"`
	Params struct {
		ID             string          `json:"model_id"`
		ContextWindow  int64           `json:"context_window"`
		MaxTokens      int64           `json:"max_tokens"`
		SupportsImages json.RawMessage `json:"supports_images"`
	} `json:"model_parameters"`
}

type listedModel struct {
	ID             string          `json:"model_id"`
	Name           string          `json:"model_name"`
	ContextWindow  int64           `json:"context_window"`
	MaxTokens      int64           `json:"max_tokens"`
	SupportsImages json.RawMessage `json:"supports_images"`
	Credit         json.RawMessage `json:"credit"`
	TimeSlots      json.RawMessage `json:"time_slots"`
}

func (c *Client) discoverBuiltinModels(ctx context.Context, cred Credential) ([]ModelInfo, error) {
	raw, err := c.getModelSource(ctx, c.endpoints.BuiltinModelsURL, "PromptCenter", nil, cred)
	if err != nil {
		return nil, err
	}
	if err := responseError(200, raw); err != nil {
		return nil, err
	}
	obj, err := requiredObject(raw)
	if err != nil {
		return nil, err
	}
	models, err := requiredArray[listedModel](obj["builtinModels"], maxDiscoveredModels)
	if err != nil {
		return nil, err
	}
	return convertListedModels(models, false, SourceBuiltin, c.now().UTC())
}

func (c *Client) discoverBenefitModels(ctx context.Context, cred Credential) ([]ModelInfo, error) {
	raw, err := c.getModelSource(ctx, c.endpoints.BenefitConfigURL, "", nil, cred)
	if err != nil {
		return nil, err
	}
	obj, err := requiredObject(raw)
	if err != nil {
		return nil, err
	}
	var code string
	if json.Unmarshal(obj["error_code"], &code) != nil {
		return nil, localError(KindProtocol)
	}
	if code != "0000" {
		if failure := responseError(200, raw); failure != nil {
			return nil, failure
		}
		return nil, localError(KindProtocol)
	}
	result, err := requiredObject(obj["result"])
	if err != nil {
		return nil, err
	}
	models, err := requiredArray[listedModel](result["models"], maxDiscoveredModels)
	if err != nil {
		return nil, err
	}
	// result.base_url is intentionally ignored: it cannot redirect credentials.
	return convertListedModels(models, true, SourceBenefit, c.now().UTC())
}

func convertListedModels(models []listedModel, benefit bool, source string, at time.Time) ([]ModelInfo, error) {
	out := make([]ModelInfo, 0, len(models))
	for _, model := range models {
		id := firstModelText(model.ID, model.Name)
		capabilities, err := modelCapabilities(source, at, model.SupportsImages)
		if err != nil {
			return nil, err
		}
		pricing, err := parseModelPricing(model.Credit, model.TimeSlots, at)
		if err != nil {
			return nil, err
		}
		if pricing != nil {
			pricing.Source = source
		}
		out = append(out, ModelInfo{ID: id, Name: firstModelText(model.Name, id), ContextWindow: model.ContextWindow, MaxTokens: model.MaxTokens, Benefit: benefit, Capabilities: capabilities, Pricing: pricing, MetadataObservedAt: at})
	}
	return validateDiscoveredModels(out)
}

func firstModelText(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func validDiscoveryID(id string, max int) bool {
	if len(id) == 0 || len(id) > max {
		return false
	}
	for i, ch := range id {
		if ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' {
			continue
		}
		if i > 0 && (ch == '-' || ch == '_' || ch == '.' || ch == ':') {
			continue
		}
		return false
	}
	return true
}

func validateDiscoveredModels(models []ModelInfo) ([]ModelInfo, error) {
	seen := map[string]bool{}
	out := make([]ModelInfo, 0, len(models))
	for _, model := range models {
		if !validDiscoveryID(model.ID, 160) || len(model.Name) > 512 || strings.TrimSpace(model.Name) != model.Name || model.ContextWindow < 0 || model.MaxTokens < 0 {
			return nil, localError(KindProtocol)
		}
		for _, ch := range model.Name {
			if unicode.IsControl(ch) {
				return nil, localError(KindProtocol)
			}
		}
		key := strings.ToLower(model.ID)
		if seen[key] {
			return nil, localError(KindProtocol)
		}
		seen[key] = true
		out = append(out, model)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}
