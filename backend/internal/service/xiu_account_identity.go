package service

// 为什么：账号级身份开关与参数走 Account.Extra（JSON），不加 ent 列、不要迁移
// （范式见 account.go 的 IsTLSFingerprintEnabled）。getter 放这里，account.go 一行不动。

import "github.com/tidwall/gjson"

// XiuIdentityProfile 返回该账号的机器身份：先由 ID + rotation 派生，再合并 Extra 里的 override。
func (a *Account) XiuIdentityProfile() XiuIdentityProfile {
	return xiuApplyIdentityOverride(
		xiuDeriveIdentityProfile(a.ID, a.XiuIdentityRotation()),
		a.XiuIdentityOverride(),
	)
}

// XiuIdentityRotation 读 Extra["xiu_identity_rotation"]（号被烧了重掷身份用），缺省 0。
func (a *Account) XiuIdentityRotation() int {
	return a.xiuExtraInt("xiu_identity_rotation", 0)
}

// XiuIdentityOverride 读 Extra["xiu_identity_override"]（platform/arch/os_version/shell），
// 用于把号的身份对齐号主真实设备。非字符串值忽略。
func (a *Account) XiuIdentityOverride() map[string]string {
	if a.Extra == nil {
		return nil
	}
	raw, ok := a.Extra["xiu_identity_override"].(map[string]any)
	if !ok {
		return nil
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		if s, ok := v.(string); ok && s != "" {
			out[k] = s
		}
	}
	return out
}

// xiuExtraInt 与上游 getExtraInt 的区别只在「缺键返回 def」：身份参数可指定非零缺省值。
func (a *Account) xiuExtraInt(key string, def int) int {
	if v, ok := a.Extra[key]; ok {
		return parseExtraInt(v)
	}
	return def
}

// xiuMimicIdentityActive gates account identity alignment for the mimic path.
func xiuMimicIdentityActive(account *Account, mimicClaudeCode bool) bool {
	return mimicClaudeCode && xiuFeatureEnabled(account, "xiu_identity_enabled")
}

// xiuBodySessionID 取 body 里 metadata.user_id 的 session 段，拿不到返回 ""。
func xiuBodySessionID(body []byte) string {
	if p := ParseMetadataUserID(gjson.GetBytes(body, "metadata.user_id").String()); p != nil {
		return p.SessionID
	}
	return ""
}
