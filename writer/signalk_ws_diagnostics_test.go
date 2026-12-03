package writer

import (
	"strings"
	"testing"
	"time"

	"github.com/munnik/gosk/message"
)

// A Signal K delta has no field for the diagnostics gosk carries on its
// values (see message/diagnostics.go); deltas copies a value's path and
// value and nothing else.
func TestSignalKDeltaLeavesOutDiagnostics(t *testing.T) {
	values := []message.SingleValueMapped{{
		Context:     "c",
		Origin:      "c",
		Source:      *message.NewSource().WithLabel("l"),
		Timestamp:   time.Now(),
		Path:        "a.b",
		Value:       1.0,
		Diagnostics: map[string]any{message.DiagnosticRejected: "all zeros"},
	}}
	payloads := deltas(values)
	if len(payloads) != 1 {
		t.Fatalf("expected one delta, got %d", len(payloads))
	}
	if strings.Contains(string(payloads[0]), "diagnostics") || strings.Contains(string(payloads[0]), "all zeros") {
		t.Fatalf("a Signal K delta carries diagnostics: %s", payloads[0])
	}
	if !strings.Contains(string(payloads[0]), `"path":"a.b"`) || !strings.Contains(string(payloads[0]), `"value":1`) {
		t.Fatalf("the value is missing: %s", payloads[0])
	}
}
