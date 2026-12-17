package speech

import (
	"context"
	"errors"
	"testing"
	"time"
)

func sampleTagDefs() []TagDefSpec {
	return []TagDefSpec{
		{Name: "高意向", GroupCode: "intent", Exclusive: true, Kind: "preset", Criteria: "马上办；发合同，确认签约"},
		{Name: "考虑中", GroupCode: "intent", Exclusive: true, Kind: "preset", Criteria: "考虑一下;商量一下|再看看"},
		{Name: "暂不需要", GroupCode: "intent", Exclusive: true, Kind: "preset", Criteria: "不需要、不考虑,暂时不用"},
		{Name: "要求免打扰", GroupCode: "reach", Exclusive: false, Kind: "preset", AutoOptOut: true, Criteria: "别再打；免打扰"},
		{Name: "关注发票", GroupCode: "biz", Exclusive: false, Kind: "preset", Criteria: "开发票；专票|普票"},
	}
}

func TestExtractCallTags_LLMValidationAndCandidateSanitization(t *testing.T) {
	in := TagExtractInput{
		Direction:   "outbound",
		DurationSec: 68,
		Resolution:  "completed",
		CurrentTags: []string{"考虑中"},
		Defs:        sampleTagDefs(),
		Utterances: []TagUtterance{
			{Seq: 1, Channel: 0, Text: "您好，请问您对我们的方案有兴趣吗？"},
			{Seq: 2, Channel: 1, Text: "挺好的，我是异地转入过来的，今天就可以签约，把合同发我吧"},
			{Seq: 3, Channel: 1, Text: "顺便问一下VIP大单能开专票吗"},
		},
		LLMFunc: func(_ context.Context, _, _ string) (string, error) {
			return "```json\n" + `{
				"matched": [
					{"name": "高意向", "utterance_seq": 2, "reason": "客户表示今天可以签约"},
					{"name": "考虑中", "utterance_seq": 999, "reason": "编造序号应被丢弃"},
					{"name": "高意向", "utterance_seq": 1, "reason": "左声道序号应被丢弃"},
					{"name": "不存在的预设", "utterance_seq": 2, "reason": "未定义预设应被丢弃"},
					{"name": "关注发票", "utterance_seq": 3, "reason": "询问开专票"}
				],
				"candidates": [
					{"name": "13812345678", "utterance_seq": 2, "reason": "手机号应过滤"},
					{"name": "高意向!", "utterance_seq": 2, "reason": "标点应过滤"},
					{"name": "AI机器人", "utterance_seq": 2, "reason": "AI术语应过滤"},
					{"name": "智能助理测试", "utterance_seq": 2, "reason": "智能助理术语应过滤"},
					{"name": "张先生", "utterance_seq": 2, "reason": "人名应过滤"},
					{"name": "贵", "utterance_seq": 2, "reason": "单字过短应过滤"},
					{"name": "这是一段明显超过十个字的候选标签", "utterance_seq": 2, "reason": "超长应过滤"},
					{"name": "高意向", "utterance_seq": 2, "reason": "与预设重名应过滤"},
					{"name": "虚构证据标", "utterance_seq": 88, "reason": "编造序号应过滤"},
					{"name": "异地转入", "utterance_seq": 2, "reason": "客户提及异地转入"},
					{"name": "VIP大单", "utterance_seq": 3, "reason": "客户提及VIP大单"},
					{"name": "第三个候选", "utterance_seq": 3, "reason": "超出上限2个应截断"}
				]
			}` + "\n```", nil
		},
	}

	out := ExtractCallTags(context.Background(), in)
	if !out.UsedLLM {
		t.Fatalf("expected UsedLLM=true, got false")
	}
	if len(out.Matched) != 2 {
		t.Fatalf("expected 2 valid matched tags, got %d: %+v", len(out.Matched), out.Matched)
	}
	if out.Matched[0].Name != "高意向" || out.Matched[0].UtteranceSeq != 2 || out.Matched[0].Quote == "" {
		t.Fatalf("unexpected first matched tag: %+v", out.Matched[0])
	}
	if out.Matched[1].Name != "关注发票" || out.Matched[1].UtteranceSeq != 3 {
		t.Fatalf("unexpected second matched tag: %+v", out.Matched[1])
	}

	if len(out.Candidates) != 2 {
		t.Fatalf("expected 2 sanitized candidates, got %d: %+v", len(out.Candidates), out.Candidates)
	}
	if out.Candidates[0].Name != "异地转入" || !out.Candidates[0].Candidate || out.Candidates[0].UtteranceSeq != 2 {
		t.Fatalf("unexpected first candidate: %+v", out.Candidates[0])
	}
	if out.Candidates[1].Name != "VIP大单" || !out.Candidates[1].Candidate || out.Candidates[1].UtteranceSeq != 3 {
		t.Fatalf("unexpected second candidate: %+v", out.Candidates[1])
	}
}

