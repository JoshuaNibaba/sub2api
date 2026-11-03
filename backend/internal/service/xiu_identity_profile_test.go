package service

import (
	"strings"
	"testing"
)

// TestXiuDeriveIdentityProfileDeterministic 同一 (id, rotation) 必得同一画像；多数相邻账号的环境不同。
func TestXiuDeriveIdentityProfileDeterministic(t *testing.T) {
	a := xiuDeriveIdentityProfile(42, 0)
	b := xiuDeriveIdentityProfile(42, 0)
	if a != b {
		t.Fatalf("同一输入派生不一致：\n%+v\n%+v", a, b)
	}
	diff := 0
	for id := int64(1); id <= 50; id++ {
		if xiuDeriveIdentityProfile(id, 0) != xiuDeriveIdentityProfile(id+1, 0) {
			diff++
		}
	}
	if diff < 40 {
		t.Fatalf("相邻 id 画像区分度过低：%d/50", diff)
	}
}

// TestXiuIdentityRotationChangesProfile rotation 变则机器变。
func TestXiuIdentityRotationChangesProfile(t *testing.T) {
	changed := 0
	for id := int64(1); id <= 50; id++ {
		if xiuDeriveIdentityProfile(id, 0) != xiuDeriveIdentityProfile(id, 1) {
			changed++
		}
	}
	if changed < 40 {
		t.Fatalf("rotation 对多数号无效：%d/50", changed)
	}
}

// TestXiuIdentityProfileValidity 字段自洽：平台↔OS↔arch↔linux-only 字段一致。
func TestXiuIdentityProfileValidity(t *testing.T) {
	for id := int64(1); id <= 2000; id++ {
		p := xiuDeriveIdentityProfile(id, 0)
		if p.Arch != "x64" && p.Arch != "arm64" {
			t.Fatalf("id=%d arch 非法：%q", id, p.Arch)
		}
		if p.Platform != "darwin" || p.StainlessOS() != "MacOS" {
			t.Fatalf("id=%d 默认画像必须为 macOS：%+v", id, p)
		}
		if !strings.HasPrefix(p.OSVersion, "Darwin ") || p.LinuxKernel() != "" || p.LinuxDistroID != "" || p.LinuxDistroVer != "" {
			t.Fatalf("id=%d darwin 不应带 linux 字段：%+v", id, p)
		}
		if p.Shell != "bash" && p.Shell != "zsh" {
			t.Fatalf("id=%d darwin shell 非法：%q", id, p.Shell)
		}
	}
}

// TestXiuIdentityProfileDistribution 默认全为 macOS，仍保留两种架构与 shell 的按号分布。
func TestXiuIdentityProfileDistribution(t *testing.T) {
	const n = 10000
	arm64, zsh := 0, 0
	for id := int64(1); id <= n; id++ {
		p := xiuDeriveIdentityProfile(id, 0)
		if p.Platform != "darwin" {
			t.Fatalf("id=%d 默认平台不是 darwin：%q", id, p.Platform)
		}
		if p.Arch == "arm64" {
			arm64++
		}
		if p.Shell == "zsh" {
			zsh++
		}
	}
	for field, count := range map[string]int{"arm64": arm64, "zsh": zsh} {
		ratio := float64(count) / float64(n)
		if ratio < 0.84 || ratio > 0.96 {
			t.Fatalf("%s 占比 %.3f 偏离权重过多", field, ratio)
		}
	}
}

// TestXiuIdentityProfileGolden 锁死派生表：任何改表都会让这些快照变红，提醒「全员换机器」是显式决定。
func TestXiuIdentityProfileGolden(t *testing.T) {
	type want struct {
		platform, arch, osVersion, shell string
	}
	golden := map[int64]want{
		1:   {"darwin", "arm64", "Darwin 25.6.0", "zsh"},
		7:   {"darwin", "arm64", "Darwin 24.3.0", "zsh"},
		12:  {"darwin", "arm64", "Darwin 24.1.0", "zsh"},
		42:  {"darwin", "arm64", "Darwin 24.1.0", "zsh"},
		100: {"darwin", "arm64", "Darwin 24.1.0", "zsh"},
		255: {"darwin", "arm64", "Darwin 25.6.0", "zsh"},
	}
	for id, w := range golden {
		p := xiuDeriveIdentityProfile(id, 0)
		if p.Platform != w.platform || p.Arch != w.arch || p.OSVersion != w.osVersion ||
			p.Shell != w.shell {
			t.Fatalf("id=%d 派生漂移（改了派生表？需显式确认）：\n got=%+v\nwant=%+v", id, p, w)
		}
	}
}

// TestXiuApplyIdentityOverride override 覆盖对应字段并修正联动字段。
func TestXiuApplyIdentityOverride(t *testing.T) {
	// 显式 Linux 画像 override 成 darwin 后，linux-only 字段应被清空。
	base := XiuIdentityProfile{
		Platform: "linux", Arch: "x64", OSVersion: "Linux 6.1.0-26-amd64", Shell: "bash",
		LinuxDistroID: "debian", LinuxDistroVer: "12",
	}
	got := xiuApplyIdentityOverride(base, map[string]string{
		"platform":   "darwin",
		"arch":       "arm64",
		"os_version": "Darwin 24.3.0",
		"shell":      "zsh",
	})
	if got.Platform != "darwin" || got.StainlessOS() != "MacOS" {
		t.Fatalf("override platform 未生效：%+v", got)
	}
	if got.LinuxKernel() != "" || got.LinuxDistroID != "" {
		t.Fatalf("override 成 darwin 后 linux 字段应清空：%+v", got)
	}
	if got.Arch != "arm64" || got.OSVersion != "Darwin 24.3.0" || got.Shell != "zsh" {
		t.Fatalf("override arch/os/shell 未生效：%+v", got)
	}
	// 空 override 原样返回。
	if xiuApplyIdentityOverride(base, nil) != base {
		t.Fatalf("空 override 应原样返回")
	}
}
