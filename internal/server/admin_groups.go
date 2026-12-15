package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"workbuddy2api/internal/codeartsruntime"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/provider"
)

// managedAccountRegion reads metadata only; CodeArts accounts never enter the
// concrete WorkBuddy pool. Reserved CodeArts identities fail closed when their
// authority is unavailable instead of being treated as unknown WorkBuddy IDs.
func (h *Handler) managedAccountRegion(ctx context.Context, uid string) (string, string, error) {
	if h.cfg.Pool != nil {
		if a := h.cfg.Pool.AuthByUID(uid); a != nil {
			return a.Region(), provider.WorkBuddy, nil
		}
	}
	if h.cfg.CodeArts != nil {
		if _, err := h.cfg.CodeArts.Get(ctx, uid); err == nil {
			return groups.RegionCN, provider.CodeArts, nil
		} else if !errors.Is(err, codeartsruntime.ErrNotFound) {
			return "", "", err
		}
	} else if strings.HasPrefix(uid, "ca_") {
		return "", "", codeartsruntime.ErrUnavailable
	}
	return "", "", groups.ErrNotFound
}

func (h *Handler) managedAccountGroups(uid, source string) []string {
	if source == provider.CodeArts {
		if h.cfg.Groups == nil {
			return []string{}
		}
		return append([]string{}, h.cfg.Groups.SnapshotAccountGroups()[uid]...)
	}
	if h.cfg.Groups != nil {
		return h.cfg.Groups.AccountGroups(uid)
	}
	return []string{groups.DefaultGroup}
}

// —— 分组管理（含区域 + 代理分组绑定） ——

// adminGroups GET 列表 / POST 新建（region 必填：cn|global）。
func (h *Handler) adminGroups(w http.ResponseWriter, r *http.Request) {
	if h.cfg.Groups == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "分组存储未启用"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		// 附带每组的账号数与密钥数，管理页直接可渲染。
		own := h.cfg.Groups.SnapshotAccountGroups()
		counts := map[string]int{}
		for _, gs := range own {
			for _, g := range gs {
				counts[g]++
			}
		}
		keyCounts := map[string]int{}
		for _, k := range h.cfg.Groups.ListKeys() {
			if k.Group != "" {
				keyCounts[k.Group]++
			}
		}
		items := make([]map[string]any, 0)
		for _, g := range h.cfg.Groups.ListDetailed() {
			items = append(items, map[string]any{
				"name":              g.Name,
				"default":           g.Default,
				"region":            g.Region,
				"accounts":          counts[g.Name],
				"keys":              keyCounts[g.Name],
				"proxy_bindings":    len(g.ProxyGroups),
				"proxy_binding_ids": g.ProxyGroups,
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{"groups": items})
	case http.MethodPost:
		var req struct {
			Name   string `json:"name"`
			Region string `json:"region"`
		}
		if err := jsonDecodeLimited(r, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确"})
			return
		}
		if req.Region != groups.RegionCN && req.Region != groups.RegionGlobal {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "新建分组必须指定区域（cn 或 global）"})
			return
		}
		h.accountAdminMu.Lock()
		defer h.accountAdminMu.Unlock()
		if err := h.cfg.Groups.CreateWithRegion(req.Name, req.Region); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "name": req.Name, "region": req.Region})
	default:
		w.Header().Set("Allow", "GET, POST")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

