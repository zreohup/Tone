package speech

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tone/internal/llm"
	"tone/internal/outbox"
)

const (
	ToolRunTask         = "run_task"
	ToolTaskStatus      = "task_status"
	defaultSoothingWait = 2500 * time.Millisecond
	defaultFastDeadline = 30 * time.Second
	defaultBgDeadline   = 90 * time.Second
	defaultMaxDefer     = 8 * time.Second
	defaultSpeakPoll    = 250 * time.Millisecond
	defaultSpeakQuiet   = 400 * time.Millisecond
	maxStatusSnapshot   = 1200
)

// DefaultVoiceTools returns the ONLY 2 non-blocking tools exposed to the realtime voice model.
func DefaultVoiceTools() []LiveToolDef {
	return []LiveToolDef{
		{
			Name:        ToolRunTask,
			Description: "Dispatch an asynchronous lookup or background task without blocking live speech.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"objective": map[string]any{"type": "string"},
					"tool_hint": map[string]any{"type": "string"},
					"args":      map[string]any{"type": "object"},
					"urgent":    map[string]any{"type": "boolean"},
				},
				"required": []string{"objective"},
			},
		},
		{
			Name:        ToolTaskStatus,
			Description: "Return a concise status snapshot of active or completed background tasks.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task_id": map[string]any{"type": "string"},
				},
			},
		},
	}
}

// RunTaskArgs is the JSON schema accepted by run_task.
type RunTaskArgs struct {
	Objective string         `json:"objective"`
	ToolHint  string         `json:"tool_hint,omitempty"`
	Args      map[string]any `json:"args,omitempty"`
	Urgent    bool           `json:"urgent,omitempty"`
}

// TaskRecord tracks an inflight or completed async task for a call.
type TaskRecord struct {
	ID         string    `json:"task_id"`
	Objective  string    `json:"objective"`
	ToolHint   string    `json:"tool_hint,omitempty"`
	Status     string    `json:"status"` // "running", "done", "failed", "canceled"
	Result     string    `json:"result,omitempty"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at,omitempty"`
}

// TaskRelayConfig configures non-blocking dual-brain task execution for a live voice call.
type TaskRelayConfig struct {
	TenantID       string
	CallID         string
	Session        LiveSession
	IsSpeaking     func() bool
	FastMCPExec    func(ctx context.Context, tenantID, callID, toolHint string, args map[string]any) (string, error)
	BackgroundExec func(ctx context.Context, tenantID, callID, taskID, wrappedObjective string) (string, error)
	OnStateChange  func(running bool)
	OnTaskEvent    func(taskID, status string)
	SoothingText   string
	SoothingDelay  time.Duration
	FastDeadline   time.Duration
	BgDeadline     time.Duration
	SpeakPoll      time.Duration
	SpeakQuiet     time.Duration
	MaxDefer       time.Duration
}

// TaskRelay executes fast MCP lookups and background ds-bot tasks asynchronously without blocking
// the realtime voice stream, handling coalescing, soothing speech, speech-aware injection, and cleanup.
type TaskRelay struct {
	cfg      TaskRelayConfig
	ctx      context.Context
	cancel   context.CancelFunc
	seq      atomic.Uint64
	sessMu   sync.RWMutex
	session  LiveSession
	mu       sync.Mutex
	tasks    map[string]*TaskRecord
	inflight map[string]string // normalized(callID|objective) -> taskID
	wg       sync.WaitGroup
}

// NewTaskRelay constructs a per-call TaskRelay bound to parentCtx.
func NewTaskRelay(parentCtx context.Context, cfg TaskRelayConfig) *TaskRelay {
	if cfg.SoothingText == "" {
		cfg.SoothingText = "正在为您查询，请稍等片刻。"
	}
	if cfg.SoothingDelay <= 0 {
		cfg.SoothingDelay = defaultSoothingWait
	}
	if cfg.FastDeadline <= 0 {
		cfg.FastDeadline = defaultFastDeadline
	}
	if cfg.BgDeadline <= 0 {
		cfg.BgDeadline = defaultBgDeadline
	}
	if cfg.SpeakPoll <= 0 {
		cfg.SpeakPoll = defaultSpeakPoll
	}
	if cfg.SpeakQuiet <= 0 {
		cfg.SpeakQuiet = defaultSpeakQuiet
	}
	if cfg.MaxDefer <= 0 {
		cfg.MaxDefer = defaultMaxDefer
	}
	ctx, cancel := context.WithCancel(parentCtx)
	return &TaskRelay{
		cfg:      cfg,
		ctx:      ctx,
		cancel:   cancel,
		session:  cfg.Session,
		tasks:    make(map[string]*TaskRecord),
		inflight: make(map[string]string),
	}
}

