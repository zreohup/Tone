package seed

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

type memSeedStore struct {
	mu        sync.Mutex
	speech    map[string]SpeechCfg
	schemas   map[string]SchemaSpec
	guards    map[string]GuardSpec
	resources map[string]ResourceSpec
	schedules map[string]ScheduleSpec
	routes    map[string]RouteSpec
	groups    map[string]GroupSpec
}

func newMemSeedStore() *memSeedStore {
	return &memSeedStore{
		speech:    make(map[string]SpeechCfg),
		schemas:   make(map[string]SchemaSpec),
		guards:    make(map[string]GuardSpec),
		resources: make(map[string]ResourceSpec),
		schedules: make(map[string]ScheduleSpec),
		routes:    make(map[string]RouteSpec),
		groups:    make(map[string]GroupSpec),
	}
}

func (s *memSeedStore) UpsertSpeechCfg(_ context.Context, tenantID string, cfg SpeechCfg) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.speech[tenantID+"|"+cfg.Code] = cfg
	return nil
}

func (s *memSeedStore) UpsertSchema(_ context.Context, tenantID string, spec SchemaSpec) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.schemas[tenantID+"|"+spec.Code] = spec
	return nil
}

func (s *memSeedStore) UpsertGuard(_ context.Context, tenantID string, spec GuardSpec) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.guards[tenantID+"|"+spec.Code] = spec
	return nil
}

func (s *memSeedStore) UpsertResource(_ context.Context, tenantID string, spec ResourceSpec) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resources[tenantID+"|"+spec.ID] = spec
	return nil
}

func (s *memSeedStore) UpsertSchedule(_ context.Context, tenantID string, spec ScheduleSpec) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := tenantID + "|" + spec.ResourceID + "|" + spec.SlotDate + "|" + spec.SlotCode
	existing, exists := s.schedules[key]
	if exists && existing.SourceRank > spec.SourceRank {
		return false, nil
	}
	s.schedules[key] = spec
	return true, nil
}

func (s *memSeedStore) UpsertRoute(_ context.Context, tenantID string, spec RouteSpec) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.routes[tenantID+"|"+spec.Pattern] = spec
	return nil
}

func (s *memSeedStore) UpsertGroup(_ context.Context, tenantID string, spec GroupSpec) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.groups[tenantID+"|"+spec.ID] = spec
	return nil
}

func TestLoadDefaultPackAndIdempotency(t *testing.T) {
	st := newMemSeedStore()
	loader, err := NewLoader(st)
	if err != nil {
		t.Fatalf("NewLoader: %v", err)
	}

	ctx := context.Background()
	defaultDir := filepath.Join("..", "..", "packs", "default")
	rep1, err := loader.LoadDir(ctx, "local", defaultDir)
	if err != nil {
		t.Fatalf("first LoadDir(default): %v", err)
	}
	if !rep1.SpeechConfigured || rep1.SchemasUpserted == 0 || rep1.GuardsUpserted == 0 ||
		rep1.ResourcesLoaded == 0 || rep1.SchedulesApplied == 0 || rep1.RoutesUpserted == 0 || rep1.GroupsUpserted == 0 {
		t.Fatalf("incomplete default pack load report: %+v", rep1)
	}

	// Simulate an operator closing one schedule slot with source_rank=3 at runtime.
	for k, v := range st.schedules {
		v.Status = "CLOSED"
		v.SourceRank = 3
		st.schedules[k] = v
		break
	}

	// Second LoadDir must be idempotent: zero duplicates and rank=3 schedule override preserved!
	rep2, err := loader.LoadDir(ctx, "local", defaultDir)
	if err != nil {
		t.Fatalf("second LoadDir(default): %v", err)
	}
	if rep2.Digest != rep1.Digest {
		t.Fatalf("digest changed across idempotent loads: %s vs %s", rep1.Digest, rep2.Digest)
	}
	if rep2.SchedulesSkipped != 1 {
		t.Fatalf("expected 1 rank-3 schedule to be preserved/skipped on reload, got %+v", rep2)
	}
	if len(st.schemas) != rep1.SchemasUpserted || len(st.routes) != rep1.RoutesUpserted || len(st.groups) != rep1.GroupsUpserted {
		t.Fatalf("entity count grew on idempotent reload: schemas=%d routes=%d groups=%d", len(st.schemas), len(st.routes), len(st.groups))
	}

	diagGrp, ok := st.groups["local|grp_sys_diag"]
	if !ok {
		t.Fatalf("expected grp_sys_diag to be loaded from packs/default/pack.yaml, got %+v", st.groups)
	}
	if diagGrp.Role != "sys_diag" {
		t.Fatalf("grp_sys_diag.Role = %q, want sys_diag", diagGrp.Role)
	}
	if diagGrp.Name != "系统自检与故障运维群" || diagGrp.BotName != "系统运维专员" {
		t.Fatalf("unexpected grp_sys_diag metadata: %+v", diagGrp)
	}
	if diagGrp.PromptContent == "" {
		t.Fatalf("expected non-empty PromptContent loaded from packs/default/diag_bot.md")
	}
}