// adminGroup 单分组：PUT 改名/改区域 / DELETE 删除。
func (h *Handler) adminGroup(w http.ResponseWriter, r *http.Request) {
	if h.cfg.Groups == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "分组存储未启用"})
		return
	}
	name := r.PathValue("name")
	switch r.Method {
	case http.MethodPut:
		var req struct {
			Name   string `json:"name"`
			Region string `json:"region"`
		}
		if err := jsonDecodeLimited(r, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确"})
			return
		}
		// Serialize group changes with import planning and membership writes.
		h.accountAdminMu.Lock()
		defer h.accountAdminMu.Unlock()
		// 改区域（default 也可改区域；名字不可改）。
		if req.Region != "" {
			if err := h.setGroupRegionChecked(name, req.Region); err != nil {
				writeJSON(w, statusForGroupErr(err), map[string]string{"error": err.Error()})
				return
			}
		}
		if req.Name != "" && req.Name != name {
			if err := h.cfg.Groups.Rename(name, req.Name); err != nil {
				writeJSON(w, statusForGroupErr(err), map[string]string{"error": err.Error()})
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	case http.MethodDelete:
		h.accountAdminMu.Lock()
		defer h.accountAdminMu.Unlock()
		if err := h.cfg.Groups.Delete(name); err != nil {
			writeJSON(w, statusForGroupErr(err), map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		w.Header().Set("Allow", "PUT, DELETE")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

// Group membership keys can include a provider namespace. Keep them out
// of the bare UID management routes, even while the provider is disabled.
func (h *Handler) memberRegion(ctx context.Context, key string) (string, error) {
	if strings.HasPrefix(key, provider.Raccoon+"/") {
		return groups.RegionCN, nil
	}
	region, _, err := h.managedAccountRegion(ctx, key)
	return region, err
}

// setGroupRegionChecked 改分组区域（先校验成员账号与既有绑定）。
func (h *Handler) setGroupRegionChecked(name, region string) error {
	if region != groups.RegionCN && region != groups.RegionGlobal && region != groups.RegionAll {
		return fmt.Errorf("分组区域不合法（cn/global/all）")
	}
	if h.cfg.Groups == nil {
		return errors.New("分组存储未启用")
	}
	// 组内成员账号区域必须全部兼容（all 时任意；cn 组不能装 global 账号）。
	if region != groups.RegionAll {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var violating []string
		for uid := range h.cfg.Groups.AccountsInGroup(name) {
			accountRegion, err := h.memberRegion(ctx, uid)
			if errors.Is(err, groups.ErrNotFound) {
				continue
			}
			if err != nil {
				return errors.New("账号区域状态暂不可用，未修改分组")
			}
			if !groups.RegionCompatible(region, accountRegion) {
				violating = append(violating, uid)
			}
		}
		if len(violating) > 0 {
			return fmt.Errorf("分组 %s 内有 %d 个区域不匹配的账号（%s...），请先移出", name, len(violating), strings.Join(firstN(violating, 3), ", "))
		}
	}
	// 既有代理分组绑定必须与新区域兼容（组为 all 时均可；否则须同区）。
	if region != groups.RegionAll && h.cfg.ReqProxy != nil {
		binds := h.cfg.Groups.ProxyBindingsOf(name)
		var bad []string
		for _, pgID := range binds {
			for _, g := range h.cfg.ReqProxy.ProxyGroupsSnapshot() {
				if g.ID == pgID && !groups.RegionCompatible(region, g.Region) {
					bad = append(bad, fmt.Sprintf("%s(%s)", g.Name, g.Region))
				}
			}
		}
		if len(bad) > 0 {
			return fmt.Errorf("分组 %s 绑定的代理分组区域不匹配：%s；请先解绑", name, strings.Join(bad, ", "))
		}
	}
	return h.cfg.Groups.SetGroupRegion(name, region)
}

// firstN 取前 n 个（展示用）。
func firstN(in []string, n int) []string {
	if len(in) <= n {
		return in
	}
	return in[:n]
}

// adminAccountGroups GET 查 / PUT 改账号归属（带区域校验）。
func (h *Handler) adminAccountGroups(w http.ResponseWriter, r *http.Request) {
	if h.cfg.Groups == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "分组存储未启用"})
		return
	}
	uid := r.PathValue("uid")
	if err := h.ensureUnambiguousAccountID(r.Context(), uid); err != nil {
		if errors.Is(err, errAmbiguousAccountID) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "ambiguous_account_id"})
		} else {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "account_state_unavailable"})
		}
		return
	}
	_, source, err := h.managedAccountRegion(r.Context(), uid)
	if errors.Is(err, groups.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "账号状态暂不可用"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"uid": uid, "provider": source, "groups": h.managedAccountGroups(uid, source)})
	case http.MethodPut:
		var req struct {
			Groups []string `json:"groups"`
		}
		if err := jsonDecodeLimited(r, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确"})
			return
		}
		if source == provider.WorkBuddy {
			h.accountAdminMu.Lock()
			defer h.accountAdminMu.Unlock()
			if st, ok := h.cfg.Pool.Status(uid); !ok || st.Deleting {
				writeJSON(w, 409, map[string]string{"error": "account_changed"})
				return
			}
		}
		if err := h.setAccountGroupsChecked(uid, req.Groups); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if source == provider.WorkBuddy && h.finishManualGroups(uid) != nil {
			writeJSON(w, 503, map[string]string{"error": "group_update_pending"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "groups": h.managedAccountGroups(uid, source)})
	default:
		w.Header().Set("Allow", "GET, PUT")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

// setAccountGroupsChecked 账号入组（带区域校验）：
// 每个目标组的区域必须兼容账号区域（all 或同区）。
func (h *Handler) setAccountGroupsChecked(uid string, gs []string) error {
	if h.cfg.Groups == nil {
		return errors.New("分组存储未启用")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := h.ensureUnambiguousAccountID(ctx, uid); err != nil {
		return err
	}
	region, source, err := h.managedAccountRegion(ctx, uid)
	if errors.Is(err, groups.ErrNotFound) {
		return errors.New("账号不存在")
	}
	if err != nil {
		return errors.New("账号状态暂不可用")
	}
	if source == provider.CodeArts {
		if h.accountAdminMu != nil {
			h.accountAdminMu.Lock()
			defer h.accountAdminMu.Unlock()
		}
		if err := h.validateCodeArtsGroups(gs); err != nil {
			return errors.New("码道账号需使用兼容中国区的独立分组，不能加入 default")
		}
		// Two authorities cannot commit atomically. Stop new admission before
		// changing a group, and require a separate explicit re-enable action.
		if err := h.cfg.CodeArts.SetEnabled(ctx, uid, false); err != nil {
			return errors.New("码道账号状态更新失败，未修改分组")
		}
		return h.cfg.Groups.SetAccountGroups(uid, gs)
	}
	for _, g := range gs {
		gr := h.cfg.Groups.RegionOf(g)
		if !groups.RegionCompatible(gr, region) {
			return fmt.Errorf("账号 %s 是 %s 区，不能加入 %s 区分组 %q", uid, region, gr, g)
		}
	}
	return h.cfg.Groups.SetAccountGroups(uid, gs)
}

var errAmbiguousAccountID = errors.New("ambiguous_account_id")

// Groups.Store currently keys membership by the legacy bare UID. Do not let
// a composite provider identity mutate or read a membership shared by both.
func (h *Handler) ensureUnambiguousAccountID(ctx context.Context, uid string) error {
	if !strings.HasPrefix(uid, "ca_") {
		return nil
	}
	if h.cfg.Pool == nil {
		return nil
	}
	account := h.cfg.Pool.AuthByUID(uid)
	if h.cfg.Pool.SharedError() != nil {
		return codeartsruntime.ErrAuthority
	}
	if account == nil {
		return nil
	}
	if h.cfg.CodeArts == nil {
		if strings.HasPrefix(uid, "ca_") {
			return codeartsruntime.ErrUnavailable
		}
		return nil
	}
	_, err := h.cfg.CodeArts.Get(ctx, uid)
	if err == nil {
		return errAmbiguousAccountID
	}
	if errors.Is(err, codeartsruntime.ErrNotFound) {
		return nil
	}
	return err
}

// A WorkBuddy import must also reject a prospective collision before writing
// the first credential file or pool entry.
func (h *Handler) ensureWorkBuddyImportID(ctx context.Context, uid string) error {
	if !strings.HasPrefix(uid, "ca_") {
		return nil
	}
	if h.cfg.CodeArts == nil {
		if strings.HasPrefix(uid, "ca_") {
			return codeartsruntime.ErrUnavailable
		}
		return nil
	}
	_, err := h.cfg.CodeArts.Get(ctx, uid)
	if err == nil {
		return errAmbiguousAccountID
	}
	if errors.Is(err, codeartsruntime.ErrNotFound) {
		return nil
	}
	return err
}

// adminGroupProxyBindings GET 查 / PUT 改账号分组绑定的代理分组。
func (h *Handler) adminGroupProxyBindings(w http.ResponseWriter, r *http.Request) {
	if h.cfg.Groups == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "分组存储未启用"})
		return
	}
	name := r.PathValue("name")
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"name": name, "proxy_groups": h.cfg.Groups.ProxyBindingsOf(name)})
	case http.MethodPut:
		var req struct {
			ProxyGroups []string `json:"proxy_groups"`
		}
		if err := jsonDecodeLimited(r, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确"})
			return
		}
		// 校验：每个 pgID 必须存在且区域与账号分组兼容（all 时任意）。
		groupRegion := h.cfg.Groups.RegionOf(name)
		if h.cfg.ReqProxy != nil {
			known := map[string]string{}
			for _, g := range h.cfg.ReqProxy.ProxyGroupsSnapshot() {
				known[g.ID] = g.Region
			}
			for _, pgID := range req.ProxyGroups {
				pgr, ok := known[pgID]
				if !ok {
					returnJSONErr(w, http.StatusBadRequest, fmt.Sprintf("代理分组 %s 不存在", pgID))
					return
				}
				if !groups.RegionCompatible(groupRegion, pgr) {
					returnJSONErr(w, http.StatusBadRequest,
						fmt.Sprintf("代理分组 %s 是 %s 区，不能绑定到 %s 区的账号分组 %q", pgID, pgr, groupRegion, name))
					return
				}
			}
		}
		if err := h.cfg.Groups.SetProxyBindings(name, req.ProxyGroups); err != nil {
			writeJSON(w, statusForGroupErr(err), map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "proxy_groups": h.cfg.Groups.ProxyBindingsOf(name)})
	default:
		w.Header().Set("Allow", "GET, PUT")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

