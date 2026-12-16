package packs

import "embed"

// VoiceStudioSkillMD holds the embedded default voice-studio collaboration skill Markdown.
//
//go:embed default/skills/voice-studio/SKILL.md
var VoiceStudioSkillMD string

// CallOpsSkillMD holds the embedded default call-ops collaboration skill Markdown.
//
//go:embed default/skills/call-ops/SKILL.md
var CallOpsSkillMD string

// SkillsFS exposes embedded pack skill files without depending on the process working directory.
//
//go:embed default/skills/voice-studio/SKILL.md default/skills/call-ops/SKILL.md
var SkillsFS embed.FS
