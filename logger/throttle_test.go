package logger

import (
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestThrottleLetsOneLineThroughPerInterval(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	previous := GetLogger()
	SetLogger(zap.New(core))
	defer SetLogger(previous)

	start := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	clock := start
	th := NewThrottle(time.Minute)
	th.now = func() time.Time { return clock }

	th.Warn("broken", zap.String("Value", "X.X"))
	clock = start.Add(10 * time.Second)
	th.Warn("broken", zap.String("Value", "X.X"))
	clock = start.Add(59 * time.Second)
	th.Warn("broken", zap.String("Value", "X.X"))
	clock = start.Add(70 * time.Second)
	th.Warn("broken", zap.String("Value", "X.X"))
	clock = start.Add(3 * time.Minute)
	th.Warn("broken", zap.String("Value", "X.X"))

	entries := logs.All()
	if len(entries) != 3 {
		t.Fatalf("expected 3 lines, the first and one per interval after it, got %d", len(entries))
	}
	if _, ok := entries[0].ContextMap()["Suppressed"]; ok {
		t.Error("the first line should not report suppressed lines")
	}
	if got := entries[1].ContextMap()["Suppressed"]; got != int64(2) {
		t.Errorf("the second line should report the 2 lines held back before it, got %v", got)
	}
	if _, ok := entries[2].ContextMap()["Suppressed"]; ok {
		t.Error("a line that follows a quiet interval should not report suppressed lines")
	}
	if got := entries[1].ContextMap()["Value"]; got != "X.X" {
		t.Errorf("the caller's fields should be kept, got Value %v", got)
	}
}

func TestNilThrottleHoldsNothingBack(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	previous := GetLogger()
	SetLogger(zap.New(core))
	defer SetLogger(previous)

	var th *Throttle
	th.Warn("broken")
	th.Warn("broken")
	if got := len(logs.All()); got != 2 {
		t.Fatalf("a nil throttle should log every line, got %d of 2", got)
	}
}
