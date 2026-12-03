package writer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/munnik/gosk/database"
	"github.com/munnik/gosk/logger"
	"go.uber.org/zap"
)

// The Signal K History API, as signalk-server defines it (its
// src/api/history and the signalk-to-influxdb2 provider are the reference;
// the specification itself has no history chapter):
//
//	GET .../history/values?context=&from=&to=&duration=&paths=&resolution=
//	GET .../history/paths?context=&from=&to=&duration=
//	GET .../history/contexts?from=&to=&duration=
//
// served under both the legacy mount point the plugin used,
// /signalk/v1/history/, and the one signalk-server mounts today,
// /signalk/v2/api/history/. Where this implementation deviates from the
// reference it says so below; the deviations are all refusals (400) of
// options it does not support rather than silent approximations.
const (
	SignalKHistoryV1Path = "/signalk/v1/history/"
	SignalKHistoryV2Path = "/signalk/v2/api/history/"

	// HistoryMaxBuckets bounds the size of one answer: a request whose
	// range divided by its resolution exceeds it is refused with 400, the
	// client is expected to ask for a coarser resolution. 2000 is plenty
	// for a chart that is a few hundred pixels wide.
	HistoryMaxBuckets = 2000
	// HistoryMaxPaths bounds the work of one answer the other way.
	HistoryMaxPaths = 50
	// HistoryMaxResolution is the coarsest bucket served; beyond a year
	// per bucket the arithmetic on durations starts to overflow and no
	// chart wants it.
	HistoryMaxResolution = 366 * 24 * time.Hour
	// HistoryConcurrency is how many history queries run against the
	// database at once; further requests wait their turn (or give up with
	// their client). The database on a vessel node is small and shared
	// with the writers, so a kiosk that reloads four charts at once must
	// not flood it.
	HistoryConcurrency = 4
	// HistoryTimeout bounds one query, in the database too (see
	// database.PostgresqlDatabase.historyQuery).
	HistoryTimeout = 60 * time.Second

	// timeBucketEpoch is TimescaleDB's origin for time_bucket with an
	// interval argument: Monday 2000-01-03 00:00 UTC. Buckets are aligned
	// to multiples of the resolution since then, which this code needs to
	// count the buckets a request will produce.
	timeBucketEpoch = 946857600
)

// historyMethods are the aggregate methods of the reference API that this
// implementation supports, with the ones it knows and refuses listed
// separately so the refusal can say so.
var (
	historyMethods            = map[string]bool{"average": true, "min": true, "max": true, "first": true, "last": true, "mid": true}
	historyUnsupportedMethods = map[string]bool{"middle_index": true, "sma": true, "ema": true}
	historyPathPattern        = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	historyResolutionPattern  = regexp.MustCompile(`^(\d+)([smhd])$`)
	historyIsoDurationPattern = regexp.MustCompile(`^P(?:(\d+)W)?(?:(\d+)D)?(?:T(?:(\d+)H)?(?:(\d+)M)?(?:(\d+(?:\.\d+)?)S)?)?$`)

	// The average of an angle is its circular mean, and the result has to
	// be put back in the convention of the path. These are the leaf names
	// of the Signal K paths in radians that gosk's vessels produce, by
	// convention: a direction is in [0, 2pi), a relative angle in
	// (-pi, pi]. A path not listed here gets the plain average, which for
	// an angle that wraps would be wrong - extend the list rather than
	// match on a pattern, a pattern such as "*angle*" would catch bounded
	// angles whose plain average is the right one.
	historyFullCircleLeaves = map[string]bool{
		"courseOverGroundTrue": true, "courseOverGroundMagnetic": true,
		"headingTrue": true, "headingMagnetic": true, "headingCompass": true,
		"directionTrue": true, "directionMagnetic": true,
		"setTrue": true, "setMagnetic": true,
		"bearingTrue": true, "bearingMagnetic": true,
		"bearingTrackTrue": true, "bearingTrackMagnetic": true,
		"bearingOriginToDestinationTrue": true,
	}
	historySignedAngleLeaves = map[string]bool{
		"angleApparent": true, "angleTrueGround": true, "angleTrueWater": true,
		"rudderAngle": true, "leewayAngle": true,
		"magneticVariation": true, "magneticDeviation": true,
	}
)

// historyProvider is what the handler needs from the database, so the
// request handling can be tested without one. *database.PostgresqlDatabase
// implements it.
type historyProvider interface {
	ReadHistoryBuckets(ctx context.Context, selfContext, vesselContext string, paths []string, from, to time.Time, resolution time.Duration) ([]database.HistoryBucket, error)
	ReadHistoryPaths(ctx context.Context, vesselContext string, from, to time.Time) ([]string, error)
	ReadHistoryContexts(ctx context.Context, from, to time.Time) ([]string, error)
}

