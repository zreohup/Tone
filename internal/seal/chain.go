package seal

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
)

const (
	EnvelopeVersion     = "tone.seal.v2"
	SampleRate8k        = 8000
	StereoChannels      = 2
	BitsPerSample16     = 16
	BytesPerFrameSample = StereoChannels * (BitsPerSample16 / 8) // 4 bytes per stereo sample (Ch0 LE16 + Ch1 LE16)
	FrameBytes1s        = SampleRate8k * BytesPerFrameSample     // 32000 bytes per 1s stereo frame
	wavHeaderBytes      = 44

	ModeAISynth    = "AI_SYNTH"
	ModeAISilence  = "AI_SILENCE"
	ModeHumanAgent = "HUMAN_AGENT"
)

var (
	ErrEmptySecret      = errors.New("seal: secret key must not be empty")
	ErrEmptyCallID      = errors.New("seal: call id must not be empty")
	ErrInvalidMode      = errors.New("seal: invalid frame mode")
	ErrInvalidAlignment = errors.New("seal: stereo PCM byte length must be a non-zero multiple of 4")
	ErrFrameTooLarge    = errors.New("seal: single frame exceeds 1s (32000 bytes)")
	ErrAlreadySealed    = errors.New("seal: chain already finalized")
	ErrInvalidWAV       = errors.New("seal: malformed or unsupported stereo 8kHz 16-bit PCM WAV")
	ErrVerifyMismatch   = errors.New("seal: cryptographic hash chain verification failed")
)

// Link represents one 1-second stereo frame node in the incremental HMAC-SHA256 hash chain.
type Link struct {
	Seq        uint64 `json:"seq"`
	OffsetMS   int64  `json:"offset_ms"`
	DurationMS int64  `json:"duration_ms"`
	Samples    uint32 `json:"samples"`
	Mode       string `json:"mode"`
	RightSHA   string `json:"right_sha256"`
	ChainMAC   string `json:"chain_mac"`
}

// Envelope holds the signed hash chain manifest for a stereo call recording.
type Envelope struct {
	Version      string `json:"version"`
	CallID       string `json:"call_id"`
	SampleRate   int    `json:"sample_rate"`
	Channels     int    `json:"channels"`
	TotalSamples uint64 `json:"total_samples"`
	Links        []Link `json:"links"`
	RootMAC      string `json:"root_mac"`
}

// Chain incrementally signs 1-second stereo PCM frames with HMAC-SHA256.
type Chain struct {
	key          []byte
	callID       string
	prevMAC      [32]byte
	seq          uint64
	totalSamples uint64
	partialSeen  bool
	sealed       bool
	links        []Link
}

// NewChain initializes an incremental HMAC-SHA256 hash chain anchored to callID.
func NewChain(secret []byte, callID string) (*Chain, error) {
	if len(secret) == 0 {
		return nil, ErrEmptySecret
	}
	if callID == "" {
		return nil, ErrEmptyCallID
	}
	keyCopy := make([]byte, len(secret))
	copy(keyCopy, secret)

	genesis := computeGenesisMAC(keyCopy, callID)
	return &Chain{
		key:     keyCopy,
		callID:  callID,
		prevMAC: genesis,
	}, nil
}

// AppendFrame appends one 1s stereo PCM frame (32000 bytes, or <32000 bytes for the final tail frame)
// and returns the newly signed chain Link.
func (c *Chain) AppendFrame(stereoPCM []byte, mode string) (Link, error) {
	if c.sealed {
		return Link{}, ErrAlreadySealed
	}
	if c.partialSeen {
		return Link{}, errors.New("seal: cannot append frame after partial tail frame")
	}
	if !validMode(mode) {
		return Link{}, fmt.Errorf("%w: %q", ErrInvalidMode, mode)
	}
	if len(stereoPCM) == 0 || len(stereoPCM)%BytesPerFrameSample != 0 {
		return Link{}, ErrInvalidAlignment
	}
	if len(stereoPCM) > FrameBytes1s {
		return Link{}, ErrFrameTooLarge
	}
	if len(stereoPCM) < FrameBytes1s {
		c.partialSeen = true
	}

	samples := uint32(len(stereoPCM) / BytesPerFrameSample)
	rightDigest := hashRightChannel(stereoPCM)
	stereoDigest := sha256.Sum256(stereoPCM)
	nextMAC := stepChainMAC(c.key, c.prevMAC, c.seq, samples, mode, rightDigest, stereoDigest)

	offsetMS := int64((c.totalSamples * 1000) / SampleRate8k)
	durMS := int64((uint64(samples) * 1000) / SampleRate8k)
	link := Link{
		Seq:        c.seq,
		OffsetMS:   offsetMS,
		DurationMS: durMS,
		Samples:    samples,
		Mode:       mode,
		RightSHA:   hex.EncodeToString(rightDigest[:]),
		ChainMAC:   hex.EncodeToString(nextMAC[:]),
	}

	c.prevMAC = nextMAC
	c.seq++
	c.totalSamples += uint64(samples)
	c.links = append(c.links, link)
	return link, nil
}

