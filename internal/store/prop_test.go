package store

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"testing"
)

func TestPropNormalizeSchemaSpecIdempotent(t *testing.T) {
	rng := rand.New(rand.NewSource(2026121621))
	types := []string{"text", "number", "phone", "date", "enum", "boolean"}

	for i := 0; i < 200; i++ {
		nFields := 1 + rng.Intn(8)
		fields := make([]map[string]any, 0, nFields)
		for f := 0; f < nFields; f++ {
			fields = append(fields, map[string]any{
				"key":           fmt.Sprintf("f_%d_%d", i, f),
				"label":         fmt.Sprintf("字段%d", f),
				"data_type":     types[rng.Intn(len(types))],
				"required":      rng.Intn(2) == 1,
				"need_evidence": rng.Intn(2) == 1,
			})
		}

		// Test both top-level array form and {"fields":[...]} object form.
		var raw []byte
		var err error
		if i%2 == 0 {
			raw, err = json.Marshal(fields)
		} else {
			raw, err = json.Marshal(map[string]any{"fields": fields})
		}
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}

		norm1, parsed1 := NormalizeSchemaSpec(raw)
		norm2, parsed2 := NormalizeSchemaSpec(norm1)
		if !bytes.Equal(norm1, norm2) {
			t.Fatalf("iter %d: NormalizeSchemaSpec not idempotent:\n1=%s\n2=%s", i, norm1, norm2)
		}
		if len(parsed1) != nFields || len(parsed2) != nFields {
			t.Fatalf("iter %d: field count lost: got %d/%d want %d", i, len(parsed1), len(parsed2), nFields)
		}
	}

	// Edge cases must also be idempotent and never panic.
	edgeInputs := []json.RawMessage{
		nil,
		json.RawMessage(``),
		json.RawMessage(`null`),
		json.RawMessage(`[]`),
		json.RawMessage(`{}`),
		json.RawMessage(`["姓名","电话","意向"]`),
		json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"}}}`),
	}
	for idx, raw := range edgeInputs {
		n1, _ := NormalizeSchemaSpec(raw)
		n2, _ := NormalizeSchemaSpec(n1)
		if !bytes.Equal(n1, n2) {
			t.Fatalf("edge %d: not idempotent: %s vs %s", idx, n1, n2)
		}
	}
}
