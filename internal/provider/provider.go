// Package provider owns public model namespaces and explicit provider grants.
// It deliberately does not store credentials or vendor-specific account types.
package provider

import "errors"

const WorkBuddy = "workbuddy"
const CodeArts = "codearts"
const Raccoon = "raccoon"

// GroupKey uses a separator forbidden in legacy file-backed UIDs.
func GroupKey(source, id string) string {
	if definition, ok := builtinRegistry.Definition(source); ok {
		return definition.GroupKey(id)
	}
	return id
}

type Model struct {
	Provider string
	Native   string
	Public   string
}

// Parse keeps historical bare WorkBuddy model IDs unchanged. CodeArts is
// opt-in through its reserved namespace; names never fall across providers.
func Parse(id string) (Model, error) {
	model, _, err := builtinRegistry.Resolve(id)
	if err != nil {
		return Model{}, err
	}
	return model, nil
}

// Grants interprets absent legacy grants as WorkBuddy only, never all vendors.
// A nil result is invalid only when the caller supplied an explicit empty list.
func Grants(ids []string) ([]string, error) {
	if ids == nil {
		return []string{WorkBuddy}, nil
	}
	if len(ids) == 0 {
		return nil, errors.New("at least one provider is required")
	}
	seen := map[string]bool{}
	out := []string{}
	for _, id := range ids {
		if id != WorkBuddy && id != CodeArts && id != Raccoon {
			return nil, errors.New("unknown provider")
		}
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out, nil
}

func Allows(ids []string, id string) bool {
	if ids == nil {
		return id == WorkBuddy
	}
	for _, value := range ids {
		if value == id {
			return true
		}
	}
	return false
}
