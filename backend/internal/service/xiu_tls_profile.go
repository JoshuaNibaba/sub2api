package service

// Optional telemetry transport profiles inherited from the supplied patch.
// Their equivalence to current official clients has not been independently verified.
// Inference continues to honor the gateway account TLS settings.

import "github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"

// 两套的加密套件**不同**：Bun fetch 走 BoringSSL，axios 走 Node 兼容栈，套件表与顺序都不一样。
// 调研文档 §5.2 把它们当成同一份（17 个）是错的 —— 抓包里遥测那条是 18 个、49199/49195 与
// 49200/49196 对调、另多一个 49191。顺序进 JA3，所以这不是「等价集合」，错了指纹就对不上。
var (
	// 推理（Bun fetch）：17 个，与 sub2api 内置模板一致。JA3 已实测对上 1523504b…。
	xiuTLSCipherSuitesInference = []uint16{
		4865, 4866, 4867, 49195, 49199, 49196, 49200, 52393, 52392,
		49161, 49171, 49162, 49172, 156, 157, 47, 53,
	}
	// 遥测（axios / Node 兼容栈）：18 个，取自抓包 hello_1792146402409.json。
	xiuTLSCipherSuitesTelemetry = []uint16{
		4865, 4866, 4867, 49199, 49195, 49200, 49196, 49191, 52393, 52392,
		49161, 49171, 49162, 49172, 156, 157, 47, 53,
	}
	xiuTLSSignatureAlgorithms = []uint16{1027, 2052, 1025, 1283, 2053, 1281, 2054, 1537, 513}
	// 4588 = X25519MLKEM768：真 CC（Bun/BoringSSL）带，sub2api 内置 Node 24 模板没有。
	xiuTLSCurves         = []uint16{4588, 29, 23, 24}
	xiuTLSKeyShareGroups = []uint16{4588, 29}
	xiuTLSSupportedVers  = []uint16{772, 771}
)

// xiuTLSInferenceProfile 是 /v1/messages 出站用的握手画像（Bun fetch）。
// 扩展顺序即 ClientHello 里的顺序，16(ALPN)/5/18 三个是它与遥测画像的唯一差别。
func xiuTLSInferenceProfile() *tlsfingerprint.Profile {
	return &tlsfingerprint.Profile{
		Name:                "Claude Code 2.1.301 (Bun fetch, messages)",
		CipherSuites:        xiuTLSCipherSuitesInference,
		Curves:              xiuTLSCurves,
		PointFormats:        []uint16{0},
		EnableGREASE:        false, // 真 CC 抓包无 GREASE，JA3 稳定
		SignatureAlgorithms: xiuTLSSignatureAlgorithms,
		ALPNProtocols:       []string{"http/1.1"},
		SupportedVersions:   xiuTLSSupportedVers,
		KeyShareGroups:      xiuTLSKeyShareGroups,
		PSKModes:            []uint16{1},
		Extensions:          []uint16{0, 23, 65281, 10, 11, 35, 16, 5, 13, 18, 51, 45, 43},
	}
}

// xiuTLSTelemetryProfile 是遥测 / 更新出站用的画像（axios node-compat）：无 ALPN，少 16/5/18。
func xiuTLSTelemetryProfile() *tlsfingerprint.Profile {
	return &tlsfingerprint.Profile{
		Name:                "Claude Code 2.1.301 (axios, telemetry)",
		CipherSuites:        xiuTLSCipherSuitesTelemetry,
		Curves:              xiuTLSCurves,
		PointFormats:        []uint16{0},
		EnableGREASE:        false,
		SignatureAlgorithms: xiuTLSSignatureAlgorithms,
		ALPNProtocols:       nil, // 真 CC 的 axios 连接不发 ALPN
		SupportedVersions:   xiuTLSSupportedVers,
		KeyShareGroups:      xiuTLSKeyShareGroups,
		PSKModes:            []uint16{1},
		Extensions:          []uint16{0, 23, 65281, 10, 11, 35, 13, 51, 45, 43},
	}
}
