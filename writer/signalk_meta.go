package writer

import (
	_ "embed"
	"encoding/json"
	"regexp"
	"strings"
	"sync"
)

// The metadata of the Signal K keys
// (https://signalk.org/specification/1.7.0/doc/data_model_metadata.html):
// units and description for every path the specification defines, which
// a server must be able to give for a valid key even when it has never
// seen a value for it (GET .../<path>/meta), and which a server that
// sends meta deltas must send for every leaf a client subscribes to.
//
// signalk_meta.json is derived from keyswithmetadata.json of the
// @signalk/signalk-schema package, version 1.7.1 (Apache License 2.0, the
// Signal K project): only the keys under /vessels/*, only their units,
// description and enum, the path in dot notation. Three kinds of segment
// in it stand for any one segment of a real path: "RegExp" (an instance
// such as the engine in propulsion.RegExp.revolutions), "[A-Za-z0-9]+"
// and "(single)|([A-C])" (an electrical phase).
//
//go:embed signalk_meta.json
var signalKMetaJSON []byte

var (
	signalKMetaOnce  sync.Once
	signalKMetaTable []metaEntry
	signalKMetaCache sync.Map // path -> map[string]interface{} or nil
	metaPlaceholder  = regexp.MustCompile(`^(RegExp|\[A-Za-z0-9\]\+|\(single\)\|\(\[A-C\]\))$`)
)

type metaEntry struct {
	segments []string
	meta     map[string]interface{}
}

func loadSignalKMeta() {
	var raw map[string]map[string]interface{}
	if err := json.Unmarshal(signalKMetaJSON, &raw); err != nil {
		panic("signalk_meta.json does not parse: " + err.Error())
	}
	signalKMetaTable = make([]metaEntry, 0, len(raw))
	for path, meta := range raw {
		signalKMetaTable = append(signalKMetaTable, metaEntry{segments: strings.Split(path, "."), meta: meta})
	}
}

// metaFor is the specification's metadata of a path: units (when it is a
// number with a unit), description, enum (when its values are
// enumerated). false for a path the specification does not define, such
// as gosk's own notifications.connectors.*.
func metaFor(path string) (map[string]interface{}, bool) {
	signalKMetaOnce.Do(loadSignalKMeta)
	if cached, ok := signalKMetaCache.Load(path); ok {
		meta, found := cached.(map[string]interface{})
		return meta, found
	}
	segments := strings.Split(path, ".")
	var result map[string]interface{}
	for _, entry := range signalKMetaTable {
		if metaMatches(entry.segments, segments) {
			result = entry.meta
			break
		}
	}
	if result == nil {
		signalKMetaCache.Store(path, nil)
		return nil, false
	}
	signalKMetaCache.Store(path, result)
	return result, true
}

func metaMatches(pattern, segments []string) bool {
	if len(pattern) != len(segments) {
		return false
	}
	for i, p := range pattern {
		if p != segments[i] && !metaPlaceholder.MatchString(p) {
			return false
		}
	}
	return true
}
