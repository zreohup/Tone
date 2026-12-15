package seal

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
)

var (
	ErrSyntheticInHumanEpoch = errors.New("seal: SYNTHETIC_IN_HUMAN_EPOCH")
	ErrTailerNotReady        = errors.New("seal: wav header incomplete")
)

// VerifyReport provides 1s-granularity verification diagnostics for a sealed stereo WAV recording.
type VerifyReport struct {
	Valid               bool   `json:"valid"`
	FramesChecked       int    `json:"frames_checked"`
	TamperedSeq         int64  `json:"tampered_seq"`
	TamperReason        string `json:"tamper_reason,omitempty"`
	SyntheticInHumanSeq int64  `json:"synthetic_in_human_seq"`
}

// Tailer incrementally tails an active FreeSWITCH stereo 8kHz 16-bit WAV file at 1s (32000 bytes) steps,
// advancing Chain.AppendFrame and producing a finalized Envelope on hangup.
type Tailer struct {
	mu           sync.Mutex
	wavPath      string
	chain        *Chain
	headerParsed bool
	readOffset   int64
	mode         string
	links        []Link
}

// NewTailer creates an incremental WAV tailer bound to wavPath and a fresh Chain.
func NewTailer(secret []byte, callID, wavPath, initialMode string) (*Tailer, error) {
	if initialMode == "" {
		initialMode = ModeAISynth
	}
	if !validMode(initialMode) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidMode, initialMode)
	}
	chain, err := NewChain(secret, callID)
	if err != nil {
		return nil, err
	}
	return &Tailer{
		wavPath: wavPath,
		chain:   chain,
		mode:    initialMode,
	}, nil
}

// SetMode switches the current epoch mode (e.g. ModeAISynth -> ModeHumanAgent after uuid_bridge).
func (t *Tailer) SetMode(mode string) error {
	if !validMode(mode) {
		return fmt.Errorf("%w: %q", ErrInvalidMode, mode)
	}
	t.mu.Lock()
	t.mode = mode
	t.mu.Unlock()
	return nil
}

func (t *Tailer) ensureDataOffset(f *os.File) error {
	if t.headerParsed {
		return nil
	}
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.Size() < wavHeaderBytes {
		return ErrTailerNotReady
	}
	var hdr [wavHeaderBytes]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return err
	}
	if string(hdr[0:4]) != "RIFF" || string(hdr[8:12]) != "WAVE" {
		return ErrInvalidWAV
	}
	t.headerParsed = true
	t.readOffset = wavHeaderBytes
	return nil
}

// Poll reads any newly flushed complete 1s (32000-byte) stereo frames from wavPath and appends them to the chain.
func (t *Tailer) Poll() ([]Link, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	f, err := os.Open(t.wavPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	if err := t.ensureDataOffset(f); err != nil {
		if errors.Is(err, ErrTailerNotReady) {
			return nil, nil
		}
		return nil, err
	}

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	avail := info.Size() - t.readOffset
	if avail < FrameBytes1s {
		return nil, nil
	}
	if _, err := f.Seek(t.readOffset, io.SeekStart); err != nil {
		return nil, err
	}

	var added []Link
	buf := make([]byte, FrameBytes1s)
	for avail >= FrameBytes1s {
		if _, err := io.ReadFull(f, buf); err != nil {
			return added, err
		}
		link, err := t.chain.AppendFrame(buf, t.mode)
		if err != nil {
			return added, err
		}
		t.readOffset += FrameBytes1s
		avail -= FrameBytes1s
		t.links = append(t.links, link)
		added = append(added, link)
	}
	return added, nil
}

// Finish consumes all remaining full 1s frames and any trailing <1s tail frame, then finalizes the Envelope.
func (t *Tailer) Finish() (Envelope, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	f, err := os.Open(t.wavPath)
	if err != nil {
		return Envelope{}, err
	}
	defer f.Close()

	if err := t.ensureDataOffset(f); err != nil {
		return Envelope{}, err
	}
	info, err := f.Stat()
	if err != nil {
		return Envelope{}, err
	}
	avail := info.Size() - t.readOffset
	if _, err := f.Seek(t.readOffset, io.SeekStart); err != nil {
		return Envelope{}, err
	}

	buf := make([]byte, FrameBytes1s)
	for avail >= FrameBytes1s {
		if _, err := io.ReadFull(f, buf); err != nil {
			return Envelope{}, err
		}
		link, err := t.chain.AppendFrame(buf, t.mode)
		if err != nil {
			return Envelope{}, err
		}
		t.readOffset += FrameBytes1s
		avail -= FrameBytes1s
		t.links = append(t.links, link)
	}

	// Trim down to exact 4-byte sample boundary for final partial tail frame.
	tailLen := int(avail) - (int(avail) % BytesPerFrameSample)
	if tailLen > 0 {
		tail := make([]byte, tailLen)
		if _, err := io.ReadFull(f, tail); err != nil {
			return Envelope{}, err
		}
		link, err := t.chain.AppendFrame(tail, t.mode)
		if err != nil {
			return Envelope{}, err
		}
		t.readOffset += int64(tailLen)
		t.links = append(t.links, link)
	}

	return t.chain.Finalize()
}

// WriteSealManifest persists an Envelope atomically to a .seal.json manifest path.
func WriteSealManifest(manifestPath string, env Envelope) error {
	raw, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(manifestPath)
	tmp, err := os.CreateTemp(dir, ".seal-*.json")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, manifestPath)
}

