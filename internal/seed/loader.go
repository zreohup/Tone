package seed

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

var (
	ErrEmptyTenantID  = errors.New("seed: tenant id must not be empty")
	ErrEmptyPackDir   = errors.New("seed: pack directory must not be empty")
	ErrStoreRequired  = errors.New("seed: target store required")
	ErrPathTraversal  = errors.New("seed: prompt_file escapes pack directory")
	ErrInvalidPackDoc = errors.New("seed: invalid pack.yaml document")
)

// Pack represents a complete industry configuration bundle parsed from pack.yaml.
type Pack struct {
	Code      string         `json:"code"`
	Name      string         `json:"name"`
	Version   string         `json:"version"`
	SpeechCfg SpeechCfg      `json:"speech_cfg"`
	Schemas   []SchemaSpec   `json:"schemas"`
	Guards    []GuardSpec    `json:"guards"`
	Resources []ResourceSpec `json:"resources"`
	Schedules []ScheduleSpec `json:"schedules"`
	Routes    []RouteSpec    `json:"routes"`
	Groups    []GroupSpec    `json:"groups"`
	Digest    string         `json:"digest"`
}

type SpeechCfg struct {
	Code          string `json:"code"`
	VoiceID       string `json:"voice_id"`
	SampleRateHz  int    `json:"sample_rate_hz"`
	ASRChunkMS    int    `json:"asr_chunk_ms"`
	VADHangoverMS int    `json:"vad_hangover_ms"`
	BargeIn       bool   `json:"barge_in"`
	WelcomeText   string `json:"welcome_text"`
	SystemPrompt  string `json:"system_prompt"`
	PromptFile    string `json:"prompt_file,omitempty"`
}

type SchemaSpec struct {
	Code                string         `json:"code"`
	Title               string         `json:"title"`
	RequireRightChannel bool           `json:"require_right_channel"`
	SchemaJSON          string         `json:"schema_json"`
	ParsedDefinition    map[string]any `json:"parsed_definition"`
}

type GuardSpec struct {
	Code           string   `json:"code"`
	Action         string   `json:"action"`
	TransferTarget string   `json:"transfer_target,omitempty"`
	ReplyText      string   `json:"reply_text,omitempty"`
	Keywords       []string `json:"keywords"`
}

type ResourceSpec struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Capacity int    `json:"capacity"`
	GroupID  string `json:"group_id,omitempty"`
}

type ScheduleSpec struct {
	ResourceID string `json:"resource_id"`
	SlotDate   string `json:"slot_date"`
	SlotCode   string `json:"slot_code"`
	Status     string `json:"status"`
	Capacity   int    `json:"capacity"`
	SourceRank int    `json:"source_rank"`
}

type RouteSpec struct {
	Pattern    string   `json:"pattern"`
	Direction  string   `json:"direction"`
	PresetCode string   `json:"preset_code"`
	GuardCode  string   `json:"guard_code,omitempty"`
	SchemaCode string   `json:"schema_code,omitempty"`
	GroupID    string   `json:"group_id,omitempty"`
	KBIDs      []string `json:"kb_ids,omitempty"`
}

type GroupSpec struct {
	ID            string   `json:"id"`
	Role          string   `json:"role,omitempty"`
	Name          string   `json:"name"`
	Description   string   `json:"description,omitempty"`
	BotName       string   `json:"bot_name,omitempty"`
	PromptFile    string   `json:"prompt_file,omitempty"`
	PromptContent string   `json:"prompt_content,omitempty"`
	Scopes        []string `json:"scopes,omitempty"`
}

// Store defines the idempotent persistence contract for seeding all 7 domain entities.
type Store interface {
	UpsertSpeechCfg(ctx context.Context, tenantID string, cfg SpeechCfg) error
	UpsertSchema(ctx context.Context, tenantID string, spec SchemaSpec) error
	UpsertGuard(ctx context.Context, tenantID string, spec GuardSpec) error
	UpsertResource(ctx context.Context, tenantID string, spec ResourceSpec) error
	UpsertSchedule(ctx context.Context, tenantID string, spec ScheduleSpec) (applied bool, err error)
	UpsertRoute(ctx context.Context, tenantID string, spec RouteSpec) error
	UpsertGroup(ctx context.Context, tenantID string, spec GroupSpec) error
}

