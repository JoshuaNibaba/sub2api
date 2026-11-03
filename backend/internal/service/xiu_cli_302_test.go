package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestXiuCLI302ProfileWireConsistency(t *testing.T) {
	fp := defaultFingerprint()
	fp.ClientID = "synthetic-device"
	svc := &GatewayService{identityService: NewIdentityService(&stubIdentityCache{fingerprint: &fp})}
	a := xiuSelectedTestAccount()
	a.Extra["account_uuid"] = "synthetic-account"
	for _, mimic := range []bool{false, true} {
		t.Run(map[bool]string{false: "native", true: "mimic"}[mimic], func(t *testing.T) {
			body := xiuSelectedTestBody(t, false)
			req, out, err := svc.buildUpstreamRequest(context.Background(), xiuSelectedTestContext(7, 9), a, body, "synthetic", "oauth", "claude-sonnet-4-5", false, mimic)
			require.NoError(t, err)
			require.Equal(t, "claude-cli/2.1.302 (external, cli)", getHeaderRaw(req.Header, "user-agent"))
			require.Equal(t, "0.128.0", getHeaderRaw(req.Header, "x-stainless-package-version"))
			require.Equal(t, "v26.3.0", getHeaderRaw(req.Header, "x-stainless-runtime-version"))
			require.Equal(t, "v2d", getHeaderRaw(req.Header, "anthropic-dispatch-id"))
			require.Equal(t, "MacOS", getHeaderRaw(req.Header, "x-stainless-os"))
			require.Equal(t, a.XiuIdentityProfile().Arch, getHeaderRaw(req.Header, "x-stainless-arch"))
			require.Equal(t, "2.1.302", xiuClientCCVersionFromBody(out))
			require.Regexp(t, `cch=[0-9a-f]{5};`, gjson.GetBytes(out, "system.0.text").String())
			snap, ok := xiuSnapshot(req)
			require.True(t, ok)
			require.Equal(t, "cc-2.1.302", snap.CLI.Name)
			require.Equal(t, "2.1.302", snap.CLI.Version)
			require.Equal(t, "darwin", snap.Identity.Platform)
			require.Equal(t, a.XiuIdentityProfile(), snap.Identity)
			require.Empty(t, xiuRequestAuditIssues(req, out, snap))
			count, countBody, err := svc.buildCountTokensRequest(context.Background(), xiuSelectedTestContext(7, 9), a, body, "synthetic", "oauth", "claude-sonnet-4-5", mimic)
			require.NoError(t, err)
			require.Equal(t, getHeaderRaw(req.Header, "user-agent"), getHeaderRaw(count.Header, "user-agent"))
			require.Equal(t, "MacOS", getHeaderRaw(count.Header, "x-stainless-os"))
			require.Equal(t, snap.Identity.Arch, getHeaderRaw(count.Header, "x-stainless-arch"))
			require.Equal(t, "2.1.302", xiuClientCCVersionFromBody(countBody))
			data := xiuBuildTelemetryEventData("tengu_api_success", 1000, xiuTestInput(), snap.Identity, snap.CLI)
			env := data["env"].(map[string]any)
			require.Equal(t, "darwin", env["platform"])
			require.Equal(t, "darwin", env["platform_raw"])
			require.Equal(t, snap.Identity.Arch, env["arch"])
			require.Equal(t, snap.Identity.Shell, env["shell"])
			require.Equal(t, "Apple_Terminal", env["terminal"])
			require.Equal(t, "unknown-darwin", env["deployment_environment"])
			for _, key := range []string{"linux_distro_id", "linux_distro_version", "linux_kernel"} {
				require.NotContains(t, env, key)
			}
			require.Equal(t, "2.1.302", env["version"])
			require.Equal(t, "2.1.302", env["version_base"])
			require.Equal(t, "2026-10-16T15:52:41Z", env["build_time"])
			require.Equal(t, "claude-code/2.1.302", xiuStartupUserAgent(snap.CLI))
		})
	}
	// Explicit version pins and field-level settings remain independent.
	a.Extra["xiu_cli_profile"] = "cc-2.1.301"
	require.Equal(t, "2.1.301", svc.xiuCLIProfileFor(a).Version)
	profiles := xiuMergeProfiles(xiuDefaultProfiles(), `{"cc-2.1.302":{"beta_main":["override"]}}`)
	require.NotEqual(t, "override", profiles[xiuLegacyProfileName].BetaMain[0])
	require.Equal(t, "2026-10-15T12:58:20Z", profiles[xiuLegacyProfileName].BuildTime)
}

