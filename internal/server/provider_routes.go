package server

import (
	"errors"
	"net/http"
	"strings"

	"workbuddy2api/internal/provider"
)

func providerAllowed(scope requestScope, id string) bool {
	if id == "" {
		id = provider.WorkBuddy
	}
	if scope.adminKey || scope.kind == "admin" && scope.keyID == "" || scope.kind == "playground" {
		return true
	}
	return provider.Allows(scope.providers, id)
}

type providerPrepared struct {
	Body     []byte
	Document map[string]any
}

// Each adapter supplies admission and account projection explicitly. Merely
// reserving a namespace is insufficient to make a provider available.
type providerModule struct {
	definition        provider.Definition
	enabled           func(*Handler) bool
	allowed           func(requestScope) bool
	accounts          func(*Handler, requestScope) map[string]bool
	models            func(*Handler, *http.Request) []map[string]any
	chat              func(*Handler, http.ResponseWriter, *http.Request, []byte, map[string]any, provider.Model)
	prepare           func(*Handler, map[string]any, *http.Request, requestSession) (providerPrepared, error)
	beforeSession     func(map[string]any) error
	prepareSession    func(*Handler, map[string]any) error
	validateResponses func(map[string]any) error
	inputError        func() error
}

type providerRegistry struct {
	names   *provider.Registry
	modules map[string]providerModule
	order   []string
}

func newProviderRegistry(modules ...providerModule) (*providerRegistry, error) {
	r := &providerRegistry{modules: map[string]providerModule{}}
	definitions := make([]provider.Definition, 0, len(modules))
	for _, m := range modules {
		if m.enabled == nil || m.allowed == nil || m.accounts == nil || m.models == nil || m.chat == nil || m.prepare == nil || m.prepareSession == nil || m.validateResponses == nil || m.beforeSession == nil {
			return nil, errors.New("incomplete provider adapter")
		}
		definitions = append(definitions, m.definition)
		r.modules[m.definition.ID] = m
		r.order = append(r.order, m.definition.ID)
	}
	var err error
	r.names, err = provider.NewRegistry(definitions...)
	if err != nil {
		return nil, err
	}
	return r, nil
}

// Handlers share the immutable built-ins unless an explicitly assembled
// registry is installed before serving. There is no global registration API.
func (h *Handler) providers() *providerRegistry {
	if h.providerRoutes != nil {
		return h.providerRoutes
	}
	return builtinProviderRegistry
}

func (h *Handler) modelsForRequest(r *http.Request) []map[string]any {
	out := []map[string]any{}
	registry := h.providers()
	for _, id := range registry.order {
		module := registry.modules[id]
		if module.enabled(h) && module.allowed(scopeFromRequest(r)) {
			out = append(out, module.models(h, r)...)
		}
	}
	return out
}

func providerSupports(c provider.Capabilities, path string) bool {
	switch {
	case strings.HasSuffix(path, "/responses"):
		return c.Responses
	case strings.HasSuffix(path, "/messages"):
		return c.Messages
	default:
		return c.Chat
	}
}

func (h *Handler) dispatchProviderChat(w http.ResponseWriter, r *http.Request, body []byte, bodyDoc map[string]any) {
	modelID, _ := bodyDoc["model"].(string)
	registry := h.providers()
	ref, definition, err := registry.names.Resolve(modelID)
	// Missing legacy models retain their historical validation inside Chat.
	if err != nil && definition.Prefix != "" {
		writeOpenAIError(w, 400, "invalid_model", definition.InvalidModel)
		return
	}
	module := registry.modules[definition.ID]
	if !module.allowed(scopeFromRequest(r)) {
		writeOpenAIError(w, 403, "provider_not_allowed", "API key does not grant this provider")
		return
	}
	if !providerSupports(definition.Capabilities, r.URL.Path) {
		writeOpenAIError(w, 400, "provider_protocol_not_supported", "Provider does not support this protocol")
		return
	}
	if definition.Prefix != "" {
		bodyDoc["model"] = ref.Public
	}
	if !definition.Capabilities.RawPassthrough {
		r = r.Clone(r.Context())
		r.Header = r.Header.Clone()
		r.Header.Set("X-WorkBuddy-Passthrough", "false")
	}
	// Runtime availability is checked inside the legacy Chat adapter after its
	// statistic exists, preserving failed-request logs and existing error codes.
	module.chat(h, w, r, body, bodyDoc, ref)
}

func (h *Handler) providerHistoryOwner(chatDoc map[string]any, owner string) string {
	model, _ := chatDoc["model"].(string)
	_, definition, _ := h.providers().names.Resolve(model)
	return definition.HistoryOwner(owner)
}

func (h *Handler) validateProviderResponseInput(in map[string]any) error {
	model, _ := in["model"].(string)
	_, definition, _ := h.providers().names.Resolve(model)
	module := h.providers().modules[definition.ID]
	if !definition.Capabilities.Responses {
		return errors.New("provider does not support Responses")
	}
	if err := module.validateResponses(in); err != nil {
		return err
	}
	if unsupportedProviderInput(definition.Capabilities, in) {
		return module.unsupportedInputError()
	}
	return nil
}

func (h *Handler) prepareProviderRequest(id string, doc map[string]any, r *http.Request, resolved requestSession) (providerPrepared, error) {
	module, ok := h.providers().modules[id]
	if !ok {
		return providerPrepared{}, errors.New("unknown provider")
	}
	if unsupportedProviderInput(module.definition.Capabilities, doc) {
		return providerPrepared{}, module.unsupportedInputError()
	}
	return module.prepare(h, doc, r, resolved)
}

func (h *Handler) normalizeProviderTranscript(id string, doc map[string]any) error {
	module, ok := h.providers().modules[id]
	if !ok {
		return errors.New("unknown provider")
	}
	return module.beforeSession(doc)
}

// Recheck grants and account projection before each send. Runtime-specific
// eligibility, credential generations and lease checks remain at the call site.
func (h *Handler) providerCurrentAllow(r *http.Request, id string) (map[string]bool, error) {
	scope, err := h.currentProviderScope(r)
	if err != nil {
		return nil, err
	}
	module, ok := h.providers().modules[id]
	if !ok || !module.allowed(scope) {
		return nil, errors.New("provider_not_allowed")
	}
	return module.accounts(h, scope), nil
}
