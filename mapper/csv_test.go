package mapper_test

import (
	"testing"

	"github.com/munnik/gosk/config"
	"github.com/munnik/gosk/logger"
	"github.com/munnik/gosk/mapper"
	"github.com/munnik/gosk/message"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// The csv mapper used to leave a field that did not parse at 0 and run the
// expression anyway. Prinsengracht's Sygo unit sends "B115, 77.2", with a
// space after the comma, and heightToVolume(0, ...) wrote 0 m3 for both
// fuel tanks for seven weeks without a warning. These assert that the space
// is ignored, that a field that is not a number keeps the mapping from
// producing a value, and that the warning about it is throttled.

func csvMapper(t *testing.T, separator string, expression string) *mapper.CSVMapper {
	t.Helper()
	mappings := []config.CSVMappingConfig{{
		MappingConfig: config.MappingConfig{Expression: expression, Path: "tanks.fuel.port.currentLevel"},
		BeginsWith:    "B115" + separator,
	}}
	m, err := mapper.NewCSVMapper(config.CSVMapperConfig{Separator: separator}, mappings)
	if err != nil {
		t.Fatalf("could not construct the mapper: %v", err)
	}
	return m
}

// mapLine maps one line and returns the single value it produced, or
// (nil, false) when it produced none.
func mapLine(t *testing.T, m *mapper.CSVMapper, line string) (any, bool) {
	t.Helper()
	result, err := m.DoMap(message.NewRaw().WithConnector("sygo").WithValue([]byte(line)))
	if err != nil {
		return nil, false
	}
	if len(result.Updates) != 1 || len(result.Updates[0].Values) != 1 {
		t.Fatalf("expected exactly one value for %q, got %+v", line, result.Updates)
	}
	return result.Updates[0].Values[0].Value, true
}

func TestCSVMapperNumericFields(t *testing.T) {
	tests := []struct {
		name       string
		separator  string
		expression string
		line       string
		want       any
		wantValue  bool
	}{
		{"plain float", ",", "floatValues[0]", "B115,77.2", 77.2, true},
		{"space after the separator", ",", "floatValues[0]", "B115, 77.2", 77.2, true},
		{"space before the separator", ",", "floatValues[0]", "B115,77.2 ", 77.2, true},
		{"tab around the number", ",", "floatValues[0]", "B115,\t77.2\t", 77.2, true},
		{"zero is a real zero", ",", "floatValues[0]", "B115,0", 0.0, true},
		{"decimal comma with another separator", ";", "floatValues[0]", "B115;77,2", 77.2, true},
		{"decimal comma with a space", ";", "floatValues[0]", "B115; 77,2", 77.2, true},
		{"disconnected sensor", ",", "floatValues[0]", "B115,X.X", nil, false},
		{"space inside the number", ",", "floatValues[0]", "B115,1 2", nil, false},
		{"empty field", ",", "floatValues[0]", "B115,", nil, false},
		{"NaN is not a measurement", ",", "floatValues[0]", "B115,NaN", nil, false},
		{"Inf is not a measurement", ",", "floatValues[0]", "B115,-Inf", nil, false},
		{"integer with a space", ",", "intValues[0]", "B115, 77", int64(77), true},
		{"integer zero", ",", "intValues[0]", "B115,0", int64(0), true},
		{"a float is not an integer", ",", "intValues[0]", "B115,77.2", nil, false},
		{"text in an unread field is fine", ",", "floatValues[1]", "B115,OK, 77.2", 77.2, true},
		{"text in an unread field is fine for strings", ",", "stringValues[0]", "B115,OK, 77.2", "OK", true},
		{"arithmetic on a bad field", ",", "floatValues[0] * 2", "B115,X.X", nil, false},
		{"arithmetic on a good field", ",", "floatValues[0] * 2", "B115, 77.2", 154.4, true},
		{"heightToVolume on a bad field", ",", "heightToVolume(floatValues[0], 0.0, [0.0, 1.0], [0.0, 10.0])", "B115,X.X", nil, false},
		{"heightToVolume on a good field", ",", "heightToVolume(floatValues[0], 0.0, [0.0, 1.0], [0.0, 10.0])", "B115, 0.5", 5.0, true},
		{"currentToRatio on a bad field", ",", "currentToRatio(floatValues[0])", "B115,X.X", nil, false},
		{"comparison with a bad field", ",", "floatValues[0] > 1 ? 1 : 2", "B115,X.X", nil, false},
		// Computed indices cannot be checked before the expression runs,
		// so these go through the sentinel.
		{"computed index, returned as is", ",", "floatValues[len(floatValues) - 1]", "B115,X.X", nil, false},
		{"computed index, in arithmetic", ",", "floatValues[len(floatValues) - 1] + 1", "B115,X.X", nil, false},
		{"computed index, passed to a helper", ",", "heightToVolume(floatValues[len(floatValues) - 1], 0.0, [0.0, 1.0], [0.0, 10.0])", "B115,X.X", nil, false},
		{"computed index, good field", ",", "floatValues[len(floatValues) - 1]", "B115, 77.2", 77.2, true},
		// A mapping that names the field in floatValues is not run when
		// the field is bad, whatever else it says. One that wants its own
		// fallback reads the field as a string instead.
		{"guard that still reads floatValues", ",", `stringValues[0] == "X.X" ? -1.0 : floatValues[0]`, "B115,X.X", nil, false},
		{"guard through stringValues, bad field", ",", `stringValues[0] == "X.X" ? -1.0 : float(trim(stringValues[0]))`, "B115,X.X", -1.0, true},
		{"guard through stringValues, good field", ",", `stringValues[0] == "X.X" ? -1.0 : float(trim(stringValues[0]))`, "B115, 77.2", 77.2, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := csvMapper(t, tt.separator, tt.expression)
			got, ok := mapLine(t, m, tt.line)
			if ok != tt.wantValue {
				t.Fatalf("mapping %q with %s: produced a value: %v, want %v (value %#v)", tt.line, tt.expression, ok, tt.wantValue, got)
			}
			if ok && got != tt.want {
				t.Errorf("mapping %q with %s = %#v, want %#v", tt.line, tt.expression, got, tt.want)
			}
		})
	}
}