func TestXiuTelemetryHTTPProcessWire(t *testing.T) {
	// Synthetic metrics follow the shape in the supplied decoded fixture. They
	// enter through the measured-input seam; production capture leaves it nil.
	const measured = `{"uptime":30.14,"rss":265166848,"heapTotal":52337664,"heapUsed":60717273,"external":22454920,"arrayBuffers":146502,"constrainedMemory":8389095424,"cpuUsage":{"user":4614336,"system":1172436},"cpuPercent":102.35,"cpuWindowMs":2}`
	for _, mode := range []string{"absent", "first_sample", "measured_window", "zero_cpu"} {
		t.Run(mode, func(t *testing.T) {
			in := xiuTestInput()
			if mode != "absent" {
				in.Process = &xiuTelemetryProcessMetrics{}
				require.NoError(t, json.Unmarshal([]byte(measured), in.Process))
				if mode == "first_sample" {
					in.Process.CPUPercent, in.Process.CPUWindowMs = nil, nil
				}
				if mode == "zero_cpu" {
					zero := 0.0
					in.Process.CPUPercent = &zero
				}
			}
			event := xiuBuildAPISuccessEvent(in, XiuIdentityProfile{}, xiuDefaultCLIProfile())
			batch, err := json.Marshal(map[string]any{"events": []any{event}})
			require.NoError(t, err)
			up := &xiuFakeTelUpstream{body: func(xiuSeenReq, int) string { return `{"accepted_count":1}` }}
			sender := &xiuHTTPTelemetrySender{s: &GatewayService{httpUpstream: up}}
			receipt, err := sender.Send(context.Background(), xiuTelTestAccount("synthetic"), batch)
			require.NoError(t, err)
			require.Equal(t, xiuTelemetryReceipt{Accepted: 1, Known: true}, receipt)
			seen := up.seen()
			require.Len(t, seen, 1)
			require.Equal(t, http.MethodPost, seen[0].method)
			require.Equal(t, "/api/event_logging/v2/batch", seen[0].path)
			require.Equal(t, "claude-code/2.1.302", seen[0].ua)
			data := gjson.GetBytes(seen[0].body, "events.0.event_data")
			require.Equal(t, gjson.String, data.Get("additional_metadata").Type)
			props, err := base64.StdEncoding.DecodeString(data.Get("additional_metadata").String())
			require.NoError(t, err)
			require.True(t, json.Valid(props))
			if mode == "absent" {
				require.False(t, data.Get("process").Exists())
				return
			}
			require.Equal(t, gjson.String, data.Get("process").Type)
			decoded, err := base64.StdEncoding.DecodeString(data.Get("process").String())
			require.NoError(t, err)
			require.True(t, json.Valid(decoded))
			if mode == "measured_window" {
				require.JSONEq(t, measured, string(decoded))
			}
			if mode == "first_sample" {
				require.False(t, gjson.GetBytes(decoded, "cpuPercent").Exists())
				require.False(t, gjson.GetBytes(decoded, "cpuWindowMs").Exists())
			}
			if mode == "zero_cpu" {
				require.True(t, gjson.GetBytes(decoded, "cpuPercent").Exists())
				require.Zero(t, gjson.GetBytes(decoded, "cpuPercent").Float())
			}
			line := xiuBuildDatadogLineFromEvent("tengu_api_success", data)
			projected, err := json.Marshal(line["process_metrics"])
			require.NoError(t, err)
			require.JSONEq(t, string(decoded), string(projected))
		})
	}
}