// Finalize seals the incremental chain and produces the verifiable Envelope.
func (c *Chain) Finalize() (Envelope, error) {
	if c.sealed {
		return Envelope{}, ErrAlreadySealed
	}
	if len(c.links) == 0 {
		return Envelope{}, errors.New("seal: cannot finalize empty chain")
	}
	c.sealed = true
	root := computeRootMAC(c.key, c.prevMAC, c.totalSamples)
	linksCopy := make([]Link, len(c.links))
	copy(linksCopy, c.links)
	return Envelope{
		Version:      EnvelopeVersion,
		CallID:       c.callID,
		SampleRate:   SampleRate8k,
		Channels:     StereoChannels,
		TotalSamples: c.totalSamples,
		Links:        linksCopy,
		RootMAC:      hex.EncodeToString(root[:]),
	}, nil
}

// BuildStereoWAV wraps raw interleaved stereo 8kHz 16-bit LE PCM bytes with a canonical 44-byte RIFF/WAVE header.
func BuildStereoWAV(stereoPCM []byte) ([]byte, error) {
	if len(stereoPCM)%BytesPerFrameSample != 0 {
		return nil, ErrInvalidAlignment
	}
	dataLen := uint32(len(stereoPCM))
	out := make([]byte, wavHeaderBytes+len(stereoPCM))
	copy(out[0:4], "RIFF")
	binary.LittleEndian.PutUint32(out[4:8], uint32(36)+dataLen)
	copy(out[8:12], "WAVE")
	copy(out[12:16], "fmt ")
	binary.LittleEndian.PutUint32(out[16:20], uint32(16))
	binary.LittleEndian.PutUint16(out[20:22], uint16(1)) // PCM
	binary.LittleEndian.PutUint16(out[22:24], uint16(StereoChannels))
	binary.LittleEndian.PutUint32(out[24:28], uint32(SampleRate8k))
	binary.LittleEndian.PutUint32(out[28:32], uint32(SampleRate8k*BytesPerFrameSample))
	binary.LittleEndian.PutUint16(out[32:34], uint16(BytesPerFrameSample))
	binary.LittleEndian.PutUint16(out[34:36], uint16(BitsPerSample16))
	copy(out[36:40], "data")
	binary.LittleEndian.PutUint32(out[40:44], dataLen)
	copy(out[wavHeaderBytes:], stereoPCM)
	return out, nil
}

// ParseStereoWAV validates a stereo 8kHz 16-bit PCM WAV container and returns the raw interleaved PCM data slice.
func ParseStereoWAV(wavBytes []byte) ([]byte, error) {
	if len(wavBytes) < wavHeaderBytes {
		return nil, ErrInvalidWAV
	}
	if string(wavBytes[0:4]) != "RIFF" || string(wavBytes[8:12]) != "WAVE" {
		return nil, ErrInvalidWAV
	}
	offset := 12
	var fmtFound bool
	for offset+8 <= len(wavBytes) {
		chunkID := string(wavBytes[offset : offset+4])
		chunkSize := int(binary.LittleEndian.Uint32(wavBytes[offset+4 : offset+8]))
		offset += 8
		if chunkSize < 0 || offset+chunkSize > len(wavBytes) {
			return nil, ErrInvalidWAV
		}
		if chunkID == "fmt " {
			if chunkSize < 16 {
				return nil, ErrInvalidWAV
			}
			audioFmt := binary.LittleEndian.Uint16(wavBytes[offset : offset+2])
			channels := binary.LittleEndian.Uint16(wavBytes[offset+2 : offset+4])
			rate := binary.LittleEndian.Uint32(wavBytes[offset+4 : offset+8])
			bits := binary.LittleEndian.Uint16(wavBytes[offset+14 : offset+16])
			if audioFmt != 1 || channels != StereoChannels || rate != SampleRate8k || bits != BitsPerSample16 {
				return nil, ErrInvalidWAV
			}
			fmtFound = true
		} else if chunkID == "data" {
			if !fmtFound {
				return nil, ErrInvalidWAV
			}
			pcm := wavBytes[offset : offset+chunkSize]
			if len(pcm) == 0 || len(pcm)%BytesPerFrameSample != 0 {
				return nil, ErrInvalidWAV
			}
			return pcm, nil
		}
		offset += chunkSize
		if chunkSize%2 == 1 && offset < len(wavBytes) {
			offset++
		}
	}
	return nil, ErrInvalidWAV
}

