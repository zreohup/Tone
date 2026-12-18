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

// toneMetrics tracks zero-dependency Prometheus gauges for :8090/metrics and disk low-space guard.
type toneMetrics struct {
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

func newToneMetrics(recordingsDir string, minFreePct float64) *toneMetrics {
	if minFreePct <= 0 || minFreePct >= 100 {
		minFreePct = defaultDiskMinFreePct
	}
	return &toneMetrics{
		recordingsDir: strings.TrimSpace(recordingsDir),
		minFreePct:    minFreePct,
		diskStatFn:    statfsDiskSpace,
	}
}

func (m *toneMetrics) RecordTurnTTFT(asrMS, llmMS, ttsMS float64) {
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
func (m *toneMetrics) CheckDiskLowSpace() (low bool, freeBytes uint64, freeRatio float64) {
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

func (m *toneMetrics) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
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

	_, _ = fmt.Fprintf(w, "# HELP tone_active_calls Current active full-duplex media WS calls.\n"+
		"# TYPE tone_active_calls gauge\n"+
		"tone_active_calls %d\n"+
		"# HELP tone_asr_ttft_ms Last observed ASR finalization latency in ms.\n"+
		"# TYPE tone_asr_ttft_ms gauge\n"+
		"tone_asr_ttft_ms %.3f\n"+
		"# HELP tone_llm_ttft_ms Last observed LLM first-token latency in ms.\n"+
		"# TYPE tone_llm_ttft_ms gauge\n"+
		"tone_llm_ttft_ms %.3f\n"+
		"# HELP tone_tts_ttft_ms Last observed TTS first-audio latency in ms.\n"+
		"# TYPE tone_tts_ttft_ms gauge\n"+
		"tone_tts_ttft_ms %.3f\n"+
		"# HELP tone_esl_connected FreeSWITCH ESL connection state (1=connected, 0=disconnected).\n"+
		"# TYPE tone_esl_connected gauge\n"+
		"tone_esl_connected %d\n"+
		"# HELP tone_ort_online Native ONNX Runtime availability (1=online, 0=degraded).\n"+
		"# TYPE tone_ort_online gauge\n"+
		"tone_ort_online %d\n"+
		"# HELP tone_outbox_backlog Current outbox pending batch count.\n"+
		"# TYPE tone_outbox_backlog gauge\n"+
		"tone_outbox_backlog %d\n"+
		"# HELP tone_recordings_disk_free_bytes Free bytes on recordings filesystem.\n"+
		"# TYPE tone_recordings_disk_free_bytes gauge\n"+
		"tone_recordings_disk_free_bytes %d\n"+
		"# HELP tone_recordings_disk_free_ratio Free ratio (0..1) on recordings filesystem.\n"+
		"# TYPE tone_recordings_disk_free_ratio gauge\n"+
		"tone_recordings_disk_free_ratio %.6f\n"+
		"# HELP tone_disk_low_space_guard_active Bulk outbound paused due to low disk space (1=active).\n"+
		"# TYPE tone_disk_low_space_guard_active gauge\n"+
		"tone_disk_low_space_guard_active %d\n",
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
