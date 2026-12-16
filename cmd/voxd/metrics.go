package main

import (
	"fmt"
	"math"
	"net/http"
	"os"
	"strings"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

const defaultDiskMinFreePct = 5.0

// voxMetrics tracks zero-dependency Prometheus gauges for :8090/metrics and disk low-space guard.
type voxMetrics struct {
	activeCalls     atomic.Int64
	outboxBacklog   atomic.Int64
	asrTTFTBits     atomic.Uint64
	llmTTFTBits     atomic.Uint64
	ttsTTFTBits     atomic.Uint64
	eslConnectedFn  func() bool
	ortOnlineFn     func() bool
	recordingsDir   string
	minFreePct      float64
	diskStatFn      func(path string) (freeBytes uint64, totalBytes uint64, err error)
}

func newVoxMetrics(recordingsDir string, minFreePct float64) *voxMetrics {
	if minFreePct <= 0 || minFreePct >= 100 {
		minFreePct = defaultDiskMinFreePct
	}
	return &voxMetrics{
		recordingsDir: strings.TrimSpace(recordingsDir),
		minFreePct:    minFreePct,
		diskStatFn:    statfsDiskSpace,
	}
}

func (m *voxMetrics) RecordTurnTTFT(asrMS, llmMS, ttsMS float64) {
	if m == nil {
		return
	}
	m.asrTTFTBits.Store(math.Float64bits(asrMS))
	m.llmTTFTBits.Store(math.Float64bits(llmMS))
	m.ttsTTFTBits.Store(math.Float64bits(ttsMS))
}

func statfsDiskSpace(path string) (uint64, uint64, error) {
	target := strings.TrimSpace(path)
	if target == "" {
		target = "."
	}
	if _, err := os.Stat(target); err != nil {
		target = "."
	}
	var st unix.Statfs_t
	if err := unix.Statfs(target, &st); err != nil {
		return 0, 0, err
	}
	bsize := uint64(st.Bsize)
	return st.Bavail * bsize, st.Blocks * bsize, nil
}

// CheckDiskLowSpace returns whether the recordings volume free ratio is below the configured threshold.
// Bulk outbound calls are rejected when low is true, while inbound and redline transfers remain allowed.
func (m *voxMetrics) CheckDiskLowSpace() (low bool, freeBytes uint64, freeRatio float64) {
	if m == nil || m.diskStatFn == nil {
		return false, 0, 1.0
	}
	freeB, totalB, err := m.diskStatFn(m.recordingsDir)
	if err != nil || totalB == 0 {
		return false, 0, 1.0
	}
	ratio := float64(freeB) / float64(totalB)
	return ratio*100.0 < m.minFreePct, freeB, ratio
}

func (m *voxMetrics) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")

	eslVal := 0
	if m.eslConnectedFn != nil && m.eslConnectedFn() {
		eslVal = 1
	}
	ortVal := 0
	if m.ortOnlineFn != nil && m.ortOnlineFn() {
		ortVal = 1
	}
	lowDisk, freeBytes, freeRatio := m.CheckDiskLowSpace()
	lowVal := 0
	if lowDisk {
		lowVal = 1
	}

	_, _ = fmt.Fprintf(w, "# HELP vox_active_calls Current active full-duplex media WS calls.\n"+
		"# TYPE vox_active_calls gauge\n"+
		"vox_active_calls %d\n"+
		"# HELP vox_asr_ttft_ms Last observed ASR finalization latency in ms.\n"+
		"# TYPE vox_asr_ttft_ms gauge\n"+
		"vox_asr_ttft_ms %.3f\n"+
		"# HELP vox_llm_ttft_ms Last observed LLM first-token latency in ms.\n"+
		"# TYPE vox_llm_ttft_ms gauge\n"+
		"vox_llm_ttft_ms %.3f\n"+
		"# HELP vox_tts_ttft_ms Last observed TTS first-audio latency in ms.\n"+
		"# TYPE vox_tts_ttft_ms gauge\n"+
		"vox_tts_ttft_ms %.3f\n"+
		"# HELP vox_esl_connected FreeSWITCH ESL connection state (1=connected, 0=disconnected).\n"+
		"# TYPE vox_esl_connected gauge\n"+
		"vox_esl_connected %d\n"+
		"# HELP vox_ort_online Native ONNX Runtime availability (1=online, 0=degraded).\n"+
		"# TYPE vox_ort_online gauge\n"+
		"vox_ort_online %d\n"+
		"# HELP vox_outbox_backlog Current outbox pending batch count.\n"+
		"# TYPE vox_outbox_backlog gauge\n"+
		"vox_outbox_backlog %d\n"+
		"# HELP vox_recordings_disk_free_bytes Free bytes on recordings filesystem.\n"+
		"# TYPE vox_recordings_disk_free_bytes gauge\n"+
		"vox_recordings_disk_free_bytes %d\n"+
		"# HELP vox_recordings_disk_free_ratio Free ratio (0..1) on recordings filesystem.\n"+
		"# TYPE vox_recordings_disk_free_ratio gauge\n"+
		"vox_recordings_disk_free_ratio %.6f\n"+
		"# HELP vox_disk_low_space_guard_active Bulk outbound paused due to low disk space (1=active).\n"+
		"# TYPE vox_disk_low_space_guard_active gauge\n"+
		"vox_disk_low_space_guard_active %d\n",
		m.activeCalls.Load(),
		math.Float64frombits(m.asrTTFTBits.Load()),
		math.Float64frombits(m.llmTTFTBits.Load()),
		math.Float64frombits(m.ttsTTFTBits.Load()),
		eslVal,
		ortVal,
		m.outboxBacklog.Load(),
		freeBytes,
		freeRatio,
		lowVal,
	)
}
