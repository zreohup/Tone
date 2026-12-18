package seal

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// StreamWAVConfig configures bounded-memory incremental 1s stereo WAV + QIM + tone.seal.v2 writing.
type StreamWAVConfig struct {
	Dir         string
	FileStem    string
	CallID      string
	SealSecret  []byte
	QIMKey      []byte
	TenantTag16 uint16
	WMTag32     int32
	InitialMode string
}

// StreamWAVWriter writes 8kHz stereo PCM16 frames directly to <FileStem>.wav.part in 1-second
// (8000-sample / 32000-byte) increments with 51-bit BCH EmbedLeftQIM and incremental tone.seal.v2
// hash chaining, keeping per-call heap memory strictly bounded (<256 KB) regardless of call length.
type StreamWAVWriter struct {
	cfg        StreamWAVConfig
	mu         sync.Mutex
	file       *os.File
	partPath   string
	finalPath  string
	sealPath   string
	chain      *Chain
	mode       string
	ch0Pending []int16
	ch1Pending []int16
	dataBytes  uint32
	flushedSec int
	closed     bool
}

// NewStreamWAVWriter opens <Dir>/<FileStem>.wav.part, writes a 44-byte RIFF WAV header,
// and initializes the incremental tone.seal.v2 chain when SealSecret is provided.
func NewStreamWAVWriter(cfg StreamWAVConfig) (*StreamWAVWriter, error) {
	if cfg.Dir == "" || cfg.FileStem == "" {
		return nil, fmt.Errorf("seal: stream wav dir and file stem required")
	}
	if err := os.MkdirAll(cfg.Dir, 0o750); err != nil {
		return nil, fmt.Errorf("seal: mkdir %s: %w", cfg.Dir, err)
	}
	partPath := filepath.Join(cfg.Dir, cfg.FileStem+".wav.part")
	finalPath := filepath.Join(cfg.Dir, cfg.FileStem+".wav")
	sealPath := filepath.Join(cfg.Dir, cfg.FileStem+".seal.json")

	f, err := os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("seal: open %s: %w", partPath, err)
	}
	hdr := buildStereoWAVHeader(0)
	if _, err := f.Write(hdr[:]); err != nil {
		_ = f.Close()
		_ = os.Remove(partPath)
		return nil, fmt.Errorf("seal: write wav header: %w", err)
	}

	mode := cfg.InitialMode
	if mode == "" {
		mode = ModeAISynth
	}
	var ch *Chain
	if len(cfg.SealSecret) > 0 {
		created, cErr := NewChain(cfg.SealSecret, cfg.CallID)
		if cErr != nil {
			_ = f.Close()
			_ = os.Remove(partPath)
			return nil, fmt.Errorf("seal: init chain: %w", cErr)
		}
		ch = created
	}

	return &StreamWAVWriter{
		cfg:        cfg,
		file:       f,
		partPath:   partPath,
		finalPath:  finalPath,
		sealPath:   sealPath,
		chain:      ch,
		mode:       mode,
		ch0Pending: make([]int16, 0, SampleRate8k*2),
		ch1Pending: make([]int16, 0, SampleRate8k*2),
	}, nil
}

// SetMode updates the frame seal mode (ModeAISynth vs ModeHumanAgent) for subsequent 1s blocks.
func (w *StreamWAVWriter) SetMode(mode string) {
	w.mu.Lock()
	if mode != "" {
		w.mode = mode
	}
	w.mu.Unlock()
}

