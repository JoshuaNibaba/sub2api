package service

// Stable per-account environment metadata for outbound headers and telemetry only.
// No working directory, Git state, memory path or model instructions are generated.

import (
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"strings"
)

// xiuIdentityHMACKey 是派生用的域分隔盐。改它等于全池换机器。
const xiuIdentityHMACKey = "xiu-identity-v1"

// XiuIdentityProfile 是一台虚拟真机的完整画像。确定性派生，长期稳定。
type XiuIdentityProfile struct {
	Platform  string // 默认派生 darwin；显式 override 可指定其他平台。
	Arch      string // x-stainless-arch 的值：x64 | arm64
	OSVersion string // 遥测使用的系统版本：如 "Linux 6.1.0-18-amd64" / "Darwin 24.3.0"
	Shell     string // 遥测使用的 shell：zsh | bash

	// 仅 linux 号有值，供遥测 env.linux_* 使用；darwin 号留空（真 CC 在 darwin 也不带）。
	LinuxDistroID  string
	LinuxDistroVer string
}

// StainlessOS 是 x-stainless-os 的值，由 Platform 推出而非另存：override 改 platform 时不会漏同步。
func (p XiuIdentityProfile) StainlessOS() string {
	switch p.Platform {
	case "darwin":
		return "MacOS"
	case "win32":
		return "Windows"
	default:
		return "Linux"
	}
}

// LinuxKernel 由 OSVersion 推出而非另存：override 改 os_version 时，遥测 OS 信息与 env.linux_kernel 必然一致。
func (p XiuIdentityProfile) LinuxKernel() string {
	if p.StainlessOS() != "Linux" {
		return ""
	}
	return strings.TrimPrefix(p.OSVersion, "Linux ")
}

// xiuByteCursor 把 HMAC 摘要当作确定性随机字节流逐字节消费；耗尽时再哈希扩展，保持确定性。
type xiuByteCursor struct {
	b []byte
	i int
}

func (c *xiuByteCursor) next() byte {
	if c.i >= len(c.b) {
		h := sha256.Sum256(c.b)
		c.b = append(c.b, h[:]...)
	}
	v := c.b[c.i]
	c.i++
	return v
}

// xiuPickIndex 用一个字节在带权表上选下标；weights 为 nil 时等权。
func xiuPickIndex(b byte, weights []int, n int) int {
	if len(weights) == 0 {
		return int(b) % n
	}
	sum := 0
	for _, w := range weights {
		sum += w
	}
	k := int(b) % sum
	for i, w := range weights {
		if k < w {
			return i
		}
		k -= w
	}
	return len(weights) - 1
}

// xiuDeriveIdentityProfile 由 accountID 与 rotation 纯派生一台虚拟真机。
// rotation 用于「号被烧了重掷身份」：换个 rotation 就是另一台机器。
func xiuDeriveIdentityProfile(accountID int64, rotation int) XiuIdentityProfile {
	mac := hmac.New(sha256.New, []byte(xiuIdentityHMACKey))
	fmt.Fprintf(mac, "%d|rot=%d", accountID, rotation)
	cur := &xiuByteCursor{b: mac.Sum(nil)}

	// 默认统一派生 macOS。保留原 platform 字节的位置，使原 darwin 账号的
	// arch / OSVersion / shell 不变，也不影响设备锚点及 rotation 的语义。
	_ = cur.next()
	p := XiuIdentityProfile{Platform: "darwin"}
	p.Arch = []string{"arm64", "x64"}[xiuPickIndex(cur.next(), []int{90, 10}, 2)]
	p.OSVersion = "Darwin " + xiuDarwinVersions[xiuPickIndex(cur.next(), xiuDarwinVersionWeights, len(xiuDarwinVersions))]
	p.Shell = []string{"zsh", "bash"}[xiuPickIndex(cur.next(), []int{90, 10}, 2)]

	return p
}

// xiuApplyIdentityOverride 把账号 Extra 里的 override 合并进派生画像，用于对齐号主真机。
// 只覆盖提供的字段；覆盖成非 linux 平台时清掉 linux-only 字段。
func xiuApplyIdentityOverride(p XiuIdentityProfile, override map[string]string) XiuIdentityProfile {
	if len(override) == 0 {
		return p
	}
	if v := override["platform"]; v != "" {
		p.Platform = v
		if p.StainlessOS() != "Linux" {
			p.LinuxDistroID, p.LinuxDistroVer = "", ""
		}
	}
	if v := override["arch"]; v != "" {
		p.Arch = v
	}
	if v := override["os_version"]; v != "" {
		p.OSVersion = v
	}
	if v := override["shell"]; v != "" {
		p.Shell = v
	}
	return p
}