// SetSession rebinds TaskRelay to a new LiveSession during mid-call failover or 55m Session Handoff.
func (tr *TaskRelay) SetSession(sess LiveSession) {
	if tr == nil {
		return
	}
	tr.sessMu.Lock()
	tr.session = sess
	tr.sessMu.Unlock()
}

func (tr *TaskRelay) currentSession() LiveSession {
	tr.sessMu.RLock()
	s := tr.session
	tr.sessMu.RUnlock()
	return s
}

// HandleToolCall dispatches run_task or task_status immediately and returns the non-blocking tool response JSON.
func (tr *TaskRelay) HandleToolCall(toolCallID, toolName string, rawArgs json.RawMessage) string {
	switch strings.TrimSpace(toolName) {
	case ToolRunTask:
		var args RunTaskArgs
		if err := json.Unmarshal(rawArgs, &args); err != nil || strings.TrimSpace(args.Objective) == "" {
			return `{"status":"rejected","error":"objective required"}`
		}
		taskID, coalesced := tr.startTask(toolCallID, args)
		out, _ := json.Marshal(map[string]any{
			"task_id":   taskID,
			"status":    "accepted",
			"coalesced": coalesced,
		})
		return string(out)

	case ToolTaskStatus:
		var req struct {
			TaskID string `json:"task_id"`
		}
		_ = json.Unmarshal(rawArgs, &req)
		return tr.snapshotJSON(strings.TrimSpace(req.TaskID))

	default:
		return `{"status":"unsupported_tool"}`
	}
}

func (tr *TaskRelay) startTask(toolCallID string, args RunTaskArgs) (string, bool) {
	normKey := strings.ToLower(strings.TrimSpace(tr.cfg.CallID + "|" + args.Objective))
	tr.mu.Lock()
	if existingID, ok := tr.inflight[normKey]; ok {
		tr.mu.Unlock()
		return existingID, true
	}
	taskID := fmt.Sprintf("tsk_%d", tr.seq.Add(1))
	rec := &TaskRecord{
		ID:        taskID,
		Objective: strings.TrimSpace(args.Objective),
		ToolHint:  strings.TrimSpace(args.ToolHint),
		Status:    "running",
		StartedAt: time.Now().UTC(),
	}
	tr.tasks[taskID] = rec
	tr.inflight[normKey] = taskID
	tr.mu.Unlock()

	if tr.cfg.OnStateChange != nil {
		tr.cfg.OnStateChange(true)
	}
	if tr.cfg.OnTaskEvent != nil {
		tr.cfg.OnTaskEvent(taskID, "running")
	}

	tr.wg.Add(1)
	go tr.runAsync(toolCallID, normKey, rec, args)
	return taskID, false
}

func isFastMCPHint(hint string) bool {
	switch strings.TrimSpace(hint) {
	case "bind_route", "put_schema", "put_guard", "find_entry", "get_schedule",
		"put_schedule", "save_record", "send_sms", "push_alert", "queue_calls":
		return true
	default:
		return false
	}
}

