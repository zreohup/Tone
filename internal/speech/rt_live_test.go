package speech

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// TestLiveRealtimeProviderSandboxes runs optional real third-party sandbox integration tests
// when operator-supplied sandbox environment variables are configured; skips cleanly otherwise.
func TestLiveRealtimeProviderSandboxes(t *testing.T) {
	cases := []struct {
		name    string
		driver  LiveDriver
		urlEnv  string
		authEnv string
		model   string
	}{
		{"moss_live", NewMOSSDriver(), "TONE_SANDBOX_MOSS_URL", "TONE_SANDBOX_MOSS_AUTH", "moss-live"},
		{"doubao_rt", NewDoubaoDriver(), "TONE_SANDBOX_DOUBAO_URL", "TONE_SANDBOX_DOUBAO_AUTH", "doubao-rt"},
		{"bailian_rt", NewBailianDriver(), "TONE_SANDBOX_BAILIAN_URL", "TONE_SANDBOX_BAILIAN_AUTH", "bailian-rt"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ep := strings.TrimSpace(os.Getenv(tc.urlEnv))
			auth := strings.TrimSpace(os.Getenv(tc.authEnv))
			if ep == "" || auth == "" {
				t.Skipf("sandbox env %s/%s not configured", tc.urlEnv, tc.authEnv)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			cfg := LiveConfig{
				CallID:         "sandbox-" + tc.name,
				DriverKind:     tc.driver.Kind(),
				EndpointURL:    ep,
				Model:          tc.model,
				EphemeralAuth:  []byte(auth),
				SystemPrompt:   []byte("Reply briefly in one sentence."),
				IdleTimeoutSec: 15,
				DeliveryLeadMS: 120,
				Tools:          DefaultVoiceTools(),
			}
			defer cfg.Clear()

			sess, err := tc.driver.Dial(ctx, cfg)
			if err != nil {
				t.Fatalf("sandbox dial %s: %v", tc.name, err)
			}
			defer sess.Close()
			if err := sess.SendPCM16k(make([]int16, 640)); err != nil {
				t.Fatalf("sandbox send pcm %s: %v", tc.name, err)
			}
		})
	}
}
