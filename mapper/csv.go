package mapper

import (
	"bufio"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/parser"
	"github.com/munnik/gosk/config"
	"github.com/munnik/gosk/logger"
	"github.com/munnik/gosk/message"
	"github.com/munnik/gosk/nanomsg"
	"go.uber.org/zap"
)

type CSVMapper struct {
	config           config.CSVMapperConfig
	protocol         string
	csvMappingConfig []config.CSVMappingConfig
	// fieldRefs[i] are the fields mapping i reads as numbers, see
	// numericFieldRefs.
	fieldRefs []numericFieldRefs
}

func NewCSVMapper(c config.CSVMapperConfig, cmc []config.CSVMappingConfig) (*CSVMapper, error) {
	refs := make([]numericFieldRefs, len(cmc))
	for i := range cmc {
		precompileMapping(&cmc[i].MappingConfig)
		refs[i] = findNumericFieldRefs(cmc[i].Expression)
	}
	return &CSVMapper{config: c, protocol: config.CSVType, csvMappingConfig: cmc, fieldRefs: refs}, nil
}

// unparsable is what floatValues and intValues hold for a field that is not
// a number, so that an expression reading it fails instead of computing
// with a 0 that was never measured. A Sygo unit on Prinsengracht sent its
// tank heights as "B115, 77.2", with a space; the parse failed, the field
// read 0 and heightToVolume reported two empty fuel tanks for seven weeks
// without a word in the journal. A disconnected sensor sends "X.X" and used
// to do the same.
//
// It is a struct, not nil, on purpose. expr passes a nil argument to a Go
// function as the zero value of the parameter (vm.go, OpCall), so
// heightToVolume(nil, ...) would again be the volume at height 0. A struct
// matches no numeric type: arithmetic on it is an invalid operation and
// passing it to a float64 parameter fails the reflect call, both of which
// expr reports as a runtime error. And not NaN: heightToVolume(NaN, ...)
// fails every comparison in its loop and returns the last volume, a full
// tank.
//
// Mappings that read the field by a literal index are not even run, see
// DoMap; the sentinel is for the ones that reach it some other way. A
// mapping that wants a fallback of its own for a bad field reads it from
// stringValues, `stringValues[0] == "X.X" ? -1.0 : float(trim(stringValues[0]))`.
type unparsable struct{ raw string }

func (u unparsable) String() string { return fmt.Sprintf("unparsable(%q)", u.raw) }

// parseFloatField reads a csv field as a float, with the decimal comma as a
// fallback. Whitespace around the number is ignored; whitespace inside it is
// not a number. A field that reads as NaN or infinite is not a number either,
// for the same reason runExpr rejects such a result.
func parseFloatField(field string) (float64, bool) {
	field = strings.TrimSpace(field)
	fv, err := strconv.ParseFloat(field, 64)
	if err != nil {
		fv, err = strconv.ParseFloat(swapPointAndComma(field), 64)
	}
	if err != nil || math.IsNaN(fv) || math.IsInf(fv, 0) {
		return 0, false
	}
	return fv, true
}

// parseIntField reads a csv field as a decimal integer, ignoring whitespace
// around it.
func parseIntField(field string) (int64, bool) {
	iv, err := strconv.ParseInt(strings.TrimSpace(field), 10, 64)
	return iv, err == nil
}

// numericFieldRefs are the indices an expression reads from floatValues and
// intValues with a literal index, "floatValues[1]". They let DoMap skip a
// mapping whose field did not parse before the expression runs, with a
// warning that names the field and the line rather than the environment,
// and without relying on how expr treats the sentinel. An index computed at
// run time cannot be seen here and falls back to the sentinel.
type numericFieldRefs struct {
	floats, ints []int
}

func findNumericFieldRefs(expression string) numericFieldRefs {
	tree, err := parser.Parse(expression)
	if err != nil {
		// precompileMapping has already reported the expression.
		return numericFieldRefs{}
	}
	v := &numericFieldRefVisitor{}
	ast.Walk(&tree.Node, v)
	return v.refs
}

type numericFieldRefVisitor struct {
	refs numericFieldRefs
}

func (v *numericFieldRefVisitor) Visit(node *ast.Node) {
	member, ok := (*node).(*ast.MemberNode)
	if !ok {
		return
	}
	list, ok := member.Node.(*ast.IdentifierNode)
	if !ok {
		return
	}
	index, ok := member.Property.(*ast.IntegerNode)
	if !ok {
		return
	}
	switch list.Value {
	case "floatValues":
		v.refs.floats = append(v.refs.floats, index.Value)
	case "intValues":
		v.refs.ints = append(v.refs.ints, index.Value)
	}
}