// LoadReport summarizes an idempotent pack load execution.
type LoadReport struct {
	PackCode         string
	Version          string
	Digest           string
	SpeechConfigured bool
	SchemasUpserted  int
	GuardsUpserted   int
	ResourcesLoaded  int
	SchedulesApplied int
	SchedulesSkipped int
	RoutesUpserted   int
	GroupsUpserted   int
}

// Loader parses and idempotently applies industry pack directories.
type Loader struct {
	store Store
}

// NewLoader builds a validated pack Loader.
func NewLoader(store Store) (*Loader, error) {
	if store == nil {
		return nil, ErrStoreRequired
	}
	return &Loader{store: store}, nil
}

// ReadPack reads and validates pack.yaml and any referenced markdown prompt files inside packDir.
func ReadPack(packDir string) (*Pack, error) {
	cleanDir := strings.TrimSpace(packDir)
	if cleanDir == "" {
		return nil, ErrEmptyPackDir
	}
	absDir, err := filepath.Abs(cleanDir)
	if err != nil {
		return nil, fmt.Errorf("seed: resolve pack dir: %w", err)
	}
	yamlPath := filepath.Join(absDir, "pack.yaml")
	rawBytes, err := os.ReadFile(yamlPath)
	if err != nil {
		return nil, fmt.Errorf("seed: read %s: %w", yamlPath, err)
	}

	pack, err := parsePackYAML(string(rawBytes))
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(pack.Code) == "" {
		return nil, fmt.Errorf("%w: missing code", ErrInvalidPackDoc)
	}

	if pack.SpeechCfg.PromptFile != "" {
		txt, err := readContainedFile(absDir, pack.SpeechCfg.PromptFile)
		if err != nil {
			return nil, err
		}
		pack.SpeechCfg.SystemPrompt = strings.TrimSpace(txt)
	}

	for i := range pack.Schemas {
		def := make(map[string]any)
		rawSchema := strings.TrimSpace(pack.Schemas[i].SchemaJSON)
		if rawSchema == "" {
			return nil, fmt.Errorf("%w: schema %q missing schema_json", ErrInvalidPackDoc, pack.Schemas[i].Code)
		}
		if err := json.Unmarshal([]byte(rawSchema), &def); err != nil {
			return nil, fmt.Errorf("%w: schema %q invalid json: %v", ErrInvalidPackDoc, pack.Schemas[i].Code, err)
		}
		pack.Schemas[i].ParsedDefinition = def
	}

	for i := range pack.Schedules {
		if pack.Schedules[i].SourceRank <= 0 {
			pack.Schedules[i].SourceRank = 1
		}
		pack.Schedules[i].Status = strings.ToUpper(strings.TrimSpace(pack.Schedules[i].Status))
		if pack.Schedules[i].Status != "OPEN" && pack.Schedules[i].Status != "CLOSED" {
			return nil, fmt.Errorf("%w: schedule %s/%s invalid status %q", ErrInvalidPackDoc, pack.Schedules[i].ResourceID, pack.Schedules[i].SlotCode, pack.Schedules[i].Status)
		}
	}

	for i := range pack.Groups {
		if pack.Groups[i].PromptFile != "" {
			txt, err := readContainedFile(absDir, pack.Groups[i].PromptFile)
			if err != nil {
				return nil, err
			}
			pack.Groups[i].PromptContent = strings.TrimSpace(txt)
		}
	}

	canonical, err := json.Marshal(pack)
	if err != nil {
		return nil, fmt.Errorf("seed: canonicalize pack: %w", err)
	}
	sum := sha256.Sum256(canonical)
	pack.Digest = hex.EncodeToString(sum[:])
	return pack, nil
}

