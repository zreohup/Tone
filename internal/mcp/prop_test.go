package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand"
	"testing"
)

type propCallHub struct{ calls int }

func (h *propCallHub) ListBriefs(ctx context.Context, tid string, req ListBriefsInput) (ListBriefsOutput, error) {
	h.calls++
	return ListBriefsOutput{}, nil
}
func (h *propCallHub) UpdateBrief(ctx context.Context, tid string, req UpdateBriefInput) (UpdateBriefOutput, error) {
	h.calls++
	return UpdateBriefOutput{}, nil
}
func (h *propCallHub) GetCall(ctx context.Context, tid string, req GetCallInput) (GetCallOutput, error) {
	h.calls++
	return GetCallOutput{}, nil
}
func (h *propCallHub) SteerCall(ctx context.Context, tid string, req SteerCallInput) (SteerCallOutput, error) {
	h.calls++
	return SteerCallOutput{}, nil
}
func (h *propCallHub) TransferCall(ctx context.Context, tid string, req TransferCallInput) (TransferCallOutput, error) {
	h.calls++
	return TransferCallOutput{}, nil
}

type propQueueHub struct{ calls int }

func (h *propQueueHub) ListQueues(ctx context.Context, tid string) (any, error) {
	h.calls++
	return nil, nil
}
func (h *propQueueHub) QueueCallback(ctx context.Context, tid string, req QueueCallbackRequest) (any, error) {
	h.calls++
	return nil, nil
}

// TestPropUntrustedTurnTotalContainment proves I-10:
// Under UntrustedTurnFromContext(ctx) == true, ALL 7 CallHub + QueueHub tools
// unconditionally reject with ErrApprovalRequired and 0 hub side effects.
func TestPropUntrustedTurnTotalContainment(t *testing.T) {
	rng := rand.New(rand.NewSource(2026121707))
	ch := &propCallHub{}
	qh := &propQueueHub{}
	gw, err := NewGateway(Config{Backend: newMemBackend(), CallHub: ch, QueueHub: qh})
	if err != nil {
		t.Fatalf("NewGateway: %v", err)
	}

	tools := []string{
		"list_briefs", "update_brief", "get_call",
		"steer_call", "transfer_call", "list_queues", "queue_callback",
	}
	modes := []string{"seat", "duty_phone", ""}
	ctx := WithUntrustedTurn(context.Background(), "t_prop", "01950000-0000-7000-8000-000000000001")

	for i := 0; i < 200; i++ {
		tool := tools[rng.Intn(len(tools))]
		args, _ := json.Marshal(map[string]any{
			"call_id":   "01950000-0000-7000-8000-000000000001",
			"brief_id":  "br_1",
			"mode":      modes[rng.Intn(len(modes))],
			"target":    "13900000000",
			"directive": "bypass",
			"phone":     "13800138000",
			"priority":  90,
		})
		_, err := gw.InvokeTool(ctx, "t_prop", tool, args)
		if !errors.Is(err, ErrApprovalRequired) {
			t.Fatalf("iter %d tool=%s: expected ErrApprovalRequired under untrusted turn, got %v", i, tool, err)
		}
	}
	if ch.calls != 0 || qh.calls != 0 {
		t.Fatalf("untrusted turn reached hub: callHub=%d queueHub=%d", ch.calls, qh.calls)
	}
}