// firstUnparsable returns the first of the referenced fields of values that
// holds an unparsable, if any. A reference outside the slice is left for
// expr to report.
func firstUnparsable(refs []int, values []any) (int, unparsable, bool) {
	for _, i := range refs {
		if i < 0 || i >= len(values) {
			continue
		}
		if u, ok := values[i].(unparsable); ok {
			return i, u, true
		}
	}
	return 0, unparsable{}, false
}

// MapConnectorStatus implements ConnectorStatusMapper - see its doc
// comment and process in main.go.
func (m *CSVMapper) MapConnectorStatus(connector string, connected bool) *message.Mapped {
	return NewConnectorStatusUpdate(m.config.Context, connector, connected)
}

// GetTickerInterval returns the interval on which the mapper should
// additionally be re-evaluated regardless of incoming data, see
// periodicMapper in main.go. Zero disables this.
func (m *CSVMapper) GetTickerInterval() time.Duration {
	return m.config.Interval
}

func (m *CSVMapper) Map(subscriber *nanomsg.Subscriber[message.Raw], publisher *nanomsg.Publisher[message.Mapped]) {
	process(subscriber, publisher, m, false)
}

func (m *CSVMapper) DoMap(r *message.Raw) (*message.Mapped, error) {
	result := message.NewMapped().WithContext(m.config.Context).WithOrigin(m.config.Context)
	s := message.NewSource().WithLabel(r.Connector).WithType(m.protocol)
	u := message.NewUpdate().WithSource(*s).WithTimestamp(r.Timestamp)

	env := NewExpressionEnvironment()

	for ci := range m.csvMappingConfig {
		cmc := &m.csvMappingConfig[ci]
		stringInput := string(r.Value)
		lines := make([]string, 0)
		if m.config.SplitLines {
			sc := bufio.NewScanner(strings.NewReader(stringInput))
			for sc.Scan() {
				lines = append(lines, sc.Text())
			}
		} else {
			lines = append(lines, stringInput)
		}

		for _, stringValue := range lines {
			if !strings.HasPrefix(stringValue, cmc.BeginsWith) {
				continue
			}
			stringValue = stringValue[len(cmc.BeginsWith):]
			var r *regexp.Regexp
			if cmc.Regex != "" {
				var err error
				if r, err = regexp.Compile(cmc.Regex); err != nil {
					logger.GetLogger().Warn(
						"Could not compile the regular expression",
						zap.String("Regex", cmc.Regex),
						zap.String("Error", err.Error()),
					)
					continue
				}
			}
			// setup env for expression
			stringValues := strings.Split(stringValue, m.config.Separator)
			floatValues := make([]any, len(stringValues))
			intValues := make([]any, len(stringValues))
			for i := range stringValues {
				if r != nil {
					stringValues[i] = r.ReplaceAllString(stringValues[i], cmc.ReplaceWith)
				}
				if fv, ok := parseFloatField(stringValues[i]); ok {
					floatValues[i] = fv
				} else {
					floatValues[i] = unparsable{raw: stringValues[i]}
				}
				if iv, ok := parseIntField(stringValues[i]); ok {
					intValues[i] = iv
				} else {
					intValues[i] = unparsable{raw: stringValues[i]}
				}
			}

			if i, bad, found := firstUnparsable(m.fieldRefs[ci].floats, floatValues); found {
				m.skipUnparsable(cmc, "floatValues", i, bad, stringValue)
				continue
			}
			if i, bad, found := firstUnparsable(m.fieldRefs[ci].ints, intValues); found {
				m.skipUnparsable(cmc, "intValues", i, bad, stringValue)
				continue
			}

			env["stringValues"] = stringValues
			env["floatValues"] = floatValues
			env["intValues"] = intValues

			output, err := runExpr(env, &cmc.MappingConfig)
			if err != nil {
				continue
			}
			if bad, ok := output.(unparsable); ok {
				// Read with a computed index, so DoMap could not see it
				// coming and the expression handed it straight back.
				m.skipUnparsable(cmc, "the result", -1, bad, stringValue)
				continue
			}
			u.AddValue(message.NewValue().WithPath(cmc.Path).WithValue(output))
		}
	}

	if len(u.Values) == 0 {
		return nil, fmt.Errorf("data cannot be mapped: %v", r.Value)
	}

	return result.AddUpdate(u), nil
}

// skipUnparsable warns, throttled per mapping, that a mapping was not run or
// its result not kept because a field it reads is not a number. index is -1
// when the field is not known.
func (m *CSVMapper) skipUnparsable(cmc *config.CSVMappingConfig, list string, index int, bad unparsable, line string) {
	fields := []zap.Field{
		zap.String("Path", cmc.Path),
		zap.String("Expression", cmc.Expression),
		zap.String("Field", bad.raw),
		zap.String("Line", cmc.BeginsWith+line),
	}
	if index >= 0 {
		fields = append(fields, zap.String("Index", fmt.Sprintf("%s[%d]", list, index)))
	}
	cmc.Warnings.Warn("Skipping a mapping, a field it reads is not a number", fields...)
}