type historyHandler struct {
	selfContext string
	provider    historyProvider
	// now is time.Now, replaceable by the tests: a duration without from
	// or to ends now.
	now func() time.Time
	// slots is the semaphore behind HistoryConcurrency.
	slots chan struct{}
}

func newHistoryHandler(selfContext string, provider historyProvider) *historyHandler {
	return &historyHandler{
		selfContext: selfContext,
		provider:    provider,
		now:         time.Now,
		slots:       make(chan struct{}, HistoryConcurrency),
	}
}

// historyPathSpec is one requested column: a path and the method that
// turns the samples in a bucket into its value.
type historyPathSpec struct {
	Path   string `json:"path"`
	Method string `json:"method"`
}

type historyRange struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type historyValuesResponse struct {
	Context string            `json:"context"`
	Range   historyRange      `json:"range"`
	Values  []historyPathSpec `json:"values"`
	Data    [][]interface{}   `json:"data"`
}

// historyRequestError is a request the handler refuses with 400; its text
// goes to the client.
type historyRequestError string

func (e historyRequestError) Error() string { return string(e) }

func (h *historyHandler) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		rw.Header().Set("Allow", http.MethodGet)
		writeHistoryError(rw, http.StatusMethodNotAllowed, "only GET is supported")
		return
	}
	endpoint := r.URL.Path
	for _, prefix := range []string{SignalKHistoryV1Path, SignalKHistoryV2Path} {
		if strings.HasPrefix(endpoint, prefix) {
			endpoint = strings.TrimPrefix(endpoint, prefix)
			break
		}
	}
	endpoint = strings.TrimSuffix(endpoint, "/")

	var (
		result interface{}
		err    error
	)
	switch endpoint {
	case "values":
		result, err = h.values(r)
	case "paths":
		result, err = h.paths(r)
	case "contexts":
		result, err = h.contexts(r)
	default:
		http.NotFound(rw, r)
		return
	}

	switch {
	case err == nil:
		rw.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(rw).Encode(result); err != nil {
			logger.GetLogger().Warn("Could not write the history response", zap.Error(err))
		}
	case errors.As(err, new(historyRequestError)):
		writeHistoryError(rw, http.StatusBadRequest, err.Error())
	case errors.Is(err, database.ErrHistoryTimeout):
		writeHistoryError(rw, http.StatusGatewayTimeout, "the history query timed out")
	default:
		logger.GetLogger().Warn("History query failed", zap.String("URL", r.URL.String()), zap.Error(err))
		writeHistoryError(rw, http.StatusInternalServerError, "the history query failed")
	}
}

func writeHistoryError(rw http.ResponseWriter, status int, message string) {
	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(status)
	json.NewEncoder(rw).Encode(map[string]string{"error": message})
}

// acquire takes one of the HistoryConcurrency slots, or gives up when the
// request is cancelled first. The returned function releases it.
func (h *historyHandler) acquire(ctx context.Context) (func(), error) {
	select {
	case h.slots <- struct{}{}:
		return func() { <-h.slots }, nil
	case <-ctx.Done():
		return nil, database.ErrHistoryTimeout
	}
}

func (h *historyHandler) values(r *http.Request) (interface{}, error) {
	q := r.URL.Query()
	if err := h.checkProvider(q); err != nil {
		return nil, err
	}
	vesselContext := h.resolveContext(q.Get("context"))
	from, to, err := h.parseTimeRange(q)
	if err != nil {
		return nil, err
	}
	specs, err := parseHistoryPaths(q.Get("paths"))
	if err != nil {
		return nil, err
	}
	resolution, err := parseHistoryResolution(q.Get("resolution"), from, to)
	if err != nil {
		return nil, err
	}
	if n := countTimeBuckets(from, to, resolution); n > HistoryMaxBuckets {
		return nil, historyRequestError(fmt.Sprintf("the range at this resolution has %d buckets, at most %d are served; use a coarser resolution", n, HistoryMaxBuckets))
	}

	paths := make([]string, 0, len(specs))
	seen := make(map[string]bool, len(specs))
	for _, spec := range specs {
		if !seen[spec.Path] {
			seen[spec.Path] = true
			paths = append(paths, spec.Path)
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), HistoryTimeout)
	defer cancel()
	release, err := h.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	buckets, err := h.provider.ReadHistoryBuckets(ctx, h.selfContext, vesselContext, paths, from, to, resolution)
	if err != nil {
		return nil, err
	}

	return &historyValuesResponse{
		Context: vesselContext,
		Range:   historyRange{From: from.Format(time.RFC3339Nano), To: to.Format(time.RFC3339Nano)},
		Values:  specs,
		Data:    historyRows(specs, buckets),
	}, nil
}