func TestExtractCallTags_TimeoutFallsBackDeterministically(t *testing.T) {
	if tagExtractLLMTimeout != 3*time.Second {
		t.Fatalf("expected default LLM timeout 3s, got %v", tagExtractLLMTimeout)
	}
	origTimeout := tagExtractLLMTimeout
	tagExtractLLMTimeout = 40 * time.Millisecond
	defer func() {
		tagExtractLLMTimeout = origTimeout
	}()

	in := TagExtractInput{
		Defs: sampleTagDefs(),
		Utterances: []TagUtterance{
			{Seq: 1, Channel: 0, Text: "您好，这边确认一下您的意向"},
			{Seq: 2, Channel: 1, Text: "我这边需要开发票，麻烦先发合同给我"},
		},
		LLMFunc: func(ctx context.Context, _, _ string) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		},
	}

	start := time.Now()
	out := ExtractCallTags(context.Background(), in)
	elapsed := time.Since(start)

	if out.UsedLLM {
		t.Fatalf("expected UsedLLM=false on timeout fallback")
	}
	if elapsed > time.Second {
		t.Fatalf("timeout fallback took too long: %v", elapsed)
	}
	if len(out.Matched) != 2 {
		t.Fatalf("expected 2 deterministic matches after timeout, got %d: %+v", len(out.Matched), out.Matched)
	}
	if out.Matched[0].Name != "高意向" || out.Matched[0].UtteranceSeq != 2 || out.Matched[0].Quote == "" {
		t.Fatalf("unexpected fallback match[0]: %+v", out.Matched[0])
	}
	if out.Matched[1].Name != "关注发票" || out.Matched[1].UtteranceSeq != 2 {
		t.Fatalf("unexpected fallback match[1]: %+v", out.Matched[1])
	}
}

func TestExtractCallTags_InvalidJSONOrErrorFallback(t *testing.T) {
	cases := []struct {
		name string
		fn   func(ctx context.Context, sys, usr string) (string, error)
	}{
		{
			name: "invalid_json",
			fn: func(_ context.Context, _, _ string) (string, error) {
				return "not-json-at-all", nil
			},
		},
		{
			name: "llm_error",
			fn: func(_ context.Context, _, _ string) (string, error) {
				return "", errors.New("upstream unavailable")
			},
		},
		{
			name: "nil_llm",
			fn:   nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := ExtractCallTags(context.Background(), TagExtractInput{
				Defs: sampleTagDefs(),
				Utterances: []TagUtterance{
					{Seq: 4, Channel: 1, Text: "我先考虑一下，过两天再跟家里商量一下"},
				},
				LLMFunc: tc.fn,
			})
			if out.UsedLLM {
				t.Fatalf("expected UsedLLM=false for %s", tc.name)
			}
			if len(out.Matched) != 1 || out.Matched[0].Name != "考虑中" || out.Matched[0].UtteranceSeq != 4 {
				t.Fatalf("expected 考虑中 matched on seq 4, got %+v", out.Matched)
			}
		})
	}
}