// returnJSONErr 统一错误 JSON 输出小助手。
func returnJSONErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// adminAutoDetectRegions 迁移辅助：按组内成员账号区域自动识别。
// 纯 CN 组→cn；纯 global 组→global；混合/空组跳过。返回每组的识别结果。
func (h *Handler) adminAutoDetectRegions(w http.ResponseWriter, r *http.Request) {
	if h.cfg.Groups == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "分组存储未启用"})
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if h.cfg.Pool == nil && h.cfg.CodeArts == nil && h.cfg.Raccoon == nil {
		returnJSONErr(w, http.StatusServiceUnavailable, "账号池未启用")
		return
	}
	type result struct {
		Name   string `json:"name"`
		Region string `json:"region"`
		Action string `json:"action"` // set|skipped
		Reason string `json:"reason,omitempty"`
	}
	var out []result
	for _, g := range h.cfg.Groups.ListDetailed() {
		if g.Region != groups.RegionAll {
			out = append(out, result{Name: g.Name, Region: g.Region, Action: "skipped", Reason: "已设置"})
			continue
		}
		cn, global := 0, 0
		for uid := range h.cfg.Groups.AccountsInGroup(g.Name) {
			region, err := h.memberRegion(r.Context(), uid)
			if errors.Is(err, groups.ErrNotFound) {
				continue
			}
			if err != nil {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "账号区域状态暂不可用，请稍后重试"})
				return
			}
			switch region {
			case groups.RegionCN:
				cn++
			case groups.RegionGlobal:
				global++
			}
		}
		switch {
		case cn > 0 && global == 0:
			if err := h.setGroupRegionChecked(g.Name, groups.RegionCN); err != nil {
				out = append(out, result{Name: g.Name, Action: "skipped", Reason: err.Error()})
				continue
			}
			out = append(out, result{Name: g.Name, Region: groups.RegionCN, Action: "set"})
		case global > 0 && cn == 0:
			if err := h.setGroupRegionChecked(g.Name, groups.RegionGlobal); err != nil {
				out = append(out, result{Name: g.Name, Action: "skipped", Reason: err.Error()})
				continue
			}
			out = append(out, result{Name: g.Name, Region: groups.RegionGlobal, Action: "set"})
		case cn == 0 && global == 0:
			out = append(out, result{Name: g.Name, Action: "skipped", Reason: "组内无账号"})
		default:
			out = append(out, result{Name: g.Name, Action: "skipped", Reason: "组内 CN/国际账号混合"})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "results": out})
}

