package server

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"workbuddy2api/internal/device"
	"workbuddy2api/internal/pool"
)

// The list omits zero-valued optional fields to stay compact. A detail view
// must distinguish a known zero from an unavailable value.
type accountDetailsStatus struct {
	pool.Status
	SuccessCount        int64 `json:"success_count"`
	ErrTotal            int64 `json:"err_total"`
	RiskStrikes         int   `json:"risk_strikes"`
	CoolRemaining       int64 `json:"cool_remaining_sec"`
	CapacitySize        int64 `json:"capacity_size"`
	CapacityRemain      int64 `json:"capacity_remain"`
	CapacityUsed        int64 `json:"capacity_used"`
	CycleCapacitySize   int64 `json:"cycle_capacity_size"`
	CycleCapacityRemain int64 `json:"cycle_capacity_remain"`
	CycleCapacityUsed   int64 `json:"cycle_capacity_used"`
}

// A separate admin-only projection keeps credentials and detailed device
// metadata out of the lightweight /status response. Reading never initializes
// device identities or saves a legacy device profile.
type accountDeviceDetails struct {
	ProfileSource   string `json:"profile_source"`
	IdentityPresent bool   `json:"identity_present"`
	Profile         struct {
		Version   int    `json:"version"`
		Platform  string `json:"platform"`
		Arch      string `json:"arch"`
		OSVersion string `json:"os_version"`
		CPUModel  string `json:"cpu_model"`
		CPUCores  int    `json:"cpu_cores"`
		MemoryGiB int    `json:"memory_gib"`
		Timezone  string `json:"timezone"`
	} `json:"profile"`
	Identifiers struct {
		DeviceIdentity string `json:"device_identity"`
		MachineID      string `json:"machine_id"`
		SessionID      string `json:"session_id"`
		CLISessionID   string `json:"cli_session_id"`
		WebMachineID   string `json:"web_machine_id"`
		MPMachineID    string `json:"mp_machine_id"`
	} `json:"identifiers"`
}

func maskAccountDeviceID(value string) string {
	if value == "" {
		return ""
	}
	if len(value) <= 8 {
		return "已设置"
	}
	return value[:4] + "…" + value[len(value)-4:]
}

func accountDisplayDomain(raw string) string {
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	return strings.ToLower(u.Host)
}

func (h *Handler) accountDetails(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	details, err := h.workBuddyAccountDetails(r.Context(), r.PathValue("uid"))
	if err != nil {
		e := registryError(err)
		writeJSON(w, e.status, map[string]string{"error": e.code})
		return
	}
	writeJSON(w, 200, details)
}

// Query projection shared by the legacy and composite APIs. It never creates
// device identities and does not depend on an HTTP request or response.
func (h *Handler) workBuddyAccountDetails(ctx context.Context, uid string) (map[string]any, error) {
	if h.cfg.Pool == nil {
		return nil, &registryActionError{503, "账号池未启用", true}
	}
	a := h.cfg.Pool.AuthByUID(uid)
	if h.cfg.Pool.SharedError() != nil {
		return nil, &registryActionError{503, "账号池存储不可用", true}
	}
	if a == nil {
		return nil, &registryActionError{404, "账号不存在", false}
	}
	if err := h.ensureUnambiguousAccountID(ctx, uid); err != nil {
		if errors.Is(err, errAmbiguousAccountID) {
			return nil, &registryActionError{409, "ambiguous_account_id", false}
		}
		return nil, &registryActionError{503, "account_state_unavailable", true}
	}
	c := a.Snapshot()
	status, ok := h.cfg.Pool.Status(uid)
	if h.cfg.Pool.SharedError() != nil {
		return nil, &registryActionError{503, "账号池存储不可用", true}
	}
	if !ok {
		return nil, &registryActionError{404, "账号已不在账号池中，请刷新列表", false}
	}
	p := c.DeviceProfile
	view := accountDeviceDetails{ProfileSource: "stored", IdentityPresent: c.DeviceID != ""}
	if p.Version == 0 {
		view.ProfileSource = "legacy_derived"
		p = device.LegacyWindows(c.UID, c.DeviceID)
	}
	view.Profile.Version, view.Profile.Platform, view.Profile.Arch = p.Version, p.Platform, p.Arch
	view.Profile.OSVersion, view.Profile.CPUModel = p.OSVersion, p.CPUModel
	view.Profile.CPUCores, view.Profile.MemoryGiB, view.Profile.Timezone = p.CPUCores, p.MemoryGiB, p.Timezone
	view.Identifiers.DeviceIdentity = maskAccountDeviceID(c.DeviceID)
	view.Identifiers.MachineID = maskAccountDeviceID(p.MachineID)
	view.Identifiers.SessionID = maskAccountDeviceID(p.SessionID)
	view.Identifiers.CLISessionID = maskAccountDeviceID(p.CLISessionID)
	view.Identifiers.WebMachineID = maskAccountDeviceID(p.WebMachineID)
	view.Identifiers.MPMachineID = maskAccountDeviceID(p.MPMachineID)
	groups := []string{"default"}
	if h.cfg.Groups != nil {
		groups = h.cfg.Groups.AccountGroups(uid)
	}
	statusView := accountDetailsStatus{Status: status, SuccessCount: status.SuccessCount, ErrTotal: status.ErrTotal, RiskStrikes: status.RiskStrikes, CoolRemaining: status.CoolRemaining,
		CapacitySize: status.CapacitySize, CapacityRemain: status.CapacityRemain, CapacityUsed: status.CapacityUsed,
		CycleCapacitySize: status.CycleCapacitySize, CycleCapacityRemain: status.CycleCapacityRemain, CycleCapacityUsed: status.CycleCapacityUsed}
	return map[string]any{
		"uid": c.UID, "nickname": c.Nickname, "region": a.Region(),
		"domain": accountDisplayDomain(c.Domain), "enterprise_id": c.EnterpriseID,
		"account_type": c.AccountType, "oneid_account_id": c.OneIDAccountID,
		"idp": c.IDP, "department_full_name": c.DepartmentFullName, "token_type": c.TokenType,
		"groups": groups, "status": statusView,
		"credential": map[string]any{"has_access_token": c.AccessToken != "", "has_refresh_token": c.RefreshToken != "", "expires_at": c.ExpiresAt, "import_disabled": c.ImportDisabled},
		"device":     view,
	}, nil
}
