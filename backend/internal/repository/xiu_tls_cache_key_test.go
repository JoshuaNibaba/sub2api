package repository

import (
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

func xiuTestProfile(name string, alpn []string) *tlsfingerprint.Profile {
	return &tlsfingerprint.Profile{Name: name, CipherSuites: []uint16{4865, 4866}, ALPNProtocols: alpn}
}

// Different handshake profiles must select independent cached transports.
func TestXiuTLSClientEntrySeparatesProfiles(t *testing.T) {
	s, ok := NewHTTPUpstream(nil).(*httpUpstreamService)
	if !ok {
		t.Fatal("unexpected upstream type")
	}
	inference := xiuTestProfile("inference", []string{"http/1.1"})
	telemetry := xiuTestProfile("telemetry", nil)

	a, err := s.getClientEntryWithTLS("", 1, 1, telemetry, service.HTTPUpstreamProfileDefault, false, true)
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.getClientEntryWithTLS("", 1, 1, inference, service.HTTPUpstreamProfileDefault, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Fatal("inference request reused the telemetry-profile client")
	}
	again, err := s.getClientEntryWithTLS("", 1, 1, telemetry, service.HTTPUpstreamProfileDefault, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if again != a {
		t.Fatal("same profile must reuse its client")
	}
}

// 键取画像内容而非名字：DB 里的 profile 名是人起的，同名不同内容不能共用握手。
func TestXiuTLSProfileKeyByContent(t *testing.T) {
	if xiuTLSProfileKey(xiuTestProfile("x", nil)) == xiuTLSProfileKey(xiuTestProfile("x", []string{"http/1.1"})) {
		t.Fatal("same name, different ALPN must not share a key")
	}
	if xiuTLSProfileKey(xiuTestProfile("a", nil)) != xiuTLSProfileKey(xiuTestProfile("b", nil)) {
		t.Fatal("name is not part of the handshake; identical content must share a key")
	}
	if xiuTLSProfileKey(nil) != "" {
		t.Fatal("nil profile must yield empty key")
	}
}

// A caller may reuse and later modify a profile; cached transport configuration
// must retain the original slice contents rather than follow those mutations.
func TestXiuTLSProfileSnapshotSurvivesCallerMutation(t *testing.T) {
	original := xiuTestProfile("profile", []string{"http/1.1"})
	original.Extensions = []uint16{0, 16, 43}
	snapshot := xiuCloneTLSProfile(original)
	before := xiuTLSProfileKey(snapshot)
	original.CipherSuites[0] = 999
	original.ALPNProtocols[0] = "h2"
	original.Extensions[1] = 13
	if xiuTLSProfileKey(snapshot) != before {
		t.Fatal("cached profile followed caller mutation")
	}
	if xiuTLSProfileKey(original) == before {
		t.Fatal("changed handshake must select a new client")
	}
}