func (h *historyHandler) paths(r *http.Request) (interface{}, error) {
	q := r.URL.Query()
	if err := h.checkProvider(q); err != nil {
		return nil, err
	}
	from, to, err := h.parseTimeRange(q)
	if err != nil {
		return nil, err
	}
	// Without a context the reference API lets a provider answer for all
	// contexts, which is what the database does for an empty one.
	vesselContext := ""
	if c := q.Get("context"); c != "" {
		vesselContext = h.resolveContext(c)
	}

	ctx, cancel := context.WithTimeout(r.Context(), HistoryTimeout)
	defer cancel()
	release, err := h.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return h.provider.ReadHistoryPaths(ctx, vesselContext, from, to)
}

func (h *historyHandler) contexts(r *http.Request) (interface{}, error) {
	q := r.URL.Query()
	if err := h.checkProvider(q); err != nil {
		return nil, err
	}
	from, to, err := h.parseTimeRange(q)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(r.Context(), HistoryTimeout)
	defer cancel()
	release, err := h.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return h.provider.ReadHistoryContexts(ctx, from, to)
}

// checkProvider handles the reference API's provider parameter, which
// picks one of several history providers by plugin id: gosk is the only
// one here. It also refuses the sourcePolicy parameter: the reference
// uses it to keep sources apart or pick a preferred one, while gosk
// aggregates every source of a path together and must not pretend
// otherwise.
func (h *historyHandler) checkProvider(q url.Values) error {
	if p := q.Get("provider"); p != "" && p != "gosk" {
		return historyRequestError(fmt.Sprintf("Requested provider not found! (%s)", p))
	}
	if p := q.Get("sourcePolicy"); p != "" {
		return historyRequestError("sourcePolicy parameter is not supported, every source of a path is aggregated together")
	}
	return nil
}

// resolveContext maps the self aliases to the configured context. Any
// other context is taken as given.
func (h *historyHandler) resolveContext(c string) string {
	switch c {
	case "", "self", "vessels.self":
		return h.selfContext
	}
	return c
}

// parseTimeRange reads from, to and duration the way signalk-server does:
// from+to, from+duration, to+duration, from alone (to is now) or duration
// alone (to is now); all three together is an error, and so is none of
// from and duration. Both ends are inclusive.
func (h *historyHandler) parseTimeRange(q url.Values) (from, to time.Time, err error) {
	fromString, toString, durationString := q.Get("from"), q.Get("to"), q.Get("duration")
	if fromString == "" && durationString == "" {
		return from, to, historyRequestError("Either from or duration parameter is required at minimum")
	}
	if fromString != "" && toString != "" && durationString != "" {
		return from, to, historyRequestError("Cannot specify all of from, to, and duration together; choose either from+to or from+duration or to+duration")
	}
	if fromString != "" {
		if from, err = time.Parse(time.RFC3339Nano, fromString); err != nil {
			return from, to, historyRequestError("from parameter must be a valid ISO 8601 timestamp: " + fromString)
		}
	}
	if toString != "" {
		if to, err = time.Parse(time.RFC3339Nano, toString); err != nil {
			return from, to, historyRequestError("to parameter must be a valid ISO 8601 timestamp: " + toString)
		}
	}
	var duration time.Duration
	if durationString != "" {
		if duration, err = parseHistoryDuration(durationString); err != nil {
			return from, to, err
		}
	}
	switch {
	case fromString != "" && toString != "":
	case fromString != "" && durationString != "":
		to = from.Add(duration)
	case toString != "" && durationString != "":
		from = to.Add(-duration)
	case fromString != "":
		to = h.now()
	default:
		to = h.now()
		from = to.Add(-duration)
	}
	if !from.Before(to) {
		return from, to, historyRequestError("from parameter must be before to parameter")
	}
	return from.UTC(), to.UTC(), nil
}

