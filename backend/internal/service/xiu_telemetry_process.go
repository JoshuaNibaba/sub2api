package service

import (
	"crypto/sha256"
	"encoding/binary"
)

// Stable seed retained for the separately controlled activity simulation only.
func xiuProcessSeed(accountID int64, deviceID string) float64 {
	h := sha256.Sum256([]byte(deviceID))
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(accountID))
	h2 := sha256.Sum256(append(h[:], buf[:]...))
	return float64(binary.BigEndian.Uint32(h2[:4])) / float64(^uint32(0))
}

// CC process measurements use Node units: memory in bytes, cumulative CPU in
// microseconds. The gateway has no client measurement source, so capture leaves
// Process nil. This type prevents the old numeric cpuUsage shape from returning.
type xiuTelemetryProcessMetrics struct {
	Uptime            float64 `json:"uptime"`
	RSS               int64   `json:"rss"`
	HeapTotal         int64   `json:"heapTotal"`
	HeapUsed          int64   `json:"heapUsed"`
	External          int64   `json:"external"`
	ArrayBuffers      int64   `json:"arrayBuffers"`
	ConstrainedMemory int64   `json:"constrainedMemory"`
	CPUUsage          struct {
		User   int64 `json:"user"`
		System int64 `json:"system"`
	} `json:"cpuUsage"`
	// The official sampler omits both fields until a positive wall-time window
	// is available. Pointers preserve a measured zero CPU percentage.
	CPUPercent  *float64 `json:"cpuPercent,omitempty"`
	CPUWindowMs *int64   `json:"cpuWindowMs,omitempty"`
}
