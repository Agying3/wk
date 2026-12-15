// Package provider owns public model namespaces and explicit provider grants.
// It deliberately does not store credentials or vendor-specific account types.
package provider

import (
	"errors"
	"strings"
)

const WorkBuddy = "workbuddy"
const CodeArts = "codearts"
const Raccoon = "raccoon"

// GroupKey uses a separator forbidden in legacy file-backed UIDs.
func GroupKey(source, id string) string {
	if source == Raccoon {
		return Raccoon + "/" + id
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
	id = strings.TrimSpace(id)
	if id == "" {
		return Model{}, errors.New("model must be a non-empty string")
	}
	m := Model{Provider: WorkBuddy, Native: id, Public: id}
	if strings.HasPrefix(id, Raccoon+"/") {
		m.Provider, m.Native = Raccoon, strings.TrimPrefix(id, Raccoon+"/")
		if m.Native == "" || strings.ContainsAny(m.Native, " \t\r\n\x00") || strings.HasPrefix(m.Native, "/") {
			return Model{}, errors.New("invalid Raccoon model ID")
		}
	}
	if strings.HasPrefix(id, CodeArts+"/") {
		m.Provider, m.Native = CodeArts, strings.TrimPrefix(id, CodeArts+"/")
		if m.Native == "" || strings.ContainsAny(m.Native, "\r\n\x00") {
			return Model{}, errors.New("invalid CodeArts model ID")
		}
	}
	return m, nil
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
