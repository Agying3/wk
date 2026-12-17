package provider

import (
	"errors"
	"strings"
)

// Forwarded means the gateway preserves this input without claiming that every
// upstream model accepts it. Account/model-specific checks remain in runtimes.
type InputSupport uint8

const (
	InputUnspecified InputSupport = iota
	InputSupported
	InputForwarded
	InputUnsupported
)

type Capabilities struct {
	Chat, Responses, Messages          bool
	Tools, Images, Audio, Files, Video InputSupport
	RawPassthrough                     bool
}

type Definition struct {
	ID             string
	Prefix         string // Only explicit reserved prefixes change model ownership.
	InvalidModel   string
	ValidateNative func(string) bool
	SessionPrefix  string
	HistoryPrefix  string
	GroupPrefix    string
	Capabilities   Capabilities
}

func (d Definition) GroupKey(id string) string { return d.GroupPrefix + id }
func (d Definition) HistoryOwner(owner string) string {
	if owner == "" {
		return ""
	}
	return d.HistoryPrefix + owner
}

// Registry is immutable after construction, without a global extension point.
// An extra test namespace cannot change another Handler's routing.
type Registry struct {
	definitions []Definition
	fallback    Definition
}

func NewRegistry(definitions ...Definition) (*Registry, error) {
	r := &Registry{}
	ids, prefixes := map[string]bool{}, map[string]bool{}
	sessions, histories, groups := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, d := range definitions {
		if d.ID == "" || strings.ContainsAny(d.ID, "/ \t\r\n\x00") || ids[d.ID] || d.ValidateNative == nil {
			return nil, errors.New("invalid provider definition")
		}
		if d.Prefix == "" {
			if d.ID != WorkBuddy || r.fallback.ID != "" {
				return nil, errors.New("invalid fallback provider")
			}
			r.fallback = d
		} else {
			if d.Prefix != d.ID+"/" || prefixes[d.Prefix] {
				return nil, errors.New("invalid provider prefix")
			}
			prefixes[d.Prefix] = true
		}
		if d.ID != WorkBuddy && d.ID != CodeArts && d.ID != Raccoon && (d.SessionPrefix == "" || d.HistoryPrefix == "" || d.GroupPrefix == "") {
			return nil, errors.New("new provider must declare isolated namespaces")
		}
		for _, namespace := range []struct {
			value string
			seen  map[string]bool
		}{{d.SessionPrefix, sessions}, {d.HistoryPrefix, histories}, {d.GroupPrefix, groups}} {
			if namespace.value == "" {
				continue
			} // Deliberate legacy compatibility.
			if namespace.seen[namespace.value] {
				return nil, errors.New("provider namespace collision")
			}
			namespace.seen[namespace.value] = true
		}
		ids[d.ID] = true
		r.definitions = append(r.definitions, d)
	}
	if r.fallback.ID == "" {
		return nil, errors.New("missing legacy provider")
	}
	return r, nil
}

func (r *Registry) Definitions() []Definition { return append([]Definition(nil), r.definitions...) }
func (r *Registry) Definition(id string) (Definition, bool) {
	for _, d := range r.definitions {
		if d.ID == id {
			return d, true
		}
	}
	return Definition{}, false
}

// Resolve retains the owning definition on invalid input. A malformed reserved
// model never falls through to another provider.
func (r *Registry) Resolve(id string) (Model, Definition, error) {
	id = strings.TrimSpace(id)
	d := r.fallback
	for _, candidate := range r.definitions {
		if candidate.Prefix != "" && strings.HasPrefix(id, candidate.Prefix) {
			d = candidate
			break
		}
	}
	native := strings.TrimPrefix(id, d.Prefix)
	m := Model{Provider: d.ID, Native: native, Public: id}
	if id == "" {
		return m, d, errors.New("model must be a non-empty string")
	}
	if !d.ValidateNative(native) {
		return m, d, errors.New(d.InvalidModel)
	}
	return m, d, nil
}

func builtinDefinitions() []Definition {
	protocols := Capabilities{Chat: true, Responses: true, Messages: true, Tools: InputSupported, Images: InputSupported, Audio: InputUnsupported, Files: InputUnsupported, Video: InputUnsupported}
	wb := protocols
	wb.Audio, wb.Files, wb.Video, wb.RawPassthrough = InputForwarded, InputForwarded, InputForwarded, true
	rc := protocols
	rc.Images, rc.Audio, rc.Files, rc.Video = InputForwarded, InputForwarded, InputForwarded, InputForwarded
	return []Definition{
		{ID: WorkBuddy, InvalidModel: "model must be a non-empty string", ValidateNative: func(s string) bool { return s != "" }, Capabilities: wb},
		{ID: Raccoon, Prefix: "raccoon/", InvalidModel: "invalid Raccoon model ID", ValidateNative: func(s string) bool {
			return s != "" && !strings.ContainsAny(s, " \t\r\n\x00") && !strings.HasPrefix(s, "/")
		}, SessionPrefix: "provider:raccoon:v1:", HistoryPrefix: "raccoon:", GroupPrefix: "raccoon/", Capabilities: rc},
		{ID: CodeArts, Prefix: "codearts/", InvalidModel: "invalid CodeArts model ID", ValidateNative: func(s string) bool { return s != "" && !strings.ContainsAny(s, "\r\n\x00") }, SessionPrefix: "provider:codearts:v1:", Capabilities: protocols},
	}
}

var builtinRegistry = func() *Registry {
	registry, err := NewRegistry(builtinDefinitions()...)
	if err != nil {
		panic(err)
	}
	return registry
}()

func BuiltinRegistry() *Registry       { return builtinRegistry }
func BuiltinDefinitions() []Definition { return builtinRegistry.Definitions() }