func TestCSVMapperRegexStillAppliesBeforeParsing(t *testing.T) {
	mappings := []config.CSVMappingConfig{{
		MappingConfig: config.MappingConfig{Expression: "floatValues[0]", Path: "tanks.fuel.port.currentLevel"},
		BeginsWith:    "B115,",
		Regex:         "m$",
		ReplaceWith:   "",
	}}
	m, err := mapper.NewCSVMapper(config.CSVMapperConfig{Separator: ","}, mappings)
	if err != nil {
		t.Fatalf("could not construct the mapper: %v", err)
	}
	got, ok := mapLine(t, m, "B115, 77.2m")
	if !ok || got != 77.2 {
		t.Fatalf("expected the unit to be stripped and the space ignored, got %#v (%v)", got, ok)
	}
}

func TestCSVMapperWarnsOnceAboutARepeatingBadField(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	previous := logger.GetLogger()
	logger.SetLogger(zap.New(core))
	defer logger.SetLogger(previous)

	m := csvMapper(t, ",", "heightToVolume(floatValues[0], 0.0, [0.0, 1.0], [0.0, 10.0])")
	for range 40 {
		if _, ok := mapLine(t, m, "B115,X.X"); ok {
			t.Fatal("a line with a bad field produced a value")
		}
	}

	entries := logs.FilterMessage("Skipping a mapping, a field it reads is not a number").All()
	if len(entries) != 1 {
		t.Fatalf("expected one warning for 40 bad lines in a row, got %d", len(entries))
	}
	ctx := entries[0].ContextMap()
	if ctx["Field"] != "X.X" || ctx["Index"] != "floatValues[0]" || ctx["Line"] != "B115,X.X" {
		t.Errorf("the warning should name the field, its index and the line, got %v", ctx)
	}
	if _, dumped := ctx["Environment"]; dumped {
		t.Error("the warning should not dump the expression environment")
	}
	if got := logs.FilterMessage("Could not run the mapping expression").Len(); got != 0 {
		t.Errorf("the expression should not have run at all, but it failed %d times", got)
	}
}

func TestCSVMapperThrottlesTheExpressionWarningToo(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	previous := logger.GetLogger()
	logger.SetLogger(zap.New(core))
	defer logger.SetLogger(previous)

	// A computed index gets past the static check and fails inside expr.
	m := csvMapper(t, ",", "floatValues[len(floatValues) - 1] + 1")
	for range 40 {
		if _, ok := mapLine(t, m, "B115,X.X"); ok {
			t.Fatal("a line with a bad field produced a value")
		}
	}
	if got := logs.FilterMessage("Could not run the mapping expression").Len(); got != 1 {
		t.Fatalf("expected one expression warning for 40 bad lines in a row, got %d", got)
	}
}