// WriteLeft appends 8kHz Ch0 (AI/agent) PCM16 samples and flushes any complete 1s stereo frames.
func (w *StreamWAVWriter) WriteLeft(samples []int16) error {
	if len(samples) == 0 {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.ch0Pending = append(w.ch0Pending, samples...)
	return w.flushReadyLocked()
}

// WriteRight appends 8kHz Ch1 (customer) PCM16 samples and flushes any complete 1s stereo frames.
func (w *StreamWAVWriter) WriteRight(samples []int16) error {
	if len(samples) == 0 {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.ch1Pending = append(w.ch1Pending, samples...)
	return w.flushReadyLocked()
}

// FlushedSeconds reports the number of 1-second stereo frames flushed to disk so far.
func (w *StreamWAVWriter) FlushedSeconds() int {
	w.mu.Lock()
	n := w.flushedSec
	w.mu.Unlock()
	return n
}

// PendingSamples reports the current buffered samples across both channels (strictly bounded).
func (w *StreamWAVWriter) PendingSamples() (left, right int) {
	w.mu.Lock()
	left, right = len(w.ch0Pending), len(w.ch1Pending)
	w.mu.Unlock()
	return left, right
}

func (w *StreamWAVWriter) flushReadyLocked() error {
	// Flush whenever both channels have >= 1s, OR if one channel leads by >= 2s (pad lagging channel with silence)
	// so per-call RAM stays strictly bounded (<256 KB) even during long unidirectional speech.
	for {
		canPair := len(w.ch0Pending) >= SampleRate8k && len(w.ch1Pending) >= SampleRate8k
		leftAhead := len(w.ch0Pending) >= SampleRate8k*2
		rightAhead := len(w.ch1Pending) >= SampleRate8k*2
		if !canPair && !leftAhead && !rightAhead {
			return nil
		}
		if err := w.flushOneSecondLocked(); err != nil {
			return err
		}
	}
}

func (w *StreamWAVWriter) flushOneSecondLocked() error {
	var left [SampleRate8k]int16
	var right [SampleRate8k]int16

	n0 := len(w.ch0Pending)
	if n0 > SampleRate8k {
		n0 = SampleRate8k
	}
	copy(left[:n0], w.ch0Pending[:n0])
	if n0 > 0 {
		w.ch0Pending = append(w.ch0Pending[:0], w.ch0Pending[n0:]...)
	}

	n1 := len(w.ch1Pending)
	if n1 > SampleRate8k {
		n1 = SampleRate8k
	}
	copy(right[:n1], w.ch1Pending[:n1])
	if n1 > 0 {
		w.ch1Pending = append(w.ch1Pending[:0], w.ch1Pending[n1:]...)
	}

	if len(w.cfg.QIMKey) > 0 && w.mode == ModeAISynth {
		if err := EmbedLeftQIM(left[:], w.cfg.QIMKey, w.cfg.TenantTag16, w.cfg.WMTag32); err != nil {
			return fmt.Errorf("seal: embed stream left qim: %w", err)
		}
	}

	var stereo [FrameBytes1s]byte
	for i := 0; i < SampleRate8k; i++ {
		binary.LittleEndian.PutUint16(stereo[i*4:i*4+2], uint16(left[i]))
		binary.LittleEndian.PutUint16(stereo[i*4+2:i*4+4], uint16(right[i]))
	}
	if _, err := w.file.Write(stereo[:]); err != nil {
		return fmt.Errorf("seal: write stereo frame: %w", err)
	}
	if w.chain != nil {
		if _, err := w.chain.AppendFrame(stereo[:], w.mode); err != nil {
			return fmt.Errorf("seal: append chain frame: %w", err)
		}
	}
	w.dataBytes += FrameBytes1s
	w.flushedSec++
	return nil
}

// Finalize pads any remaining tail to a 1s boundary, patches the 44-byte RIFF WAV header,
// atomically renames .wav.part -> .wav, and writes <FileStem>.seal.json.
func (w *StreamWAVWriter) Finalize() (string, string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return w.finalPath, w.sealPath, nil
	}
	w.closed = true

	for len(w.ch0Pending) > 0 || len(w.ch1Pending) > 0 {
		if err := w.flushOneSecondLocked(); err != nil {
			_ = w.file.Close()
			return "", "", err
		}
	}
	if w.flushedSec == 0 {
		_ = w.file.Close()
		_ = os.Remove(w.partPath)
		return "", "", nil
	}

	hdr := buildStereoWAVHeader(w.dataBytes)
	if _, err := w.file.WriteAt(hdr[:], 0); err != nil {
		_ = w.file.Close()
		return "", "", fmt.Errorf("seal: patch wav header: %w", err)
	}
	if err := w.file.Sync(); err != nil {
		_ = w.file.Close()
		return "", "", fmt.Errorf("seal: sync wav: %w", err)
	}
	if err := w.file.Close(); err != nil {
		return "", "", fmt.Errorf("seal: close wav: %w", err)
	}
	if err := os.Rename(w.partPath, w.finalPath); err != nil {
		return "", "", fmt.Errorf("seal: rename wav: %w", err)
	}

	var sealOut string
	if w.chain != nil {
		env, err := w.chain.Finalize()
		if err != nil {
			return w.finalPath, "", fmt.Errorf("seal: finalize chain: %w", err)
		}
		raw, err := json.MarshalIndent(env, "", "  ")
		if err != nil {
			return w.finalPath, "", fmt.Errorf("seal: marshal envelope: %w", err)
		}
		if err := os.WriteFile(w.sealPath, raw, 0o600); err != nil {
			return w.finalPath, "", fmt.Errorf("seal: write seal manifest: %w", err)
		}
		sealOut = w.sealPath
	}
	return w.finalPath, sealOut, nil
}

func buildStereoWAVHeader(dataSize uint32) [44]byte {
	var h [44]byte
	copy(h[0:4], "RIFF")
	binary.LittleEndian.PutUint32(h[4:8], 36+dataSize)
	copy(h[8:12], "WAVE")
	copy(h[12:16], "fmt ")
	binary.LittleEndian.PutUint32(h[16:20], 16)              // PCM fmt chunk
	binary.LittleEndian.PutUint16(h[20:22], 1)               // PCM format
	binary.LittleEndian.PutUint16(h[22:24], 2)               // 2 channels (stereo)
	binary.LittleEndian.PutUint32(h[24:28], SampleRate8k)    // 8000 Hz
	binary.LittleEndian.PutUint32(h[28:32], SampleRate8k*4)  // byte rate = 8000*2*2
	binary.LittleEndian.PutUint16(h[32:34], 4)               // block align = 2*2
	binary.LittleEndian.PutUint16(h[34:36], 16)              // 16-bit
	copy(h[36:40], "data")
	binary.LittleEndian.PutUint32(h[40:44], dataSize)
	return h
}
