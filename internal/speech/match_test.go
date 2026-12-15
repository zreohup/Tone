package speech

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestAutomatonOverlappingAndSeparatorEvasion(t *testing.T) {
	rules := []Rule{
		{ID: "r1", Phrase: "投诉", Category: "complaint", Action: "warn", Priority: 10},
		{ID: "r2", Phrase: "投诉工信部", Category: "regulator", Action: "flush_transfer", Priority: 100},
		{ID: "r3", Phrase: "转人工", Category: "handover", Action: "flush_transfer", Priority: 80},
		{ID: "r4", Phrase: "Cancel Account", Category: "churn", Action: "flush_transfer", Priority: 90},
	}
	ac, err := Compile(rules)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	utterance := "如果不解决我就要 投-诉 工信部 了，马上转 人工，或者 CANCEL   account！"
	hits := ac.Scan(utterance)
	if len(hits) != 4 {
		t.Fatalf("got %d matches (%+v), want 4", len(hits), hits)
	}

	if gotSpan := utterance[hits[0].StartByte:hits[0].EndByte]; gotSpan != "投-诉 工信部" {
		t.Fatalf("hits[0] span = %q, want '投-诉 工信部'", gotSpan)
	}
	if hits[0].RuleID != "r2" || hits[1].RuleID != "r1" {
		t.Fatalf("expected overlapping r2 (higher priority) then r1 at same start offset, got %+v", hits[:2])
	}
	if gotSpan := utterance[hits[2].StartByte:hits[2].EndByte]; gotSpan != "转 人工" {
		t.Fatalf("hits[2] span = %q, want '转 人工'", gotSpan)
	}
	if gotSpan := utterance[hits[3].StartByte:hits[3].EndByte]; gotSpan != "CANCEL   account" {
		t.Fatalf("hits[3] span = %q, want 'CANCEL   account'", gotSpan)
	}

	urgent, ok := ac.MatchUrgent(utterance)
	if !ok || urgent.RuleID != "r2" || urgent.Action != "flush_transfer" {
		t.Fatalf("MatchUrgent = (%+v, %v), want r2 flush_transfer", urgent, ok)
	}
}

func TestAutomatonSub100msLatencyUnder1500Patterns(t *testing.T) {
	rules := make([]Rule, 0, 1500)
	for i := 0; i < 1499; i++ {
		rules = append(rules, Rule{
			ID:       fmt.Sprintf("rule-%04d", i),
			Phrase:   fmt.Sprintf("违规词条编号%04d禁止承诺收益", i),
			Category: "compliance",
			Action:   "flush_transfer",
			Priority: 50,
		})
	}
	rules = append(rules, Rule{
		ID:       "rule-target",
		Phrase:   "立即人工专席介入",
		Category: "critical",
		Action:   "flush_transfer",
		Priority: 100,
	})

	ac, err := Compile(rules)
	if err != nil {
		t.Fatalf("Compile 1500 rules: %v", err)
	}

	transcript := strings.Repeat("客户询问普通账单查询与网点营业时间。", 1200) + "请立即人工专席介入处理。"

	start := time.Now()
	urgent, ok := ac.MatchUrgent(transcript)
	elapsed := time.Since(start)

	if !ok || urgent.RuleID != "rule-target" {
		t.Fatalf("expected rule-target hit, got (%+v, %v)", urgent, ok)
	}
	if elapsed >= 100*time.Millisecond {
		t.Fatalf("scan latency = %v, violates <0.1s (100ms) hard SLA", elapsed)
	}
}