func statusForGroupErr(err error) int {
	switch {
	case errors.Is(err, groups.ErrImmutable):
		return http.StatusForbidden
	case errors.Is(err, groups.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, groups.ErrGroupInUse):
		return http.StatusConflict
	}
	return http.StatusBadRequest
}

// —— 密钥管理 ——

// adminKeys GET 列表（脱敏）/ POST 创建（完整密钥只在响应里出现一次）。
func (h *Handler) adminKeys(w http.ResponseWriter, r *http.Request) {
	if h.cfg.Groups == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "分组存储未启用"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"keys": h.cfg.Groups.ListKeys()})
	case http.MethodPost:
		var req struct {
			Name      string   `json:"name"`
			Group     string   `json:"group"`
			Providers []string `json:"providers"`
		}
		if err := jsonDecodeLimited(r, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确"})
			return
		}
		if req.Group == "" {
			req.Group = groups.DefaultGroup
		}
		req.Group = strings.TrimSpace(req.Group)
		if provider.Allows(req.Providers, provider.CodeArts) && req.Group == groups.DefaultGroup {
			writeJSON(w, 400, map[string]string{"error": "码道 Key 必须绑定独立分组"})
			return
		}
		k, err := h.cfg.Groups.CreateKeyWithProviders(req.Name, req.Group, req.Providers)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "id": k.ID, "key": k.Key, "name": k.Name, "group": k.Group,
			"note":      "完整密钥仅此一次回显，请立即保存",
			"providers": k.Providers,
		})
	default:
		w.Header().Set("Allow", "GET, POST")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

