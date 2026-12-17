package server

import (
	"net/http"

	"workbuddy2api/internal/provider"
)

func newBuiltinProviderRegistry() *providerRegistry {
	workbuddy, _ := provider.BuiltinRegistry().Definition(provider.WorkBuddy)
	raccoon, _ := provider.BuiltinRegistry().Definition(provider.Raccoon)
	codearts, _ := provider.BuiltinRegistry().Definition(provider.CodeArts)
	modules := []providerModule{workBuddyProvider(workbuddy), raccoonProvider(raccoon), codeArtsProvider(codearts)}
	r, err := newProviderRegistry(modules...)
	if err != nil {
		panic(err)
	} // Static program definitions, never configuration.
	return r
}

// Build after package initialization. The adapter methods themselves call
// providers() when resolving identities, so a variable initializer would cycle.
var builtinProviderRegistry *providerRegistry

func init() { builtinProviderRegistry = newBuiltinProviderRegistry() }

func providerNoopDocument(map[string]any) error          { return nil }
func providerNoopSession(*Handler, map[string]any) error { return nil }
func builtinProviderAllowed(id string) func(requestScope) bool {
	return func(s requestScope) bool { return providerAllowed(s, id) }
}
func providerAlwaysEnabled(*Handler) bool { return true }

func workBuddyProvider(d provider.Definition) providerModule {
	return providerModule{
		definition: d, enabled: providerAlwaysEnabled, allowed: builtinProviderAllowed(d.ID),
		accounts: (*Handler).allowSet, models: (*Handler).workbuddyModelsForRequest,
		beforeSession: providerNoopDocument, validateResponses: providerNoopDocument,
		prepareSession: func(h *Handler, doc map[string]any) error {
			if h.cfg.Upstream == nil {
				return nil
			}
			_, err := h.cfg.Upstream.PrepareChatBodyWithRewrite(doc, nil)
			return err
		},
		prepare: prepareWorkBuddyRequest,
		chat: func(h *Handler, w http.ResponseWriter, r *http.Request, body []byte, doc map[string]any, _ provider.Model) {
			h.workBuddyChat(w, r, body, doc)
		},
	}
}

func raccoonProvider(d provider.Definition) providerModule {
	return providerModule{
		definition: d, enabled: func(h *Handler) bool { return h.cfg.Raccoon != nil }, allowed: builtinProviderAllowed(d.ID),
		accounts: (*Handler).raccoonAllow, models: (*Handler).raccoonModels,
		beforeSession: normalizeRaccoonTranscript, prepareSession: providerNoopSession, validateResponses: providerNoopDocument,
		prepare: prepareRaccoonRequest,
		chat: func(h *Handler, w http.ResponseWriter, r *http.Request, _ []byte, doc map[string]any, ref provider.Model) {
			h.raccoonChat(w, r, doc, ref)
		},
	}
}

func codeArtsProvider(d provider.Definition) providerModule {
	return providerModule{
		definition: d, enabled: func(h *Handler) bool { return h.cfg.CodeArts != nil }, allowed: builtinProviderAllowed(d.ID),
		accounts: (*Handler).allowSet,
		models: func(h *Handler, r *http.Request) []map[string]any {
			models, err := h.cfg.CodeArts.Models(r.Context(), h.allowSet(scopeFromRequest(r)))
			if err != nil {
				return nil
			}
			out := make([]map[string]any, 0, len(models))
			for _, model := range models {
				out = append(out, map[string]any{"id": model.ID, "object": "model", "owned_by": d.ID, "provider": d.ID, "native_model": model.NativeID})
			}
			return out
		},
		beforeSession: providerNoopDocument, prepareSession: providerNoopSession,
		validateResponses: func(in map[string]any) error { return validateCodeArtsResponseInput(in["input"]) },
		prepare:           prepareCodeArtsRequest, inputError: codeArtsUnsupportedInput,
		chat: func(h *Handler, w http.ResponseWriter, r *http.Request, body []byte, doc map[string]any, ref provider.Model) {
			h.codeArtsChat(w, r, body, doc, ref)
		},
	}
}
