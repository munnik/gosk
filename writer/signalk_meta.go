package writer

import (
	_ "embed"
	"encoding/json"
	"regexp"
	"sort"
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
	signalKMetaMutex sync.Mutex
	// signalKMetaCache remembers the lookups, misses as nil; bounded by
	// maxMetaCache since the REST API looks up whatever path it is asked.
	signalKMetaCache = make(map[string]map[string]interface{})

	// metaPlaceholders are the schema's placeholder segments and what a
	// real segment must look like to stand in for one: an instance id
	// (the schema's patternProperties keys), an alphanumeric name, an
	// electrical phase.
	metaPlaceholders = map[string]*regexp.Regexp{
		"RegExp":           regexp.MustCompile(`^[A-Za-z0-9_.:-]+$`),
		"[A-Za-z0-9]+":     regexp.MustCompile(`^[A-Za-z0-9]+$`),
		"(single)|([A-C])": regexp.MustCompile(`^(single|[A-C])$`),
	}
)

type metaEntry struct {
	segments     []string
	placeholders int
	meta         map[string]interface{}
}

// loadSignalKMeta reads the table, the entries with the fewest
// placeholders first so that a literal key wins over a pattern that would
// also match it (environment.inside.temperature over
// environment.inside.[A-Za-z0-9]+), and the order is the same every time.
func loadSignalKMeta() {
	var raw map[string]map[string]interface{}
	if err := json.Unmarshal(signalKMetaJSON, &raw); err != nil {
		panic("signalk_meta.json does not parse: " + err.Error())
	}
	signalKMetaTable = make([]metaEntry, 0, len(raw))
	for path, meta := range raw {
		entry := metaEntry{segments: strings.Split(path, "."), meta: meta}
		for _, segment := range entry.segments {
			if _, ok := metaPlaceholders[segment]; ok {
				entry.placeholders++
			}
		}
		signalKMetaTable = append(signalKMetaTable, entry)
	}
	sort.Slice(signalKMetaTable, func(i, j int) bool {
		if signalKMetaTable[i].placeholders != signalKMetaTable[j].placeholders {
			return signalKMetaTable[i].placeholders < signalKMetaTable[j].placeholders
		}
		return strings.Join(signalKMetaTable[i].segments, ".") < strings.Join(signalKMetaTable[j].segments, ".")
	})
}

// metaFor is the specification's metadata of a path: units (when it is a
// number with a unit), description, enum (when its values are
// enumerated). false for a path the specification does not define, such
// as gosk's own notifications.connectors.*.
func metaFor(path string) (map[string]interface{}, bool) {
	signalKMetaOnce.Do(loadSignalKMeta)
	signalKMetaMutex.Lock()
	cached, ok := signalKMetaCache[path]
	signalKMetaMutex.Unlock()
	if ok {
		return cached, cached != nil
	}
	segments := strings.Split(path, ".")
	var result map[string]interface{}
	for _, entry := range signalKMetaTable {
		if metaMatches(entry.segments, segments) {
			result = entry.meta
			break
		}
	}
	signalKMetaMutex.Lock()
	if len(signalKMetaCache) >= maxMetaCache {
		signalKMetaCache = make(map[string]map[string]interface{})
	}
	signalKMetaCache[path] = result
	signalKMetaMutex.Unlock()
	return result, result != nil
}

// maxMetaCache is how many paths metaFor remembers before starting over.
const maxMetaCache = 4096

func metaMatches(pattern, segments []string) bool {
	if len(pattern) != len(segments) {
		return false
	}
	for i, p := range pattern {
		if p == segments[i] {
			continue
		}
		placeholder, ok := metaPlaceholders[p]
		if !ok || !placeholder.MatchString(segments[i]) {
			return false
		}
	}
	return true
}
