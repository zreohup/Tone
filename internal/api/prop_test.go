package api

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"
)

func TestPropFlexTagsNormalization(t *testing.T) {
	rng := rand.New(rand.NewSource(2026121631))
	alphabet := []string{"VIP", "重点客户", "政务", "高意向", "回访", "企业"}

	for i := 0; i < 200; i++ {
		n := rng.Intn(6)
		items := make([]string, 0, n)
		for j := 0; j < n; j++ {
			items = append(items, alphabet[rng.Intn(len(alphabet))])
		}

		// JSON string with mixed EN/ZH commas & whitespace.
		sep := ","
		if i%2 == 1 {
			sep = " ， "
		}
		strJSON, err := json.Marshal(" " + strings.Join(items, sep) + " ")
		if err != nil {
			t.Fatalf("marshal str: %v", err)
		}
		var ftStr flexTags
		if err := json.Unmarshal(strJSON, &ftStr); err != nil {
			t.Fatalf("iter %d: unmarshal string tags: %v", i, err)
		}

		// JSON string array must yield identical normalized output.
		arrJSON, err := json.Marshal(items)
		if err != nil {
			t.Fatalf("marshal arr: %v", err)
		}
		var ftArr flexTags
		if err := json.Unmarshal(arrJSON, &ftArr); err != nil {
			t.Fatalf("iter %d: unmarshal array tags: %v", i, err)
		}
		if ftStr.value != ftArr.value {
			t.Fatalf("iter %d: string vs array normalization diverged: %q vs %q", i, ftStr.value, ftArr.value)
		}
		// Idempotency: re-normalizing normalized string is a no-op.
		if again := normalizeTagsString(ftStr.value); again != ftStr.value {
			t.Fatalf("iter %d: normalizeTagsString not idempotent: %q vs %q", i, again, ftStr.value)
		}
	}

	// Counterexample #4 regression: array elements containing embedded commas & duplicates
	// normalize identically whether passed as []string or comma-separated string.
	var fromArr, fromStr flexTags
	if err := json.Unmarshal([]byte(`["a,b","c","a","b，c"]`), &fromArr); err != nil {
		t.Fatalf("unmarshal embedded comma array: %v", err)
	}
	if err := json.Unmarshal([]byte(`"a, b, c, a"`), &fromStr); err != nil {
		t.Fatalf("unmarshal dedup string: %v", err)
	}
	if fromArr.value != "a,b,c" || fromStr.value != "a,b,c" {
		t.Fatalf("expected canonical dedup 'a,b,c', got arr=%q str=%q", fromArr.value, fromStr.value)
	}
}

func TestPropLicenseFlexTimestampEquivalence(t *testing.T) {
	rng := rand.New(rand.NewSource(2026121632))
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Unix()

	for i := 0; i < 100; i++ {
		ts := base + int64(rng.Intn(365*86400*5))
		rfc := time.Unix(ts, 0).UTC().Format(time.RFC3339)

		var fromInt, fromStr flexUnixTime
		if err := json.Unmarshal([]byte(fmt.Sprintf("%d", ts)), &fromInt); err != nil {
			t.Fatalf("iter %d: unmarshal int64: %v", i, err)
		}
		if err := json.Unmarshal([]byte(fmt.Sprintf("%q", rfc)), &fromStr); err != nil {
			t.Fatalf("iter %d: unmarshal rfc3339: %v", i, err)
		}
		if fromInt != fromStr || int64(fromInt) != ts {
			t.Fatalf("iter %d: timestamp mismatch int=%d str=%d want=%d", i, fromInt, fromStr, ts)
		}
	}
}
