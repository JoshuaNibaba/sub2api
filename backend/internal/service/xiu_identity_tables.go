package service

// 为什么：这些是「按号机器身份」派生用的冻结表（见 xiu_identity_profile.go）。
// 改动任何一项的顺序、取值或权重，都会让已派生出的账号身份整体变化——等于让全池
// 的号在上游侧「同时换了机器」。这是必须显式承担的决定，TestXiuIdentityProfileGolden
// 会因此变红作为提醒。默认派生只使用 Darwin 表，保留历史 Linux 表定义。

// xiuLinuxDistro 是一组真实存在的 (发行版, 版本, 内核) 组合。
// 内核的 x64 / arm64 必须成对真实：瞎拼 (distro, kernel, arch) 比不填更像假的。
type xiuLinuxDistro struct {
	distroID  string
	distroVer string
	kernelX64 string
	kernelARM string
}

// 内核号取各发行版某个真实发布过的版本。generic 内核名不带 arch 后缀，x64/arm64 同名。
var xiuLinuxDistros = []xiuLinuxDistro{
	{"debian", "12", "6.1.0-18-amd64", "6.1.0-18-arm64"},
	{"debian", "12", "6.1.0-26-amd64", "6.1.0-26-arm64"},
	{"ubuntu", "22.04", "5.15.0-91-generic", "5.15.0-91-generic"},
	{"ubuntu", "22.04", "6.5.0-35-generic", "6.5.0-35-generic"},
	{"ubuntu", "24.04", "6.8.0-31-generic", "6.8.0-31-generic"},
	{"ubuntu", "24.04", "6.8.0-45-generic", "6.8.0-45-generic"},
	{"fedora", "40", "6.8.9-300.fc40.x86_64", "6.8.9-300.fc40.aarch64"},
	{"rocky", "9.3", "5.14.0-362.el9.x86_64", "5.14.0-362.el9.aarch64"},
	{"arch", "rolling", "6.10.6-arch1-1", "6.10.6-arch1-1"},
}

var xiuLinuxDistroWeights = []int{18, 14, 16, 10, 16, 10, 6, 6, 4}

// macOS 近几代 Darwin 内核版本（仅用于虚拟身份遥测）。
var xiuDarwinVersions = []string{"23.6.0", "24.1.0", "24.3.0", "24.5.0", "25.6.0"}
var xiuDarwinVersionWeights = []int{15, 20, 25, 20, 20}
