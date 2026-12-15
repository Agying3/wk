package groups

import (
	"fmt"
	"slices"
	"strings"
)

// ChangeAccounts reads, merges, validates and commits memberships under one
// authority transaction. Only account-groups.json is written, once; a write
// failure leaves the in-memory memberships unchanged. Invalid accounts do not
// block valid ones.
func (s *Store) ChangeAccounts(regions map[string]string, targets []string, mode string) (map[string]error, error) {
	if mode != "replace" && mode != "append" && mode != "remove" {
		return nil, fmt.Errorf("分组操作必须为 replace、append 或 remove")
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("请选择目标分组")
	}
	results := make(map[string]error, len(regions))
	validated := false
	err := s.changeMemberships(func(current *Store) (map[string][]string, error) {
		valid := make(map[string]bool, len(current.groups))
		for _, group := range current.groups {
			valid[group] = true
		}
		for _, target := range targets {
			if !valid[strings.TrimSpace(target)] {
				return nil, fmt.Errorf("目标分组不存在")
			}
		}
		validated = true
		targets = cleanGroups(targets, valid)
		next := copyMemberships(current.accountOf)
		changed := false
		for uid, region := range regions {
			before := current.membershipForChange(uid, true)
			var candidate []string
			switch mode {
			case "replace":
				candidate = targets
			case "append":
				candidate = append(slices.Clone(before), targets...)
			case "remove":
				for _, group := range before {
					if !slices.Contains(targets, group) {
						candidate = append(candidate, group)
					}
				}
			}
			if mode == "remove" && len(before) > 0 && len(candidate) == 0 {
				candidate = []string{DefaultGroup}
			}
			candidate = cleanGroups(candidate, valid)
			var issue error
			for _, group := range candidate {
				groupRegion := current.regions[group]
				if groupRegion != "" && !RegionCompatible(groupRegion, region) {
					issue = fmt.Errorf("账号区域与分组 %s 不兼容", group)
					break
				}
			}
			results[uid] = issue
			if issue == nil && !slices.Equal(current.accountOf[uid], candidate) {
				next[uid] = candidate
				changed = true
			}
		}
		if !changed {
			return nil, nil
		}
		return next, nil
	})
	if err != nil {
		if !validated {
			return results, err
		}
		return results, fmt.Errorf("分组保存失败，当前批次未修改")
	}
	return results, nil
}