// LoadDir reads packDir and idempotently upserts speech_cfg, schemas, guards, resources,
// schedules, routes, and groups under tenantID in dependency order.
func (l *Loader) LoadDir(ctx context.Context, tenantID string, packDir string) (*LoadReport, error) {
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		return nil, ErrEmptyTenantID
	}
	pack, err := ReadPack(packDir)
	if err != nil {
		return nil, err
	}

	report := &LoadReport{
		PackCode: pack.Code,
		Version:  pack.Version,
		Digest:   pack.Digest,
	}

	for _, grp := range pack.Groups {
		if err := l.store.UpsertGroup(ctx, tid, grp); err != nil {
			return nil, fmt.Errorf("seed: upsert group %s: %w", grp.ID, err)
		}
		report.GroupsUpserted++
	}

	if strings.TrimSpace(pack.SpeechCfg.Code) != "" {
		if err := l.store.UpsertSpeechCfg(ctx, tid, pack.SpeechCfg); err != nil {
			return nil, fmt.Errorf("seed: upsert speech_cfg %s: %w", pack.SpeechCfg.Code, err)
		}
		report.SpeechConfigured = true
	}

	for _, sc := range pack.Schemas {
		if err := l.store.UpsertSchema(ctx, tid, sc); err != nil {
			return nil, fmt.Errorf("seed: upsert schema %s: %w", sc.Code, err)
		}
		report.SchemasUpserted++
	}

	for _, gd := range pack.Guards {
		if err := l.store.UpsertGuard(ctx, tid, gd); err != nil {
			return nil, fmt.Errorf("seed: upsert guard %s: %w", gd.Code, err)
		}
		report.GuardsUpserted++
	}

	for _, res := range pack.Resources {
		if err := l.store.UpsertResource(ctx, tid, res); err != nil {
			return nil, fmt.Errorf("seed: upsert resource %s: %w", res.ID, err)
		}
		report.ResourcesLoaded++
	}

	for _, sch := range pack.Schedules {
		applied, err := l.store.UpsertSchedule(ctx, tid, sch)
		if err != nil {
			return nil, fmt.Errorf("seed: upsert schedule %s/%s/%s: %w", sch.ResourceID, sch.SlotDate, sch.SlotCode, err)
		}
		if applied {
			report.SchedulesApplied++
		} else {
			report.SchedulesSkipped++
		}
	}

	for _, rt := range pack.Routes {
		if err := l.store.UpsertRoute(ctx, tid, rt); err != nil {
			return nil, fmt.Errorf("seed: upsert route %s: %w", rt.Pattern, err)
		}
		report.RoutesUpserted++
	}

	return report, nil
}

func readContainedFile(absDir string, relPath string) (string, error) {
	cleaned := filepath.Clean(relPath)
	if filepath.IsAbs(cleaned) || strings.HasPrefix(cleaned, "..") {
		return "", ErrPathTraversal
	}
	target := filepath.Join(absDir, cleaned)
	relCheck, err := filepath.Rel(absDir, target)
	if err != nil || strings.HasPrefix(relCheck, "..") {
		return "", ErrPathTraversal
	}
	data, err := os.ReadFile(target)
	if err != nil {
		return "", fmt.Errorf("seed: read prompt_file %s: %w", relPath, err)
	}
	return string(data), nil
}

// --- Deterministic indentation-aware YAML subset parser for pack.yaml ---

type yamlEntry struct {
	fields map[string]string
	lists  map[string][]string
}

func newYAMLEntry() *yamlEntry {
	return &yamlEntry{
		fields: make(map[string]string),
		lists:  make(map[string][]string),
	}
}

