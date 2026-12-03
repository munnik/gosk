package writer

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/Jeffail/gabs"
	"github.com/munnik/gosk/logger"
	"github.com/munnik/gosk/message"
	"go.uber.org/zap"
)

// The discovery document, GET /signalk
// (https://signalk.org/specification/1.7.0/doc/rest_api.html): the
// endpoints per API version, and the server behind them. The version of
// an endpoint is the Signal K version it speaks, the server's is gosk's.
type endpoint struct {
	Version     string `json:"version"`
	SignalKHTTP string `json:"signalk-http"`
	SignalKWS   string `json:"signalk-ws"`
}
type server struct {
	Id      string `json:"id"`
	Version string `json:"version"`
}
type endpoints struct {
	Endpoints map[string]endpoint `json:"endpoints"`
	Server    server              `json:"server"`
}

func (w *SignalKWriter) serveEndpoints(rw http.ResponseWriter, r *http.Request) {
	if r.URL.Path != SignalKEndpointsPath && r.URL.Path != SignalKEndpointsPath+"/" {
		http.NotFound(rw, r)
		return
	}
	if r.Method != http.MethodGet {
		rw.Header().Set("Allow", http.MethodGet)
		http.Error(rw, "only GET is supported", http.StatusMethodNotAllowed)
		return
	}
	httpScheme, wsScheme := "http", "ws"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		httpScheme, wsScheme = "https", "wss"
	}
	e := endpoints{
		Endpoints: map[string]endpoint{"v1": {
			Version:     SignalKVersion,
			SignalKHTTP: httpScheme + "://" + r.Host + SignalKHTTPPath,
			SignalKWS:   wsScheme + "://" + r.Host + SignalKWSPath,
		}},
		Server: server{Id: SignalKServerId, Version: w.config.Version},
	}
	result, _ := json.Marshal(e)
	rw.Header().Set("Content-Type", "application/json")
	rw.Write(result)
}

// serveFullDataModel answers GET /signalk/v1/api/ with the full model
// built from the cache, and GET /signalk/v1/api/<path> with the part of
// it at that path, "vessels/self" standing for the configured vessel.
// GET .../<path>/meta answers for every path the specification defines,
// whether a value was ever seen or not, as the specification requires.
//
// A leaf has the specification's value, timestamp and $source (the key
// of its source in the top-level sources object: the connector label),
// its meta when the specification defines the path, plus the source
// itself inline as deltas carry it. The cache keeps one value per context
// and path, so a leaf never has the multiple-source values object.
func (w *SignalKWriter) serveFullDataModel(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		servePut(rw, r)
		return
	}
	mapped, err := w.cache.ReadMapped("")
	if err != nil {
		logger.GetLogger().Warn("Could not read the cache for the full model", zap.Error(err))
		http.Error(rw, "could not read the current values", http.StatusInternalServerError)
		return
	}

	jsonObj := w.fullDataModel(mapped)

	// The path is split before it is unescaped, so an id with an encoded
	// slash stays one segment.
	searchPath := strings.Trim(strings.TrimPrefix(r.URL.EscapedPath(), strings.TrimSuffix(SignalKHTTPPath, "/")), "/")
	if searchPath != "" {
		segments := strings.Split(searchPath, "/")
		for i, segment := range segments {
			if unescaped, err := url.PathUnescape(segment); err == nil {
				segments[i] = unescaped
			}
		}
		if len(segments) >= 2 && segments[0] == "vessels" && segments[1] == "self" {
			segments[1] = w.selfId()
		}
		found, err := jsonPointer(jsonObj, segments)
		if err != nil {
			// the meta of a key the specification defines is served even
			// when no value has ever been seen for it
			if n := len(segments); n > 3 && segments[0] == "vessels" && segments[n-1] == "meta" {
				if meta, ok := metaFor(strings.Join(segments[2:n-1], ".")); ok {
					found = gabs.New()
					found.Set(meta)
					err = nil
				}
			}
		}
		if err != nil {
			http.NotFound(rw, r)
			return
		}
		jsonObj = found
	}
	rw.Header().Set("Content-Type", "application/json")
	fmt.Fprint(rw, jsonObj.String())
}

// jsonPointer is the part of obj at segments, each one a key of an object
// or the index of an element of an array (an enum in meta). The walk is
// done here rather than by gabs: gabs's pointer needs the segments
// escaped and panics on a negative index.
func jsonPointer(obj *gabs.Container, segments []string) (*gabs.Container, error) {
	data := obj.Data()
	for _, segment := range segments {
		switch typed := data.(type) {
		case map[string]interface{}:
			child, ok := typed[segment]
			if !ok {
				return nil, fmt.Errorf("no such key: %s", segment)
			}
			data = child
		case []interface{}:
			index, err := strconv.Atoi(segment)
			if err != nil || index < 0 || index >= len(typed) {
				return nil, fmt.Errorf("no such index: %s", segment)
			}
			data = typed[index]
		default:
			return nil, fmt.Errorf("not an object or array at: %s", segment)
		}
	}
	return gabs.Consume(data)
}

// selfId is the key of the vessel in the vessels object: the configured
// context without its "vessels." prefix.
func (w *SignalKWriter) selfId() string {
	return strings.TrimPrefix(w.config.SelfContext, "vessels.")
}

// fullDataModel lays the cached values out as the full model.
func (w *SignalKWriter) fullDataModel(mapped []*message.Mapped) *gabs.Container {
	jsonObj := gabs.New()
	jsonObj.Set(SignalKVersion, "version")
	jsonObj.Set(w.config.SelfContext, "self")
	jsonObj.Object("vessels")
	jsonObj.Object("sources")

	for _, m := range mapped {
		for _, sm := range m.ToSingleValueMapped() {
			contextPath := strings.Split(sm.Context, ".")
			if len(contextPath) < 2 {
				continue
			}
			contextPath = []string{contextPath[0], strings.Join(contextPath[1:], ".")}

			if sm.Path == "" {
				// static data sits at the vessel's root, without source and
				// timestamp
				if vesselInfo, ok := sm.Value.(message.VesselInfo); ok {
					if vesselInfo.MMSI != nil {
						jsonObj.Set(vesselInfo.MMSI, append(contextPath, "mmsi")...)
					}
					if vesselInfo.Name != nil {
						jsonObj.Set(vesselInfo.Name, append(contextPath, "name")...)
					}
				}
				continue
			}

			leaf := append(contextPath, strings.Split(sm.Path, ".")...)
			jsonObj.Set(sm.Value, append(leaf, "value")...)
			jsonObj.Set(sm.Timestamp.UTC(), append(leaf, "timestamp")...)
			jsonObj.Set(sourceRef(sm.Source), append(leaf, "$source")...)
			jsonObj.Set(sm.Source.Label, append(leaf, "source", "label")...)
			jsonObj.Set(sm.Source.Type, append(leaf, "source", "type")...)
			if meta, ok := metaFor(sm.Path); ok {
				jsonObj.Set(meta, append(leaf, "meta")...)
			}

			if ref := sourceRef(sm.Source); ref != "" {
				jsonObj.Set(sm.Source.Label, "sources", ref, "label")
				jsonObj.Set(sm.Source.Type, "sources", ref, "type")
			}
		}
	}
	return jsonObj
}