func (tr *TaskRelay) runAsync(toolCallID, normKey string, rec *TaskRecord, args RunTaskArgs) {
	defer tr.wg.Done()

	deadline := tr.cfg.BgDeadline
	useFast := isFastMCPHint(args.ToolHint) && tr.cfg.FastMCPExec != nil
	if useFast {
		deadline = tr.cfg.FastDeadline
	}
	taskCtx, cancel := context.WithTimeout(tr.ctx, deadline)
	defer cancel()

	// Fire a single soothing utterance if execution exceeds SoothingDelay (default 2500ms).
	soothTimer := time.NewTimer(tr.cfg.SoothingDelay)
	defer soothTimer.Stop()
	soothDone := make(chan struct{})
	go func() {
		select {
		case <-soothDone:
			return
		case <-taskCtx.Done():
			return
		case <-soothTimer.C:
			if sess := tr.currentSession(); sess != nil {
				_ = sess.SpeakSoothing(tr.cfg.SoothingText)
			}
		}
	}()

	var (
		res string
		err error
	)
	if useFast {
		res, err = tr.cfg.FastMCPExec(taskCtx, tr.cfg.TenantID, tr.cfg.CallID, args.ToolHint, args.Args)
	} else if tr.cfg.BackgroundExec != nil {
		wrapped, _, wErr := outbox.WrapUntrustedTranscript(args.Objective)
		if wErr != nil {
			err = wErr
		} else {
			res, err = tr.cfg.BackgroundExec(taskCtx, tr.cfg.TenantID, tr.cfg.CallID, rec.ID, wrapped)
		}
	} else {
		err = fmt.Errorf("speech: no task executor configured for %q", args.ToolHint)
	}
	close(soothDone)

	scrubbed := llm.ScrubText(strings.TrimSpace(res))
	tr.mu.Lock()
	delete(tr.inflight, normKey)
	rec.FinishedAt = time.Now().UTC()
	if err != nil {
		if tr.ctx.Err() != nil {
			rec.Status = "canceled"
		} else {
			rec.Status = "failed"
			rec.Result = err.Error()
		}
	} else {
		rec.Status = "done"
		rec.Result = scrubbed
	}
	finalStatus := rec.Status
	stillRunning := len(tr.inflight) > 0
	tr.mu.Unlock()

	if tr.cfg.OnTaskEvent != nil {
		tr.cfg.OnTaskEvent(rec.ID, finalStatus)
	}
	if tr.cfg.OnStateChange != nil && !stillRunning {
		tr.cfg.OnStateChange(false)
	}
	if tr.ctx.Err() != nil || err != nil || scrubbed == "" {
		return
	}

	// Speech-aware proactive injection: wait until AI is quiet (400ms debounce, max 8s defer).
	if tr.waitQuietForInjection() {
		if sess := tr.currentSession(); sess != nil {
			_ = sess.InjectToolResult(toolCallID, scrubbed, true)
		}
	}
}

func (tr *TaskRelay) waitQuietForInjection() bool {
	if tr.cfg.IsSpeaking == nil {
		return tr.ctx.Err() == nil
	}
	deferTimer := time.NewTimer(tr.cfg.MaxDefer)
	defer deferTimer.Stop()
	poll := time.NewTicker(tr.cfg.SpeakPoll)
	defer poll.Stop()

	quietSince := time.Time{}
	for {
		if tr.ctx.Err() != nil {
			return false
		}
		if !tr.cfg.IsSpeaking() {
			if quietSince.IsZero() {
				quietSince = time.Now()
			}
			if time.Since(quietSince) >= tr.cfg.SpeakQuiet {
				return true
			}
		} else {
			quietSince = time.Time{}
		}
		select {
		case <-tr.ctx.Done():
			return false
		case <-deferTimer.C:
			return tr.ctx.Err() == nil
		case <-poll.C:
		}
	}
}

func (tr *TaskRelay) snapshotJSON(taskID string) string {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if taskID != "" {
		if rec, ok := tr.tasks[taskID]; ok {
			b, _ := json.Marshal(rec)
			if len(b) > maxStatusSnapshot {
				return string(b[:maxStatusSnapshot])
			}
			return string(b)
		}
		return `{"status":"not_found"}`
	}
	list := make([]*TaskRecord, 0, len(tr.tasks))
	for _, r := range tr.tasks {
		list = append(list, r)
	}
	b, _ := json.Marshal(map[string]any{"tasks": list})
	if len(b) > maxStatusSnapshot {
		return string(b[:maxStatusSnapshot])
	}
	return string(b)
}

// CancelAll cancels all running tasks for this call and waits for clean goroutine teardown.
func (tr *TaskRelay) CancelAll() {
	if tr == nil {
		return
	}
	tr.cancel()
	tr.wg.Wait()
}