func parsePackYAML(src string) (*Pack, error) {
	lines := strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n")
	topScalars := make(map[string]string)
	speechMap := newYAMLEntry()
	sectionLists := map[string][]*yamlEntry{
		"schemas":   {},
		"guards":    {},
		"resources": {},
		"schedules": {},
		"routes":    {},
		"groups":    {},
	}

	var currentSection string
	var currentItem *yamlEntry
	var activeSubList string

	for i := 0; i < len(lines); i++ {
		rawLine := lines[i]
		trimmed := strings.TrimSpace(stripYAMLComment(rawLine))
		if trimmed == "" {
			continue
		}
		indent := countLeadingSpaces(rawLine)

		if indent == 0 {
			activeSubList = ""
			currentItem = nil
			k, v, ok := splitKeyVal(trimmed)
			if !ok {
				return nil, fmt.Errorf("%w: line %d malformed top-level key", ErrInvalidPackDoc, i+1)
			}
			if v == "" {
				currentSection = k
				continue
			}
			currentSection = ""
			topScalars[k] = unquoteYAML(v)
			continue
		}

		if currentSection == "speech_cfg" {
			k, v, ok := splitKeyVal(trimmed)
			if !ok {
				return nil, fmt.Errorf("%w: line %d malformed speech_cfg field", ErrInvalidPackDoc, i+1)
			}
			if v == "|" {
				block, nextIdx := collectLiteralBlock(lines, i+1, indent)
				speechMap.fields[k] = block
				i = nextIdx - 1
				continue
			}
			speechMap.fields[k] = unquoteYAML(v)
			continue
		}

		if _, isListSection := sectionLists[currentSection]; isListSection {
			if strings.HasPrefix(trimmed, "- ") || trimmed == "-" {
				rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "-"))
				if activeSubList != "" && currentItem != nil && !looksLikeKeyVal(rest) {
					currentItem.lists[activeSubList] = append(currentItem.lists[activeSubList], unquoteYAML(rest))
					continue
				}
				activeSubList = ""
				item := newYAMLEntry()
				sectionLists[currentSection] = append(sectionLists[currentSection], item)
				currentItem = item
				if rest != "" {
					k, v, ok := splitKeyVal(rest)
					if !ok {
						return nil, fmt.Errorf("%w: line %d malformed list item", ErrInvalidPackDoc, i+1)
					}
					assignEntryField(item, k, v, &activeSubList)
				}
				continue
			}

			if currentItem == nil {
				return nil, fmt.Errorf("%w: line %d field outside list item in %s", ErrInvalidPackDoc, i+1, currentSection)
			}
			k, v, ok := splitKeyVal(trimmed)
			if !ok {
				return nil, fmt.Errorf("%w: line %d malformed item field in %s", ErrInvalidPackDoc, i+1, currentSection)
			}
			if v == "|" {
				block, nextIdx := collectLiteralBlock(lines, i+1, indent)
				currentItem.fields[k] = block
				activeSubList = ""
				i = nextIdx - 1
				continue
			}
			assignEntryField(currentItem, k, v, &activeSubList)
			continue
		}
	}

	p := &Pack{
		Code:    topScalars["code"],
		Name:    topScalars["name"],
		Version: topScalars["version"],
		SpeechCfg: SpeechCfg{
			Code:          speechMap.fields["code"],
			VoiceID:       speechMap.fields["voice_id"],
			SampleRateHz:  parseIntDefault(speechMap.fields["sample_rate_hz"], 8000),
			ASRChunkMS:    parseIntDefault(speechMap.fields["asr_chunk_ms"], 80),
			VADHangoverMS: parseIntDefault(speechMap.fields["vad_hangover_ms"], 320),
			BargeIn:       parseBoolDefault(speechMap.fields["barge_in"], true),
			WelcomeText:   speechMap.fields["welcome_text"],
			SystemPrompt:  speechMap.fields["system_prompt"],
			PromptFile:    speechMap.fields["prompt_file"],
		},
	}

	for _, e := range sectionLists["schemas"] {
		p.Schemas = append(p.Schemas, SchemaSpec{
			Code:                e.fields["code"],
			Title:               e.fields["title"],
			RequireRightChannel: parseBoolDefault(e.fields["require_right_channel"], true),
			SchemaJSON:          e.fields["schema_json"],
		})
	}
	for _, e := range sectionLists["guards"] {
		p.Guards = append(p.Guards, GuardSpec{
			Code:           e.fields["code"],
			Action:         e.fields["action"],
			TransferTarget: e.fields["transfer_target"],
			ReplyText:      e.fields["reply_text"],
			Keywords:       e.lists["keywords"],
		})
	}
	for _, e := range sectionLists["resources"] {
		p.Resources = append(p.Resources, ResourceSpec{
			ID:       e.fields["id"],
			Name:     e.fields["name"],
			Kind:     e.fields["kind"],
			Capacity: parseIntDefault(e.fields["capacity"], 0),
			GroupID:  e.fields["group_id"],
		})
	}
	for _, e := range sectionLists["schedules"] {
		p.Schedules = append(p.Schedules, ScheduleSpec{
			ResourceID: e.fields["resource_id"],
			SlotDate:   e.fields["slot_date"],
			SlotCode:   e.fields["slot_code"],
			Status:     e.fields["status"],
			Capacity:   parseIntDefault(e.fields["capacity"], 0),
			SourceRank: parseIntDefault(e.fields["source_rank"], 1),
		})
	}
	for _, e := range sectionLists["routes"] {
		p.Routes = append(p.Routes, RouteSpec{
			Pattern:    e.fields["pattern"],
			Direction:  e.fields["direction"],
			PresetCode: e.fields["preset_code"],
			GuardCode:  e.fields["guard_code"],
			SchemaCode: e.fields["schema_code"],
			GroupID:    e.fields["group_id"],
			KBIDs:      e.lists["kb_ids"],
		})
	}
	for _, e := range sectionLists["groups"] {
		p.Groups = append(p.Groups, GroupSpec{
			ID:          e.fields["id"],
			Role:        e.fields["role"],
			Name:        e.fields["name"],
			Description: e.fields["description"],
			BotName:     e.fields["bot_name"],
			PromptFile:  e.fields["prompt_file"],
			Scopes:      e.lists["scopes"],
		})
	}

	return p, nil
}

