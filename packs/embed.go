package packs

import "embed"

// VoiceStudioSkillMD holds the embedded default voice-studio collaboration skill Markdown.
//
//go:embed default/skills/voice-studio/SKILL.md
var VoiceStudioSkillMD string

// SkillsFS exposes embedded pack skill files without depending on the process working directory.
//
//go:embed default/skills/voice-studio/SKILL.md
var SkillsFS embed.FS