// parseHistoryDuration accepts an integer number of seconds or an ISO
// 8601 duration (PT15M, P1D, P1W, PT1H30M). Years and months have no fixed
// length and are refused.
func parseHistoryDuration(s string) (time.Duration, error) {
	invalid := historyRequestError("duration parameter must be an ISO 8601 duration string (e.g. 'PT15M') or an integer number of seconds")
	if seconds, err := strconv.ParseInt(s, 10, 64); err == nil {
		if seconds <= 0 || seconds > maxDurationSeconds {
			return 0, invalid
		}
		return time.Duration(seconds) * time.Second, nil
	}
	m := historyIsoDurationPattern.FindStringSubmatch(s)
	if m == nil || s == "P" || s == "PT" {
		return 0, invalid
	}
	var total float64
	for i, unit := range []float64{7 * 86400, 86400, 3600, 60, 1} {
		if m[i+1] == "" {
			continue
		}
		n, err := strconv.ParseFloat(m[i+1], 64)
		if err != nil {
			return 0, invalid
		}
		total += n * unit
	}
	if total <= 0 || total > float64(maxDurationSeconds) {
		return 0, invalid
	}
	return time.Duration(total * float64(time.Second)), nil
}

// maxDurationSeconds is as many seconds as a time.Duration holds, about
// 292 years; more than that overflows and is refused.
const maxDurationSeconds = int64(math.MaxInt64 / time.Second)

// parseHistoryPaths reads the paths parameter: a comma separated list of
// path[:method][:parameter...][|sourceRef]. The method defaults to average,
// except for navigation.position whose default is first, as in the
// reference. Methods that need a parameter (sma, ema) and the
// middle_index method are not implemented and refused, as is the
// sourceRef filter, since gosk has no reliable mapping from a Signal K
// source reference to its connector column yet.
func parseHistoryPaths(s string) ([]historyPathSpec, error) {
	if strings.TrimSpace(s) == "" {
		return nil, historyRequestError("paths parameter is required and must be a string")
	}
	parts := strings.Split(s, ",")
	if len(parts) > HistoryMaxPaths {
		return nil, historyRequestError(fmt.Sprintf("at most %d paths are served in one request", HistoryMaxPaths))
	}
	result := make([]historyPathSpec, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, historyRequestError("paths parameter has an empty path")
		}
		if strings.Contains(part, "|") {
			return nil, historyRequestError("filtering on a source (path|sourceRef) is not supported: " + part)
		}
		fields := strings.Split(part, ":")
		spec := historyPathSpec{Path: fields[0]}
		if !historyPathPattern.MatchString(spec.Path) {
			return nil, historyRequestError("invalid path: " + spec.Path)
		}
		switch {
		case len(fields) >= 2 && fields[1] != "":
			spec.Method = fields[1]
		case spec.Path == "navigation.position":
			spec.Method = "first"
		default:
			spec.Method = "average"
		}
		if historyUnsupportedMethods[spec.Method] {
			return nil, historyRequestError("method " + spec.Method + " is not supported")
		}
		if !historyMethods[spec.Method] {
			return nil, historyRequestError("unknown method " + spec.Method + " for path " + spec.Path)
		}
		if len(fields) > 2 && strings.Trim(strings.Join(fields[2:], ""), ":") != "" {
			return nil, historyRequestError("method " + spec.Method + " takes no parameter")
		}
		result = append(result, spec)
	}
	return result, nil
}

// parseHistoryResolution reads the resolution parameter: a whole number
// of seconds or a time expression such as 10s, 1m, 1h, 1d. Absent, the
// range is divided into about a thousand whole-second buckets. The
// reference accepts fractional seconds too; here they are refused, since
// the bucket count below is done on a whole-second grid and a request a
// chart makes has no use for them.
func parseHistoryResolution(s string, from, to time.Time) (time.Duration, error) {
	invalid := historyRequestError("resolution parameter must be a whole number of seconds or a time expression like '1s', '1m', '1h', '1d'")
	if s == "" {
		seconds := math.Ceil(to.Sub(from).Seconds() / 1000)
		if seconds < 1 {
			seconds = 1
		}
		return min(time.Duration(seconds)*time.Second, HistoryMaxResolution), nil
	}
	var n int64
	unit := time.Second
	if m := historyResolutionPattern.FindStringSubmatch(s); m != nil {
		var err error
		if n, err = strconv.ParseInt(m[1], 10, 64); err != nil {
			return 0, invalid
		}
		unit = map[string]time.Duration{"s": time.Second, "m": time.Minute, "h": time.Hour, "d": 24 * time.Hour}[m[2]]
	} else {
		var err error
		if n, err = strconv.ParseInt(s, 10, 64); err != nil {
			return 0, invalid
		}
	}
	if n <= 0 {
		return 0, invalid
	}
	if n > int64(HistoryMaxResolution/unit) {
		return 0, historyRequestError(fmt.Sprintf("resolution parameter must be at most %s", HistoryMaxResolution))
	}
	return time.Duration(n) * unit, nil
}