// VerifyWAV cryptographically verifies a stereo WAV file against a signed Envelope.
func VerifyWAV(secret []byte, wavBytes []byte, env Envelope) error {
	if len(secret) == 0 {
		return ErrEmptySecret
	}
	if env.Version != EnvelopeVersion || env.CallID == "" || env.SampleRate != SampleRate8k || env.Channels != StereoChannels || len(env.Links) == 0 {
		return ErrVerifyMismatch
	}
	pcm, err := ParseStereoWAV(wavBytes)
	if err != nil {
		return err
	}
	totalSamples := uint64(len(pcm) / BytesPerFrameSample)
	if totalSamples != env.TotalSamples {
		return fmt.Errorf("%w: sample count %d != envelope %d", ErrVerifyMismatch, totalSamples, env.TotalSamples)
	}

	prev := computeGenesisMAC(secret, env.CallID)
	cursor := 0
	for i, link := range env.Links {
		if link.Seq != uint64(i) || !validMode(link.Mode) || link.Samples == 0 {
			return fmt.Errorf("%w: invalid link metadata at seq=%d", ErrVerifyMismatch, i)
		}
		frameLen := int(link.Samples) * BytesPerFrameSample
		if frameLen > FrameBytes1s || cursor+frameLen > len(pcm) {
			return fmt.Errorf("%w: frame boundary mismatch at seq=%d", ErrVerifyMismatch, i)
		}
		if i < len(env.Links)-1 && frameLen != FrameBytes1s {
			return fmt.Errorf("%w: non-terminal partial frame at seq=%d", ErrVerifyMismatch, i)
		}

		frame := pcm[cursor : cursor+frameLen]
		cursor += frameLen

		rightDigest := hashRightChannel(frame)
		wantRightBytes, decErr := hex.DecodeString(link.RightSHA)
		if decErr != nil || !hmac.Equal(rightDigest[:], wantRightBytes) {
			return fmt.Errorf("%w: right channel hash mismatch at seq=%d", ErrVerifyMismatch, i)
		}

		stereoDigest := sha256.Sum256(frame)
		computedMAC := stepChainMAC(secret, prev, link.Seq, link.Samples, link.Mode, rightDigest, stereoDigest)
		wantMACBytes, decErr := hex.DecodeString(link.ChainMAC)
		if decErr != nil || !hmac.Equal(computedMAC[:], wantMACBytes) {
			return fmt.Errorf("%w: chain MAC mismatch at seq=%d", ErrVerifyMismatch, i)
		}
		prev = computedMAC
	}

	if cursor != len(pcm) {
		return fmt.Errorf("%w: trailing unsealed audio bytes", ErrVerifyMismatch)
	}
	computedRoot := computeRootMAC(secret, prev, totalSamples)
	wantRootBytes, err := hex.DecodeString(env.RootMAC)
	if err != nil || !hmac.Equal(computedRoot[:], wantRootBytes) {
		return fmt.Errorf("%w: root MAC mismatch", ErrVerifyMismatch)
	}
	return nil
}

func validMode(m string) bool {
	return m == ModeAISynth || m == ModeAISilence || m == ModeHumanAgent
}

func hashRightChannel(stereoPCM []byte) [32]byte {
	h := sha256.New()
	for i := 2; i+2 <= len(stereoPCM); i += 4 {
		h.Write(stereoPCM[i : i+2])
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func computeGenesisMAC(key []byte, callID string) [32]byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(EnvelopeVersion + "|" + callID))
	var out [32]byte
	copy(out[:], mac.Sum(nil))
	return out
}

func stepChainMAC(key []byte, prev [32]byte, seq uint64, samples uint32, mode string, rightSHA [32]byte, stereoSHA [32]byte) [32]byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(prev[:])
	var hdr [12]byte
	binary.BigEndian.PutUint64(hdr[0:8], seq)
	binary.BigEndian.PutUint32(hdr[8:12], samples)
	mac.Write(hdr[:])
	mac.Write([]byte(mode))
	mac.Write([]byte{0})
	mac.Write(rightSHA[:])
	mac.Write(stereoSHA[:])
	var out [32]byte
	copy(out[:], mac.Sum(nil))
	return out
}

func computeRootMAC(key []byte, last [32]byte, totalSamples uint64) [32]byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(last[:])
	var tail [8]byte
	binary.BigEndian.PutUint64(tail[:], totalSamples)
	mac.Write(tail[:])
	mac.Write([]byte("|FINAL"))
	var out [32]byte
	copy(out[:], mac.Sum(nil))
	return out
}