func assignEntryField(item *yamlEntry, key string, val string, activeSubList *string) {
	if val == "" {
		*activeSubList = key
		return
	}
	*activeSubList = ""
	if strings.HasPrefix(val, "[") && strings.HasSuffix(val, "]") {
		inner := strings.TrimSpace(val[1 : len(val)-1])
		if inner == "" {
			item.lists[key] = nil
			return
		}
		parts := strings.Split(inner, ",")
		for _, part := range parts {
			s := unquoteYAML(strings.TrimSpace(part))
			if s != "" {
				item.lists[key] = append(item.lists[key], s)
			}
		}
		return
	}
	item.fields[key] = unquoteYAML(val)
}

func collectLiteralBlock(lines []string, startIdx int, parentIndent int) (string, int) {
	var buf []string
	blockIndent := -1
	idx := startIdx
	for ; idx < len(lines); idx++ {
		line := lines[idx]
		if strings.TrimSpace(line) == "" {
			buf = append(buf, "")
			continue
		}
		ind := countLeadingSpaces(line)
		if ind <= parentIndent {
			break
		}
		if blockIndent < 0 {
			blockIndent = ind
		}
		cut := blockIndent
		if cut > len(line) {
			cut = len(line)
		}
		buf = append(buf, line[cut:])
	}
	return strings.TrimRight(strings.Join(buf, "\n"), "\n"), idx
}

func stripYAMLComment(line string) string {
	var inSingle, inDouble, escaped bool
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' && inDouble {
			escaped = true
			continue
		}
		if c == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if c == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if c == '#' && !inSingle && !inDouble {
			if i == 0 || line[i-1] == ' ' || line[i-1] == '\t' {
				return line[:i]
			}
		}
	}
	return line
}

func countLeadingSpaces(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' {
			n++
		} else {
			break
		}
	}
	return n
}

func looksLikeKeyVal(s string) bool {
	if strings.HasPrefix(s, "\"") || strings.HasPrefix(s, "'") {
		return false
	}
	colon := strings.IndexByte(s, ':')
	if colon <= 0 {
		return false
	}
	if colon == len(s)-1 || s[colon+1] == ' ' {
		return !strings.ContainsAny(s[:colon], " \t")
	}
	return false
}

func splitKeyVal(s string) (string, string, bool) {
	colon := strings.IndexByte(s, ':')
	if colon <= 0 {
		return "", "", false
	}
	key := strings.TrimSpace(s[:colon])
	val := strings.TrimSpace(s[colon+1:])
	return key, val, key != ""
}

func unquoteYAML(s string) string {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) >= 2 {
		if trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
			if unq, err := strconv.Unquote(trimmed); err == nil {
				return unq
			}
			return trimmed[1 : len(trimmed)-1]
		}
		if trimmed[0] == '\'' && trimmed[len(trimmed)-1] == '\'' {
			inner := trimmed[1 : len(trimmed)-1]
			return strings.ReplaceAll(inner, "''", "'")
		}
	}
	return trimmed
}

func parseIntDefault(s string, def int) int {
	if s == "" {
		return def
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return v
}

func parseBoolDefault(s string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true", "yes", "on":
		return true
	case "false", "no", "off":
		return false
	default:
		return def
	}
}