// countTimeBuckets is how many time_bucket values an inclusive range can
// produce at resolution: the buckets are aligned to the TimescaleDB epoch,
// so the first one may start before from and a range just over n
// resolutions touches n+2 of them.
func countTimeBuckets(from, to time.Time, resolution time.Duration) int {
	first := alignTimeBucket(from, resolution)
	return int(to.Sub(first)/resolution) + 1
}

func alignTimeBucket(t time.Time, resolution time.Duration) time.Time {
	sinceEpoch := t.Unix() - timeBucketEpoch
	seconds := int64(resolution / time.Second)
	offset := sinceEpoch % seconds
	if offset < 0 {
		offset += seconds
	}
	return time.Unix(t.Unix()-offset, 0).UTC()
}

// historyRows lays the buckets out as the API's data rows: one row per
// bucket timestamp, the cells in the order of specs, null where a path
// has no value for that method in that bucket. A row with nothing in it
// is left out. buckets must be ordered by time, as ReadHistoryBuckets
// returns them.
func historyRows(specs []historyPathSpec, buckets []database.HistoryBucket) [][]interface{} {
	rows := make([][]interface{}, 0)
	var row []interface{}
	var rowTime time.Time
	filled := false
	flush := func() {
		if filled {
			rows = append(rows, row)
		}
		row, filled = nil, false
	}
	for _, b := range buckets {
		if row == nil || !b.Bucket.Equal(rowTime) {
			flush()
			rowTime = b.Bucket
			row = make([]interface{}, len(specs)+1)
			row[0] = formatHistoryTime(b.Bucket)
		}
		for i, spec := range specs {
			if spec.Path != b.Path {
				continue
			}
			if cell := historyCell(spec, b); cell != nil {
				row[i+1] = cell
				filled = true
			}
		}
	}
	flush()
	return rows
}

// historyCell is the value of one bucket for one spec, or nil.
func historyCell(spec historyPathSpec, b database.HistoryBucket) interface{} {
	switch spec.Method {
	case "average":
		if angular, mean := circularMean(spec.Path, b); angular {
			return floatCell(mean)
		}
		return floatCell(b.Average)
	case "min":
		return floatCell(b.Min)
	case "max":
		return floatCell(b.Max)
	case "mid":
		if b.Min == nil || b.Max == nil {
			return nil
		}
		return (*b.Min + *b.Max) / 2
	case "first":
		return historyValueCell(spec.Path, b.First)
	case "last":
		return historyValueCell(spec.Path, b.Last)
	}
	return nil
}

func floatCell(f *float64) interface{} {
	if f == nil || math.IsNaN(*f) || math.IsInf(*f, 0) {
		return nil
	}
	return *f
}

// circularMean says whether path is an angle and, if so, gives the mean
// direction of its samples from their averaged sine and cosine, in the
// path's convention. The mean is nil for a bucket without numeric samples
// and for samples that cancel out: opposite headings have no mean
// direction, and the plain average would be a direction nobody steered.
func circularMean(path string, b database.HistoryBucket) (angular bool, mean *float64) {
	leaf := path[strings.LastIndex(path, ".")+1:]
	fullCircle, signed := historyFullCircleLeaves[leaf], historySignedAngleLeaves[leaf]
	if !fullCircle && !signed {
		return false, nil
	}
	if b.AverageSin == nil || b.AverageCos == nil {
		return true, nil
	}
	if math.Hypot(*b.AverageSin, *b.AverageCos) < 1e-9 {
		return true, nil
	}
	direction := math.Atan2(*b.AverageSin, *b.AverageCos)
	if fullCircle {
		if direction < 0 {
			direction += 2 * math.Pi
		}
		// A mean a rounding error below north comes out just under 2pi,
		// which a chart would draw as a spike to 360 degrees.
		if 2*math.Pi-direction < 1e-9 {
			direction = 0
		}
	}
	return true, &direction
}

// historyValueCell is a stored sample as the API shows it: a position as
// [longitude, latitude] (the reference API's shape; it has no altitude),
// null for a position missing either, anything else as stored.
func historyValueCell(path string, value interface{}) interface{} {
	if path != "navigation.position" {
		return value
	}
	position, ok := value.(map[string]interface{})
	if !ok {
		return nil
	}
	longitude, okLon := position["longitude"].(float64)
	latitude, okLat := position["latitude"].(float64)
	if !okLon || !okLat {
		return nil
	}
	return []float64{longitude, latitude}
}

// formatHistoryTime writes a bucket timestamp the way the reference does,
// with milliseconds. Buckets are whole seconds (see parseHistoryResolution)
// so nothing is lost; the range echoes the request at its own precision.
func formatHistoryTime(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}