// adminKey 单密钥：PUT 改备注/改绑分组 / DELETE 删除。
func (h *Handler) adminKey(w http.ResponseWriter, r *http.Request) {
	if h.cfg.Groups == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "分组存储未启用"})
		return
	}
	id := r.PathValue("id")
	switch r.Method {
	case http.MethodPut:
		var req struct {
			Name      string    `json:"name"`
			Group     string    `json:"group"`
			Providers *[]string `json:"providers"`
		}
		if err := jsonDecodeLimited(r, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确"})
			return
		}
		effectiveProviders := []string(nil)
		if req.Providers != nil {
			effectiveProviders = *req.Providers
		} else {
			for _, key := range h.cfg.Groups.ListKeys() {
				if key.ID == id {
					effectiveProviders = key.Providers
					break
				}
			}
		}
		req.Group = strings.TrimSpace(req.Group)
		if provider.Allows(effectiveProviders, provider.CodeArts) && (req.Group == "" || req.Group == groups.DefaultGroup) {
			writeJSON(w, 400, map[string]string{"error": "码道 Key 必须绑定独立分组"})
			return
		}
		if err := h.cfg.Groups.UpdateKeyWithProviders(id, req.Name, req.Group, req.Providers); err != nil {
			writeJSON(w, statusForGroupErr(err), map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	case http.MethodDelete:
		if err := h.cfg.Groups.DeleteKey(id); err != nil {
			writeJSON(w, statusForGroupErr(err), map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		w.Header().Set("Allow", "PUT, DELETE")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

// jsonDecodeLimited 限长解码 JSON body。
func jsonDecodeLimited(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(v)
}
