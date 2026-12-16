package seed

import "encoding/json"

// PresetVoiceSpec describes a built-in offline preset voice descriptor
// exposed in the voice studio catalog and adoptable into public.voices.
type PresetVoiceSpec struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	SpeakerRef  string          `json:"speaker_ref"`
	SourceKind  string          `json:"source_kind"`
	EngineKind  string          `json:"engine_kind"`
	TargetModel string          `json:"target_model"`
	PreviewText string          `json:"preview_text"`
	Gender      string          `json:"gender"`
	Lang        string          `json:"lang"`
	Tags        []string        `json:"tags"`
	Meta        json.RawMessage `json:"meta"`
}

// DefaultPresetVoices returns the default offline preset voice descriptors
// (Serena, Vivian, Uncle_Fu) backed by local_qwen3 CustomVoice.
func DefaultPresetVoices() []PresetVoiceSpec {
	return []PresetVoiceSpec{
		{
			ID:          "preset_qwen3_serena",
			Name:        "Serena",
			SpeakerRef:  "Serena",
			SourceKind:  "preset",
			EngineKind:  "local_qwen3",
			TargetModel: "Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice",
			PreviewText: "您好，请问有什么可以帮您？",
			Gender:      "female",
			Lang:        "zh-CN",
			Tags:        []string{"warm", "professional", "service"},
			Meta:        json.RawMessage(`{"offline":true,"builtin":true}`),
		},
		{
			ID:          "preset_qwen3_vivian",
			Name:        "Vivian",
			SpeakerRef:  "Vivian",
			SourceKind:  "preset",
			EngineKind:  "local_qwen3",
			TargetModel: "Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice",
			PreviewText: "您好，这里是智能语音客服，很高兴为您服务。",
			Gender:      "female",
			Lang:        "zh-CN",
			Tags:        []string{"bright", "crisp", "bilingual"},
			Meta:        json.RawMessage(`{"offline":true,"builtin":true}`),
		},
		{
			ID:          "preset_qwen3_uncle_fu",
			Name:        "Uncle_Fu",
			SpeakerRef:  "Uncle_Fu",
			SourceKind:  "preset",
			EngineKind:  "local_qwen3",
			TargetModel: "Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice",
			PreviewText: "您好，感谢来电，请说明您需要办理的事项。",
			Gender:      "male",
			Lang:        "zh-CN",
			Tags:        []string{"calm", "steady", "mature"},
			Meta:        json.RawMessage(`{"offline":true,"builtin":true}`),
		},
	}
}
