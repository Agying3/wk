package server

import (
	"context"
	"strings"
	"time"
	"workbuddy2api/internal/haozhuma"
	"workbuddy2api/internal/settings"
)

// Compare before any group merge or external credential validation, under
// configMu and against the latest document with pending removals filtered.
func smsUIDPreconditionMatches(patch *smsPatch, doc settings.Document) bool {
	if patch == nil || patch.Haozhuma.ExpectedUIDs == nil {
		return true
	}
	expected := cleanSMSUIDs(*patch.Haozhuma.ExpectedUIDs)
	current := cleanSMSUIDs(smsSettingsFromDoc(doc).UIDs)
	if len(expected) != len(current) {
		return false
	}
	for i := range current {
		if current[i] != expected[i] {
			return false
		}
	}
	return true
}

func cleanSMSUIDs(values []string) []string {
	out := []string{}
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			out = append(out, value)
		}
	}
	return out
}

// prepareSMSPatch merges credentials without losing old provider profiles,
// then verifies a replacement before any persistence or runtime publication.
func (h *Handler) prepareSMSPatch(parent context.Context, doc settings.Document, patch *smsPatch) (*haozhuma.Client, error) {
	// 豪猪补丁落盘：sid/author/uid/isp 直接合并；鉴权字段（user/pass/token）
	// 先验证再落盘（见下方 authPatch 分支）。
	if patch != nil {
		normalizeSMSDoc(doc)
		sms, _ := doc["sms"].(map[string]any)
		if sms == nil {
			sms = map[string]any{}
		}
		hz, _ := sms["haozhuma"].(map[string]any)
		if hz == nil {
			hz = map[string]any{}
		}
		if patch.Haozhuma.Sid != nil {
			hz["sid"] = strings.TrimSpace(*patch.Haozhuma.Sid)
		}
		if patch.Haozhuma.Author != nil {
			hz["author"] = strings.TrimSpace(*patch.Haozhuma.Author)
		}
		if patch.Haozhuma.UID != nil {
			hz["uid"] = strings.TrimSpace(*patch.Haozhuma.UID)
		}
		if patch.Haozhuma.UIDs != nil {
			clean := []string{}
			for _, u := range *patch.Haozhuma.UIDs {
				if u = strings.TrimSpace(u); u != "" {
					clean = append(clean, u)
				}
			}
			if len(clean) == 0 {
				clean = []string{} // 显式空数组也要落（= 清空池），保持 JSON [] 而非 null
			}
			hz["uids"] = clean
		}
		if patch.Haozhuma.ISP != nil {
			hz["isp"] = strings.TrimSpace(*patch.Haozhuma.ISP)
		}
		// E码云系（provider=ecode）取号参数：基址/卡类型/归属地。
		if patch.Haozhuma.EcodeKeyword != nil {
			hz["ecode_keyword"] = strings.TrimSpace(*patch.Haozhuma.EcodeKeyword)
		}
		if patch.Haozhuma.EcodeBase != nil {
			hz["ecode_base"] = strings.TrimSpace(*patch.Haozhuma.EcodeBase)
		}
		if patch.Haozhuma.EcodeCardType != nil {
			hz["ecode_card_type"] = strings.TrimSpace(*patch.Haozhuma.EcodeCardType)
		}
		if patch.Haozhuma.EcodeProvince != nil {
			hz["ecode_province"] = strings.TrimSpace(*patch.Haozhuma.EcodeProvince)
		}
		if patch.Haozhuma.Provider != nil {
			hz["provider"] = strings.TrimSpace(*patch.Haozhuma.Provider)
		}
		// 双平台模式/兜底平台参数（热切换与 E码云兜底配置）。
		if patch.Haozhuma.Mode != nil {
			m := strings.TrimSpace(*patch.Haozhuma.Mode)
			switch m {
			case "", "auto", "haozhuma", "ecode", "both":
				hz["mode"] = m
			default:
				return nil, &configPatchError{400, map[string]string{"error": "mode 只能是 auto/haozhuma/ecode/both"}}
			}
		}
		if patch.Haozhuma.Fallback != nil {
			hz["fallback"] = strings.TrimSpace(*patch.Haozhuma.Fallback)
		}
		if patch.Haozhuma.FallbackBase != nil {
			hz["fallback_base"] = strings.TrimSpace(*patch.Haozhuma.FallbackBase)
		}
		if patch.Haozhuma.FallbackCardType != nil {
			hz["fallback_card_type"] = strings.TrimSpace(*patch.Haozhuma.FallbackCardType)
		}
		if patch.Haozhuma.FallbackProvince != nil {
			hz["fallback_province"] = strings.TrimSpace(*patch.Haozhuma.FallbackProvince)
		}
		if len(hz) > 0 {
			sms["haozhuma"] = hz
			doc["sms"] = sms
		}
	}
	// 鉴权补丁：未提供的字段沿用 config.json 现值，拼出完整凭据后构建
	// 新客户端并真调一次（login 或 getSummary）。验证通过才落盘 + 热替换；
	// 失败原样报错、什么都不动——绝不把一个坏 token 存进配置把运行中的
	// 自动加号搞挂。
	var haozhumaNewClient *haozhuma.Client
	mergeSMSCredentials(doc, patch)
	if supplierPatchPresent(patch) {
		settings := smsSettingsFromDoc(doc)
		if patch.Haozhuma.Profile != nil {
			name := *patch.Haozhuma.Profile
			if name != "haozhuma" && name != "ecode" {
				return nil, &configPatchError{400, map[string]string{"error": "未知接码平台"}}
			}
			settings = profileSettings(settings, name)
		}
		if patch.Haozhuma.FallbackEnabled != nil && !*patch.Haozhuma.FallbackEnabled && patch.Haozhuma.Fallback != nil && strings.TrimSpace(*patch.Haozhuma.Fallback) != "" {
			return nil, &configPatchError{400, map[string]string{"error": "请分开保存 E码云新凭据和停用兜底操作"}}
		}
		if patch.Haozhuma.FallbackEnabled != nil && *patch.Haozhuma.FallbackEnabled && settings.Fallback == "" {
			return nil, &configPatchError{400, map[string]string{"error": "请先保存 E码云凭据，再启用兜底"}}
		}
		var previous *haozhuma.Client
		if h.cfg.AutoEnroll != nil {
			previous = h.cfg.AutoEnroll.CurrentSMSClient()
		}
		ctx, cancel := context.WithTimeout(parent, 20*time.Second)
		client, err := haozhuma.Build(ctx, settings, haozhumaBase, previous, true)
		cancel()
		if err != nil {
			return nil, &configPatchError{400, map[string]string{"error": "接码配置验证失败，未保存：" + err.Error()}}
		}
		haozhumaNewClient = client
	}
	return haozhumaNewClient, nil
}