func TestExtractCallTags_NegationPrefixExemption(t *testing.T) {
	defs := sampleTagDefs()

	t.Run("double_negation_not_unneeded", func(t *testing.T) {
		out := ExtractCallTags(context.Background(), TagExtractInput{
			Defs: defs,
			Utterances: []TagUtterance{
				{Seq: 5, Channel: 1, Text: "我不是不需要，只是想再看看方案"},
				{Seq: 6, Channel: 1, Text: "并非不考虑，你们明天再联系我"},
			},
		})
		for _, m := range out.Matched {
			if m.Name == "暂不需要" {
				t.Fatalf("double negation must not trigger 暂不需要: %+v", out.Matched)
			}
		}
		foundConsider := false
		for _, m := range out.Matched {
			if m.Name == "考虑中" && m.UtteranceSeq == 5 {
				foundConsider = true
			}
		}
		if !foundConsider {
			t.Fatalf("expected 考虑中 on seq 5, got %+v", out.Matched)
		}
	})

	t.Run("negated_positive_cue_does_not_match_high_intent", func(t *testing.T) {
		out := ExtractCallTags(context.Background(), TagExtractInput{
			Defs: defs,
			Utterances: []TagUtterance{
				{Seq: 7, Channel: 1, Text: "我不太感兴趣，暂时不用了"},
			},
		})
		for _, m := range out.Matched {
			if m.Name == "高意向" {
				t.Fatalf("negated positive cue must not trigger 高意向: %+v", out.Matched)
			}
		}
		foundReject := false
		for _, m := range out.Matched {
			if m.Name == "暂不需要" && m.UtteranceSeq == 7 {
				foundReject = true
			}
		}
		if !foundReject {
			t.Fatalf("expected 暂不需要 on seq 7, got %+v", out.Matched)
		}
	})

	t.Run("left_channel_only_returns_empty", func(t *testing.T) {
		called := false
		out := ExtractCallTags(context.Background(), TagExtractInput{
			Defs: defs,
			Utterances: []TagUtterance{
				{Seq: 1, Channel: 0, Text: "请问您是不是不需要，或者要马上办？"},
			},
			LLMFunc: func(_ context.Context, _, _ string) (string, error) {
				called = true
				return `{"matched":[],"candidates":[]}`, nil
			},
		})
		if called {
			t.Fatalf("LLMFunc must not be called when there are no right-channel utterances")
		}
		if len(out.Matched) != 0 || len(out.Candidates) != 0 || out.UsedLLM {
			t.Fatalf("expected empty output, got %+v", out)
		}
	})
}

func TestExtractSignalTags_AllBranches(t *testing.T) {
	cases := []struct {
		name string
		in   SignalTagInput
		want []string
	}{
		{
			name: "first_unanswered",
			in:   SignalTagInput{Answered: false, AttemptNo: 1, RetriesExhausted: false},
			want: []string{"未接通"},
		},
		{
			name: "consecutive_unanswered",
			in:   SignalTagInput{Answered: false, AttemptNo: 2, RetriesExhausted: false},
			want: []string{"连续未接"},
		},
		{
			name: "retries_exhausted",
			in:   SignalTagInput{Answered: false, AttemptNo: 3, RetriesExhausted: true},
			want: []string{"重拨耗尽"},
		},
		{
			name: "answered_quick_hangup",
			in:   SignalTagInput{Answered: true, DurationSec: 3, CustomerUtterances: 0},
			want: []string{"接通秒挂"},
		},
		{
			name: "answered_short_with_speech",
			in:   SignalTagInput{Answered: true, DurationSec: 3, CustomerUtterances: 1},
			want: []string{"已接通"},
		},
		{
			name: "answered_4s_no_speech",
			in:   SignalTagInput{Answered: true, DurationSec: 4, CustomerUtterances: 0},
			want: []string{"已接通"},
		},
		{
			name: "answered_with_opt_out",
			in:   SignalTagInput{Answered: true, DurationSec: 25, CustomerUtterances: 3, OptOutSpoken: true},
			want: []string{"已接通", "要求免打扰"},
		},
		{
			name: "unanswered_with_opt_out",
			in:   SignalTagInput{Answered: false, AttemptNo: 1, OptOutSpoken: true},
			want: []string{"未接通", "要求免打扰"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ExtractSignalTags(tc.in)
			if len(got) != len(tc.want) {
				t.Fatalf("got %d tags (%+v), want %v", len(got), got, tc.want)
			}
			for i, w := range tc.want {
				if got[i].Name != w {
					t.Fatalf("tag[%d]=%q, want %q", i, got[i].Name, w)
				}
				if got[i].Candidate {
					t.Fatalf("signal tag %q must not be marked Candidate", got[i].Name)
				}
				if got[i].Reason == "" {
					t.Fatalf("signal tag %q must carry a non-empty Reason", got[i].Name)
				}
			}
		})
	}
}