func TestReadPackPromptFilesAndTraversalGuard(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "followup.md"), []byte("# Follow-up SOP\nConfirm service satisfaction."), 0o600); err != nil {
		t.Fatalf("write followup.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "alert.md"), []byte("# Escalation SOP\nDispatch supervisor callback within 5 minutes."), 0o600); err != nil {
		t.Fatalf("write alert.md: %v", err)
	}

	packYAML := `code: dispatch_ops
name: Field Dispatch Pack
version: 3.0.0

speech_cfg:
  code: dispatch_voice
  voice_id: standard_01
  sample_rate_hz: 8000
  asr_chunk_ms: 80
  vad_hangover_ms: 320
  barge_in: true
  welcome_text: "Hello from field dispatch."
  prompt_file: followup.md

schemas:
  - code: visit_feedback
    title: "Service Feedback"
    require_right_channel: true
    schema_json: '{"type":"object","required":["resolved"],"properties":{"resolved":{"type":"boolean"}}}'

guards:
  - code: urgent_guard
    action: flush_transfer
    transfer_target: "sofia/internal/9000@127.0.0.1"
    keywords:
      - "转人工"
      - "紧急故障"

resources:
  - id: crew_a
    name: "Crew Alpha"
    kind: crew
    capacity: 8
    group_id: grp_alert

schedules:
  - resource_id: crew_a
    slot_date: "2026-12-15"
    slot_code: AM
    status: OPEN
    capacity: 8
    source_rank: 1

routes:
  - pattern: "^7001$"
    direction: outbound
    preset_code: dispatch_voice
    guard_code: urgent_guard
    schema_code: visit_feedback
    group_id: grp_alert
    kb_ids:
      - kb_dispatch

groups:
  - id: grp_alert
    name: "Dispatch Escalation Room"
    bot_name: "Escalation Coordinator"
    prompt_file: alert.md
    scopes:
      - "events:write"
      - "groups:write"
`
	if err := os.WriteFile(filepath.Join(dir, "pack.yaml"), []byte(packYAML), 0o600); err != nil {
		t.Fatalf("write pack.yaml: %v", err)
	}

	pack, err := ReadPack(dir)
	if err != nil {
		t.Fatalf("ReadPack: %v", err)
	}
	if pack.SpeechCfg.SystemPrompt != "# Follow-up SOP\nConfirm service satisfaction." {
		t.Fatalf("unexpected speech prompt: %q", pack.SpeechCfg.SystemPrompt)
	}
	if len(pack.Groups) != 1 || pack.Groups[0].PromptContent != "# Escalation SOP\nDispatch supervisor callback within 5 minutes." {
		t.Fatalf("unexpected group prompt: %+v", pack.Groups)
	}

	// Verify directory traversal protection on prompt_file.
	badDir := t.TempDir()
	badYAML := `code: bad_pack
name: Bad Pack
version: 1.0.0
speech_cfg:
  code: v1
  prompt_file: ../outside.md
`
	if err := os.WriteFile(filepath.Join(badDir, "pack.yaml"), []byte(badYAML), 0o600); err != nil {
		t.Fatalf("write bad pack.yaml: %v", err)
	}
	if _, err := ReadPack(badDir); !errors.Is(err, ErrPathTraversal) {
		t.Fatalf("expected ErrPathTraversal, got %v", err)
	}
}
