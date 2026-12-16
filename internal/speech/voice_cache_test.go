package speech

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func makeTestTonePCM24k(samples int) []int16 {
	pcm := make([]int16, samples)
	for i := 0; i < samples; i++ {
		v := math.Sin(2 * math.Pi * 440 * float64(i) / 24000.0)
		pcm[i] = int16(v * 12000)
	}
	return pcm
}

func pcm16ToLEBytes(pcm []int16) []byte {
	buf := make([]byte, len(pcm)*2)
	for i, s := range pcm {
		binary.LittleEndian.PutUint16(buf[i*2:i*2+2], uint16(s))
	}
	return buf
}

func TestMOSSLocalBuiltinVoices(t *testing.T) {
	builtins := MOSSLocalBuiltinVoices()
	if len(builtins) != 3 {
		t.Fatalf("expected 3 builtin voices, got %d", len(builtins))
	}
	want := map[string]bool{
		"moss_warm_f":   false,
		"moss_steady_m": false,
		"moss_clear_f":  false,
	}
	for _, v := range builtins {
		if v.EngineKind != EngineLocalMOSS {
			t.Errorf("voice %s engine = %q, want %q", v.SpeakerRef, v.EngineKind, EngineLocalMOSS)
		}
		if _, ok := want[v.SpeakerRef]; ok {
			want[v.SpeakerRef] = true
		}
	}
	for ref, seen := range want {
		if !seen {
			t.Errorf("missing builtin speaker_ref %q", ref)
		}
	}
}

