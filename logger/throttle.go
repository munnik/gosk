package logger

import (
	"sync"
	"time"

	"go.uber.org/zap"
)

// Throttle lets a warning that repeats with every message through at most
// once per interval, and says on the line it does let through how many it
// held back since the previous one. A mapper that is fed the same broken
// reading every second or two - a disconnected sensor that keeps reporting
// "X.X", say - would otherwise write that reading, and the whole expression
// environment with it, to the journal a few thousand times an hour, and a
// node's journal travels to the hub over a metered link.
//
// A nil *Throttle is valid and holds nothing back, so a caller does not have
// to care whether one was ever made for it.
type Throttle struct {
	mu         sync.Mutex
	interval   time.Duration
	last       time.Time
	suppressed int
	now        func() time.Time
}

// NewThrottle makes a Throttle that lets one line through per interval.
func NewThrottle(interval time.Duration) *Throttle {
	return &Throttle{interval: interval, now: time.Now}
}

// Warn logs msg with fields on the application logger unless the previous
// line went out less than the interval ago. When a line does go out after
// others were held back, it carries a Suppressed field with their count.
func (t *Throttle) Warn(msg string, fields ...zap.Field) {
	if t == nil {
		GetLogger().Warn(msg, fields...)
		return
	}

	t.mu.Lock()
	now := t.now()
	if !t.last.IsZero() && now.Sub(t.last) < t.interval {
		t.suppressed++
		t.mu.Unlock()
		return
	}
	suppressed := t.suppressed
	t.suppressed = 0
	t.last = now
	t.mu.Unlock()

	if suppressed > 0 {
		fields = append(fields, zap.Int("Suppressed", suppressed))
	}
	GetLogger().Warn(msg, fields...)
}
