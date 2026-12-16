package speech

import (
	"testing"
	"time"
)

func TestParseCallbackTimePositiveCases(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("load Asia/Shanghai: %v", err)
	}
	// Wednesday, 2026-04-15 10:00:00 CST.
	now := time.Date(2026, 4, 15, 10, 0, 0, 0, loc)

	cases := []struct {
		name       string
		now        time.Time
		quietHours []byte
		utterances []string
		wantTime   time.Time
	}{
		{
			name:       "meeting_tomorrow_morning_10",
			now:        now,
			utterances: []string{"我现在在开会，明天上午十点再打给我"},
			wantTime:   time.Date(2026, 4, 16, 10, 0, 0, 0, loc),
		},
		{
			name:       "same_day_afternoon_330",
			now:        now,
			utterances: []string{"下午三点半回电"},
			wantTime:   time.Date(2026, 4, 15, 15, 30, 0, 0, loc),
		},
		{
			name:       "same_day_afternoon_arabic_330",
			now:        now,
			utterances: []string{"下午3点半再打吧"},
			wantTime:   time.Date(2026, 4, 15, 15, 30, 0, 0, loc),
		},
		{
			name:       "relative_half_hour",
			now:        now,
			utterances: []string{"半小时后联系我"},
			wantTime:   time.Date(2026, 4, 15, 10, 30, 0, 0, loc),
		},
		{
			name:       "relative_one_hour_arabic",
			now:        now,
			utterances: []string{"我现在在开车，1小时后打给我"},
			wantTime:   time.Date(2026, 4, 15, 11, 0, 0, 0, loc),
		},
		{
			name:       "relative_two_hours_chinese",
			now:        now,
			utterances: []string{"在忙，两小时后回拨"},
			wantTime:   time.Date(2026, 4, 15, 12, 0, 0, 0, loc),
		},
		{
			name:       "relative_thirty_minutes",
			now:        now,
			utterances: []string{"三十分钟后再打"},
			wantTime:   time.Date(2026, 4, 15, 10, 30, 0, 0, loc),
		},
		{
			name:       "same_day_evening_730",
			now:        now,
			utterances: []string{"晚上七点半方便接，到时候再打"},
			wantTime:   time.Date(2026, 4, 15, 19, 30, 0, 0, loc),
		},
		{
			name:       "today_afternoon_4",
			now:        now,
			utterances: []string{"今天下午四点回电给我"},
			wantTime:   time.Date(2026, 4, 15, 16, 0, 0, 0, loc),
		},
		{
			name:       "day_after_tomorrow_afternoon_2",
			now:        now,
			utterances: []string{"后天下午两点再打过来"},
			wantTime:   time.Date(2026, 4, 17, 14, 0, 0, 0, loc),
		},
		{
			name:       "weekday_thursday_morning",
			now:        now,
			utterances: []string{"改天打吧，周四上午联系我"},
			wantTime:   time.Date(2026, 4, 16, 9, 0, 0, 0, loc),
		},
		{
			name:       "weekday_friday_afternoon_3",
			now:        now,
			utterances: []string{"周五下午三点再打给我"},
			wantTime:   time.Date(2026, 4, 17, 15, 0, 0, 0, loc),
		},
		{
			name:       "split_across_two_utterances",
			now:        now,
			utterances: []string{"不好意思我现在在开会", "明天上午九点吧"},
			wantTime:   time.Date(2026, 4, 16, 9, 0, 0, 0, loc),
		},
		{
			name:       "meeting_duration_plus_tomorrow_time",
			now:        now,
			utterances: []string{"我开会要开半小时，明天上午十点再打给我"},
			wantTime:   time.Date(2026, 4, 16, 10, 0, 0, 0, loc),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, reason, matched := ParseCallbackTime(tc.now, loc, tc.quietHours, tc.utterances)
			if !matched {
				t.Fatalf("expected matched=true for %v", tc.utterances)
			}
			if !got.Equal(tc.wantTime) {
				t.Fatalf("remindAt = %v, want %v (reason=%q)", got, tc.wantTime, reason)
			}
			if reason == "" {
				t.Fatalf("expected non-empty reason")
			}
		})
	}
}

func TestParseCallbackTimeQuietHoursDeferral(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("load Asia/Shanghai: %v", err)
	}
	now := time.Date(2026, 4, 15, 18, 0, 0, 0, loc)

	// Default quiet window (21:00-08:30): "今晚十一点再打给我" -> 2026-04-16 08:30.
	got, _, matched := ParseCallbackTime(now, nil, nil, []string{"今晚十一点再打给我"})
	if !matched {
		t.Fatalf("expected match for late-night callback")
	}
	want := time.Date(2026, 4, 16, 8, 30, 0, 0, loc)
	if !got.Equal(want) {
		t.Fatalf("default quiet deferral = %v, want %v", got, want)
	}

	// Custom quiet window ending at non-quarter-hour (21:00-08:20) -> rounds up to 08:30.
	customQH := []byte(`[{"start":"21:00","end":"08:20"}]`)
	got2, _, matched2 := ParseCallbackTime(now, loc, customQH, []string{"今晚十一点再打给我"})
	if !matched2 {
		t.Fatalf("expected match for custom quiet window")
	}
	if !got2.Equal(want) {
		t.Fatalf("custom quiet quarter-hour deferral = %v, want %v", got2, want)
	}

	// Custom string-array quiet window with midday rest (12:00-14:00).
	middayQH := []byte(`["21:00-08:30", "12:00-14:00"]`)
	morning := time.Date(2026, 4, 15, 10, 30, 0, 0, loc)
	got3, _, matched3 := ParseCallbackTime(morning, loc, middayQH, []string{"两小时后回电"})
	if !matched3 {
		t.Fatalf("expected match for midday quiet window")
	}
	wantMidday := time.Date(2026, 4, 15, 14, 0, 0, 0, loc)
	if !got3.Equal(wantMidday) {
		t.Fatalf("midday quiet deferral = %v, want %v", got3, wantMidday)
	}
}

func TestParseCallbackTimeNegativeCases(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("load Asia/Shanghai: %v", err)
	}
	now := time.Date(2026, 4, 15, 10, 0, 0, 0, loc)

	cases := [][]string{
		{"我上周三交的材料，下周五截止"},
		{"上周三提交的申请还没审批"},
		{"明天下午三点截止报名"},
		{"我现在在开会"},
		{"好的我知道了，谢谢"},
		nil,
	}

	for _, utterances := range cases {
		if got, reason, matched := ParseCallbackTime(now, loc, nil, utterances); matched {
			t.Errorf("expected matched=false for %v, got time=%v reason=%q", utterances, got, reason)
		}
	}
}