func TestMOSSLocalClientListVoicesAndFallback(t *testing.T) {
	var authHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader = r.Header.Get("Authorization")
		if r.URL.Path == "/v1/voices" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"voices":[{"id":"moss_custom_1","name":"自定义播报女声","gender":"female","lang":"zh-CN","tags":["播报"]}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	client := NewMOSSLocalClient(srv.URL, "secret-token", srv.Client())
	voices, err := client.ListVoices(context.Background())
	if err != nil {
		t.Fatalf("ListVoices failed: %v", err)
	}
	if authHeader != "Bearer secret-token" {
		t.Fatalf("unexpected Authorization header: %q", authHeader)
	}
	if len(voices) != 4 {
		t.Fatalf("expected 4 merged voices (3 builtins + 1 remote), got %d", len(voices))
	}
	for _, v := range voices {
		if !v.EngineReady {
			t.Errorf("expected EngineReady=true for %s", v.SpeakerRef)
		}
	}

	// Verify /v1/voices 404 -> /speakers fallback.
	var hitSpeakers bool
	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/voices":
			http.NotFound(w, r)
		case "/speakers":
			hitSpeakers = true
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`["moss_studio_m","moss_warm_f"]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer fallbackSrv.Close()

	fbClient := NewMOSSLocalClient(fallbackSrv.URL, "", fallbackSrv.Client())
	fbVoices, err := fbClient.ListVoices(context.Background())
	if err != nil {
		t.Fatalf("ListVoices fallback failed: %v", err)
	}
	if !hitSpeakers {
		t.Fatal("expected fallback request to /speakers")
	}
	if len(fbVoices) != 4 {
		t.Fatalf("expected 4 deduplicated voices after fallback, got %d", len(fbVoices))
	}
}

func TestMOSSLocalClientDesignVoice(t *testing.T) {
	tone := makeTestTonePCM24k(4800) // 200ms at 24kHz
	wavData := EncodeMonoWAV(tone, 24000)
	pcmData := pcm16ToLEBytes(tone)

	var gotN int
	var gotFormat string
	var gotSR int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/voice/generations" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Instruction    string `json:"instruction"`
			Text           string `json:"text"`
			N              int    `json:"n"`
			ResponseFormat string `json:"response_format"`
			SampleRate     int    `json:"sample_rate"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotN = req.N
		gotFormat = req.ResponseFormat
		gotSR = req.SampleRate

		resp := map[string]any{
			"data": []map[string]any{
				{
					"index":       0,
					"b64_json":    base64.StdEncoding.EncodeToString(wavData),
					"duration_ms": 200,
				},
				{
					"index":    1,
					"b64_json": base64.StdEncoding.EncodeToString(pcmData),
				},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	client := NewMOSSLocalClient(srv.URL, "", srv.Client())
	cands, err := client.DesignVoice(context.Background(), "温和亲切的中文女声", "您好，欢迎致电服务中心。", 5)
	if err != nil {
		t.Fatalf("DesignVoice failed: %v", err)
	}
	if gotN != 3 {
		t.Fatalf("expected n clamped to 3, got %d", gotN)
	}
	if gotFormat != "wav" || gotSR != 24000 {
		t.Fatalf("unexpected request format=%q sr=%d", gotFormat, gotSR)
	}
	if len(cands) != 2 {
		t.Fatalf("expected 2 candidates, got %d", len(cands))
	}
	for i, c := range cands {
		if c.SampleRate != 24000 {
			t.Errorf("cand[%d] sampleRate = %d, want 24000", i, c.SampleRate)
		}
		if c.DurationMS != 200 {
			t.Errorf("cand[%d] durationMS = %d, want 200", i, c.DurationMS)
		}
		if len(c.WAV24k) <= 44 || string(c.WAV24k[:4]) != "RIFF" {
			t.Errorf("cand[%d] expected valid RIFF WAV bytes", i)
		}
	}
}

func TestMOSSLocalClientSynthesizeStreamAndWAV(t *testing.T) {
	tone := makeTestTonePCM24k(1200) // 50ms = 2 full 20ms frames + 10ms tail
	pcmRaw := pcm16ToLEBytes(tone)
	wavRaw := EncodeMonoWAV(tone, 24000)

	var lastPayload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/audio/speech" {
			http.NotFound(w, r)
			return
		}
		lastPayload = nil
		if err := json.NewDecoder(r.Body).Decode(&lastPayload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if _, hasRef := lastPayload["reference_audio"]; hasRef {
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(wavRaw)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(pcmRaw)
	}))
	defer srv.Close()

	client := NewMOSSLocalClient(srv.URL, "", srv.Client())

	// Preset streaming (raw PCM).
	var collected []int16
	firstAudio, err := client.SynthesizeStream(context.Background(), MOSSLocalTTSRequest{
		Text:       "您好，请问有什么可以帮您？",
		SpeakerRef: "moss_steady_m",
	}, func(pcm24k []int16) error {
		collected = append(collected, pcm24k...)
		return nil
	})
	if err != nil {
		t.Fatalf("SynthesizeStream preset failed: %v", err)
	}
	if firstAudio <= 0 {
		t.Fatalf("expected positive firstAudio duration, got %v", firstAudio)
	}
	if len(collected) != len(tone) {
		t.Fatalf("collected %d samples, want %d", len(collected), len(tone))
	}
	if lastPayload["voice"] != "moss_steady_m" {
		t.Fatalf("expected voice=moss_steady_m, got %v", lastPayload["voice"])
	}

	// Designed mode (reference_audio + reference_text, WAV header stripped automatically).
	refWAV := EncodeMonoWAV(makeTestTonePCM24k(480), 24000)
	outWAV, err := client.SynthesizeWAV(context.Background(), MOSSLocalTTSRequest{
		Text:           "您的业务已受理。",
		ReferenceAudio: refWAV,
		ReferenceText:  "参考音频文本",
	})
	if err != nil {
		t.Fatalf("SynthesizeWAV designed failed: %v", err)
	}
	if lastPayload["reference_text"] != "参考音频文本" {
		t.Fatalf("expected reference_text in payload, got %v", lastPayload["reference_text"])
	}
	if lastPayload["reference_audio"] != base64.StdEncoding.EncodeToString(refWAV) {
		t.Fatalf("reference_audio mismatch")
	}
	decoded, sr, err := DecodeMonoWAV(outWAV)
	if err != nil {
		t.Fatalf("DecodeMonoWAV failed: %v", err)
	}
	if sr != 24000 || len(decoded) != len(tone) {
		t.Fatalf("decoded sr=%d samples=%d, want 24000/%d", sr, len(decoded), len(tone))
	}
}

func TestSaveVoiceRefWAVAndPathTraversalRejection(t *testing.T) {
	audioDir := t.TempDir()
	wav := EncodeMonoWAV(makeTestTonePCM24k(480), 24000)

	refPath, sealHash, err := SaveVoiceRefWAV(audioDir, "tenant_a", "vc_001", wav)
	if err != nil {
		t.Fatalf("SaveVoiceRefWAV failed: %v", err)
	}

	wantPath := filepath.Join(audioDir, "voices", "tenant_a", "vc_001.wav")
	if refPath != wantPath {
		t.Fatalf("refPath = %q, want %q", refPath, wantPath)
	}
	info, err := os.Stat(refPath)
	if err != nil {
		t.Fatalf("stat saved wav failed: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("saved wav perm = %o, want 0600", info.Mode().Perm())
	}
	sum := sha256.Sum256(wav)
	if sealHash != hex.EncodeToString(sum[:]) {
		t.Fatalf("sealHash mismatch: got %s, want %s", sealHash, hex.EncodeToString(sum[:]))
	}

	badSegments := [][2]string{
		{"../escape", "vc_1"},
		{"tenant_a", "../escape"},
		{"tenant/a", "vc_1"},
		{"tenant_a", `vc\1`},
		{"..", "vc_1"},
		{".", "vc_1"},
		{"", "vc_1"},
		{"tenant_a", ""},
	}
	for _, tc := range badSegments {
		if _, _, err := SaveVoiceRefWAV(audioDir, tc[0], tc[1], wav); !errors.Is(err, ErrInvalidVoiceSegment) {
			t.Errorf("SaveVoiceRefWAV(%q, %q) err = %v, want ErrInvalidVoiceSegment", tc[0], tc[1], err)
		}
	}
}

func TestVoiceRefCacheZeroDiskIOAndTamperDetection(t *testing.T) {
	audioDir := t.TempDir()
	wav := EncodeMonoWAV(makeTestTonePCM24k(960), 24000)
	refPath, sealHash, err := SaveVoiceRefWAV(audioDir, "t1", "v1", wav)
	if err != nil {
		t.Fatalf("SaveVoiceRefWAV failed: %v", err)
	}

	cache := NewVoiceRefCache(128, 32<<20)

	// First load: disk miss -> loads and caches.
	entry, hit, err := cache.GetOrLoad("t1", "v1", refPath, sealHash, "参考台词")
	if err != nil {
		t.Fatalf("first GetOrLoad failed: %v", err)
	}
	if hit {
		t.Fatal("expected hit=false on first load")
	}
	if entry.SealHash != sealHash || entry.Transcript != "参考台词" || len(entry.WAVBytes) != len(wav) {
		t.Fatalf("unexpected entry: %+v", entry)
	}

	// Remove file from disk to prove second GetOrLoad performs zero disk I/O.
	if err := os.Remove(refPath); err != nil {
		t.Fatalf("remove ref wav failed: %v", err)
	}
	entry2, hit2, err := cache.GetOrLoad("t1", "v1", refPath, sealHash, "参考台词")
	if err != nil {
		t.Fatalf("cached GetOrLoad failed after file removal: %v", err)
	}
	if !hit2 {
		t.Fatal("expected hit=true on cached lookup")
	}
	if len(entry2.WAVBytes) != len(wav) {
		t.Fatalf("cached WAV length = %d, want %d", len(entry2.WAVBytes), len(wav))
	}

	entries, totalBytes, hits, misses := cache.Stats()
	if entries != 1 || totalBytes != int64(len(wav)) || hits != 1 || misses != 1 {
		t.Fatalf("unexpected stats: entries=%d bytes=%d hits=%d misses=%d", entries, totalBytes, hits, misses)
	}

	// Tamper detection after invalidation.
	cache.Invalidate("t1", "v1")
	tampered := append([]byte(nil), wav...)
	tampered[len(tampered)-1] ^= 0xFF
	if err := os.WriteFile(refPath, tampered, 0o600); err != nil {
		t.Fatalf("write tampered wav failed: %v", err)
	}
	if _, _, err := cache.GetOrLoad("t1", "v1", refPath, sealHash, "参考台词"); !errors.Is(err, ErrVoiceSealMismatch) {
		t.Fatalf("expected ErrVoiceSealMismatch on tampered file, got %v", err)
	}

	// Path traversal rejection in GetOrLoad.
	if _, _, err := cache.GetOrLoad("t1", "v2", audioDir+"/../outside.wav", "", ""); !errors.Is(err, ErrInvalidVoicePath) {
		t.Fatalf("expected ErrInvalidVoicePath, got %v", err)
	}
}

func TestVoiceRefCacheSystemAndCrossTenantPathRejection(t *testing.T) {
	audioDir := t.TempDir()
	wav := EncodeMonoWAV(makeTestTonePCM24k(480), 24000)

	otherPath, otherHash, err := SaveVoiceRefWAV(audioDir, "tenant_b", "vc_secret", wav)
	if err != nil {
		t.Fatalf("SaveVoiceRefWAV tenant_b failed: %v", err)
	}
	tenantADir := filepath.Join(audioDir, "voices", "tenant_a")
	if err := os.MkdirAll(tenantADir, 0o700); err != nil {
		t.Fatalf("mkdir tenant_a failed: %v", err)
	}
	nonWAVPath := filepath.Join(tenantADir, "vc_note.txt")
	if err := os.WriteFile(nonWAVPath, []byte("not wav"), 0o600); err != nil {
		t.Fatalf("write non-wav failed: %v", err)
	}
	symlinkPath := filepath.Join(tenantADir, "vc_link.wav")
	if err := os.Symlink(otherPath, symlinkPath); err != nil {
		t.Fatalf("symlink failed: %v", err)
	}

	cache := NewVoiceRefCache(16, 4<<20)

	cases := []struct {
		name     string
		tenantID string
		path     string
		hash     string
	}{
		{name: "system_etc_passwd", tenantID: "tenant_a", path: "/etc/passwd"},
		{name: "system_fake_wav", tenantID: "tenant_a", path: "/etc/passwd.wav"},
		{name: "cross_tenant_wav", tenantID: "tenant_a", path: otherPath, hash: otherHash},
		{name: "non_wav_suffix", tenantID: "tenant_a", path: nonWAVPath},
		{name: "cross_tenant_traversal", tenantID: "tenant_a", path: tenantADir + "/../tenant_b/vc_secret.wav"},
		{name: "symlink_escape", tenantID: "tenant_a", path: symlinkPath, hash: otherHash},
	}
	for _, tc := range cases {
		if _, _, err := cache.GetOrLoad(tc.tenantID, "vc_probe", tc.path, tc.hash, ""); !errors.Is(err, ErrInvalidVoicePath) {
			t.Errorf("%s: GetOrLoad(%q, %q) err = %v, want ErrInvalidVoicePath", tc.name, tc.tenantID, tc.path, err)
		}
	}

	// Legitimate tenant_b load still succeeds.
	if entry, hit, err := cache.GetOrLoad("tenant_b", "vc_secret", otherPath, otherHash, "ok"); err != nil || hit || len(entry.WAVBytes) != len(wav) {
		t.Fatalf("legitimate tenant_b load failed: hit=%v len=%d err=%v", hit, len(entry.WAVBytes), err)
	}
}

func TestVoiceRefCacheLRUEvictionAndConcurrency(t *testing.T) {
	// Entry count cap (default 128).
	cache := NewVoiceRefCache(0, 0)
	payload := make([]byte, 64)
	for i := 0; i < 135; i++ {
		id := hex.EncodeToString([]byte{byte(i >> 8), byte(i)})
		cache.Put(VoiceRefEntry{
			TenantID: "t1",
			VoiceID:  id,
			SealHash: id,
			WAVBytes: payload,
		})
	}
	entries, totalBytes, _, _ := cache.Stats()
	if entries != 128 {
		t.Fatalf("expected 128 entries after cap eviction, got %d", entries)
	}
	if totalBytes != 128*64 {
		t.Fatalf("expected %d totalBytes, got %d", 128*64, totalBytes)
	}

	// Byte cap eviction.
	byteCache := NewVoiceRefCache(128, 1000)
	chunk := make([]byte, 400)
	byteCache.Put(VoiceRefEntry{TenantID: "t1", VoiceID: "v1", SealHash: "h1", WAVBytes: chunk})
	byteCache.Put(VoiceRefEntry{TenantID: "t1", VoiceID: "v2", SealHash: "h2", WAVBytes: chunk})
	// Touch v1 so v2 becomes LRU.
	if _, hit, err := byteCache.GetOrLoad("t1", "v1", "/nonexistent", "h1", ""); err != nil || !hit {
		t.Fatalf("expected v1 cache hit, hit=%v err=%v", hit, err)
	}
	// Adding v3 (400B) pushes total to 1200B > 1000B -> evicts v2, keeps v1 and v3.
	byteCache.Put(VoiceRefEntry{TenantID: "t1", VoiceID: "v3", SealHash: "h3", WAVBytes: chunk})
	bEntries, bBytes, _, _ := byteCache.Stats()
	if bEntries != 2 || bBytes != 800 {
		t.Fatalf("expected 2 entries / 800 bytes, got %d / %d", bEntries, bBytes)
	}
	if _, hit, err := byteCache.GetOrLoad("t1", "v1", "/nonexistent", "h1", ""); err != nil || !hit {
		t.Fatalf("expected v1 to survive LRU eviction, hit=%v err=%v", hit, err)
	}

	// Concurrency safety check under -race.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			for i := 0; i < 32; i++ {
				vid := hex.EncodeToString([]byte{byte(gid), byte(i)})
				byteCache.Put(VoiceRefEntry{TenantID: "t1", VoiceID: vid, SealHash: vid, WAVBytes: chunk})
				_, _, _ = byteCache.GetOrLoad("t1", vid, "/nonexistent", vid, "")
				if i%5 == 0 {
					byteCache.Invalidate("t1", vid)
				}
				_, _, _, _ = byteCache.Stats()
			}
		}(g)
	}
	wg.Wait()
}
