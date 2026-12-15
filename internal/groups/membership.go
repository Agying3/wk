package groups

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"workbuddy2api/internal/provider"
)

var ErrInvalidMembership = errors.New("invalid account groups")
var ErrMembershipChanged = errors.New("account_groups_changed")

// EqualMemberships compares group sets without mutating caller inputs.
func EqualMemberships(a, b []string) bool {
	left, right := slices.Clone(a), slices.Clone(b)
	slices.Sort(left)
	slices.Sort(right)
	return slices.Equal(slices.Compact(left), slices.Compact(right))
}

// ResumeAccountGroups never replaces an existing administrator assignment.
func (s *Store) ResumeAccountGroups(uid, source, region string, names []string) error {
	return s.changeAccountGroups(uid, source, region, names, "resume")
}

// changeMemberships reads and writes the membership authority in one transaction.
// An overlap peer must not merge a previously loaded file snapshot into a later
// write. The callback only builds a replacement; failed writes do not publish it.
func (s *Store) changeMemberships(change func(*Store) (map[string][]string, error)) error {
	return s.writeFresh(func(current *Store) error {
		next, err := change(current)
		if err != nil || next == nil {
			return err
		}
		// Legacy writers also use this path. Check changed entries only, so
		// an existing incompatible membership can still be repaired or removed.
		for key, names := range next {
			if !strings.HasPrefix(key, provider.Raccoon+"/") || slices.Equal(names, current.accountOf[key]) {
				continue
			}
			for _, name := range names {
				if current.regions[name] == RegionGlobal {
					return ErrInvalidMembership
				}
			}
		}
		raw, err := json.MarshalIndent(next, "", "  ")
		if err != nil {
			return err
		}
		if err := writeFileAtomic(current.accFp, append(raw, '\n')); err != nil {
			return err
		}
		current.accountOf, current.dirtyAcc = next, false
		return nil
	})
}

func copyMemberships(source map[string][]string) map[string][]string {
	next := make(map[string][]string, len(source)+1)
	for uid, names := range source {
		next[uid] = names
	}
	return next
}

func (s *Store) membershipForChange(uid string, implicitDefault bool) []string {
	if current, exists := s.accountOf[uid]; exists {
		return current
	}
	if implicitDefault {
		return []string{DefaultGroup}
	}
	return []string{}
}

// ChangeAccountGroups preserves provider-specific defaults while atomically
// merging one composite account's current memberships. Account existence and
// the CodeArts disable-first transition remain the management caller's job.
func (s *Store) ChangeAccountGroups(uid, source, region string, names []string, mode string) error {
	if mode != "replace" && mode != "append" && mode != "add" && mode != "remove" {
		return ErrInvalidMembership
	}
	return s.changeAccountGroups(uid, source, region, names, mode)
}

func (s *Store) changeAccountGroups(uid, source, region string, names []string, mode string) error {
	if uid == "" || source != provider.WorkBuddy && source != provider.CodeArts && source != provider.Raccoon {
		return ErrInvalidMembership
	}
	if mode == "add" {
		mode = "append"
	}
	if mode != "replace" && mode != "append" && mode != "remove" && mode != "resume" {
		return ErrInvalidMembership
	}
	return s.changeMemberships(func(current *Store) (map[string][]string, error) {
		valid := make(map[string]bool, len(current.groups))
		for _, name := range current.groups {
			valid[name] = true
		}
		for _, name := range names {
			if mode != "remove" && !valid[strings.TrimSpace(name)] {
				return nil, ErrInvalidMembership
			}
		}
		targets := cleanGroups(names, valid)
		before := current.membershipForChange(uid, source == provider.WorkBuddy)
		var candidate []string
		switch mode {
		case "replace", "resume":
			candidate = targets
		case "append":
			candidate = append(slices.Clone(before), targets...)
		case "remove":
			for _, name := range before {
				if !slices.Contains(targets, name) {
					candidate = append(candidate, name)
				}
			}
			if source == provider.WorkBuddy && len(before) > 0 && len(candidate) == 0 {
				candidate = []string{DefaultGroup}
			}
		}
		candidate = cleanGroups(candidate, valid)
		if source == provider.Raccoon && len(candidate) == 0 {
			candidate = []string{DefaultGroup}
		}
		for _, name := range candidate {
			groupRegion := current.regions[name]
			if groupRegion == "" {
				groupRegion = RegionAll
			}
			if source == provider.CodeArts && name == DefaultGroup || !RegionCompatible(groupRegion, region) {
				return nil, fmt.Errorf("%w: incompatible group %s", ErrInvalidMembership, name)
			}
		}
		if existing, exists := current.accountOf[uid]; mode == "resume" && exists {
			if !EqualMemberships(existing, candidate) {
				return nil, ErrMembershipChanged
			}
			return nil, nil
		}
		if existing, exists := current.accountOf[uid]; exists && slices.Equal(existing, candidate) {
			return nil, nil
		}
		next := copyMemberships(current.accountOf)
		next[uid] = candidate
		return next, nil
	})
}