// VerifyWAVWithWatermark verifies both the cryptographic HMAC hash chain (with 1s seq localization)
// and ensures zero AI-synth QIM watermarks appear on Ch0 during ModeHumanAgent epochs.
func VerifyWAVWithWatermark(secret []byte, wavBytes []byte, env Envelope, qimKey []byte, tenantTag16 uint16) (VerifyReport, error) {
	rep := VerifyReport{
		TamperedSeq:         -1,
		SyntheticInHumanSeq: -1,
	}
	if len(secret) == 0 {
		return rep, ErrEmptySecret
	}
	if env.Version != EnvelopeVersion || env.CallID == "" || env.SampleRate != SampleRate8k || env.Channels != StereoChannels || len(env.Links) == 0 {
		return rep, ErrVerifyMismatch
	}
	pcm, err := ParseStereoWAV(wavBytes)
	if err != nil {
		return rep, err
	}
	totalSamples := uint64(len(pcm) / BytesPerFrameSample)
	if totalSamples != env.TotalSamples {
		return rep, fmt.Errorf("%w: sample count %d != envelope %d", ErrVerifyMismatch, totalSamples, env.TotalSamples)
	}

	prev := computeGenesisMAC(secret, env.CallID)
	cursor := 0
	for i, link := range env.Links {
		if link.Seq != uint64(i) || !validMode(link.Mode) || link.Samples == 0 {
			rep.TamperedSeq = int64(i)
			rep.TamperReason = "invalid_link_metadata"
			return rep, fmt.Errorf("%w: invalid link metadata at seq=%d", ErrVerifyMismatch, i)
		}
		frameLen := int(link.Samples) * BytesPerFrameSample
		if frameLen > FrameBytes1s || cursor+frameLen > len(pcm) {
			rep.TamperedSeq = int64(i)
			rep.TamperReason = "frame_boundary_mismatch"
			return rep, fmt.Errorf("%w: frame boundary mismatch at seq=%d", ErrVerifyMismatch, i)
		}
		if i < len(env.Links)-1 && frameLen != FrameBytes1s {
			rep.TamperedSeq = int64(i)
			rep.TamperReason = "non_terminal_partial_frame"
			return rep, fmt.Errorf("%w: non-terminal partial frame at seq=%d", ErrVerifyMismatch, i)
		}

		frame := pcm[cursor : cursor+frameLen]
		cursor += frameLen
		rep.FramesChecked++

		rightDigest := hashRightChannel(frame)
		wantRightBytes, decErr := hex.DecodeString(link.RightSHA)
		if decErr != nil || !hmac.Equal(rightDigest[:], wantRightBytes) {
			rep.TamperedSeq = int64(i)
			rep.TamperReason = "right_channel_hash_mismatch"
			return rep, fmt.Errorf("%w: right channel hash mismatch at seq=%d", ErrVerifyMismatch, i)
		}

		stereoDigest := sha256.Sum256(frame)
		computedMAC := stepChainMAC(secret, prev, link.Seq, link.Samples, link.Mode, rightDigest, stereoDigest)
		wantMACBytes, decErr := hex.DecodeString(link.ChainMAC)
		if decErr != nil || !hmac.Equal(computedMAC[:], wantMACBytes) {
			rep.TamperedSeq = int64(i)
			rep.TamperReason = "chain_mac_mismatch"
			return rep, fmt.Errorf("%w: chain MAC mismatch at seq=%d", ErrVerifyMismatch, i)
		}

		if len(qimKey) > 0 && link.Mode == ModeHumanAgent && frameLen == FrameBytes1s {
			ver, tag16, _, _, qErr := ExtractStereoFrameQIM(frame, qimKey, tenantTag16)
			if qErr == nil && ver == WatermarkVersion && tag16 == tenantTag16 {
				rep.SyntheticInHumanSeq = int64(i)
				rep.TamperReason = "SYNTHETIC_IN_HUMAN_EPOCH"
				return rep, fmt.Errorf("%w: detected at seq=%d", ErrSyntheticInHumanEpoch, i)
			}
		}

		prev = computedMAC
	}

	if cursor != len(pcm) {
		return rep, fmt.Errorf("%w: trailing unsealed audio bytes", ErrVerifyMismatch)
	}
	computedRoot := computeRootMAC(secret, prev, totalSamples)
	wantRootBytes, err := hex.DecodeString(env.RootMAC)
	if err != nil || !hmac.Equal(computedRoot[:], wantRootBytes) {
		return rep, fmt.Errorf("%w: root MAC mismatch", ErrVerifyMismatch)
	}
	rep.Valid = true
	return rep, nil
}
