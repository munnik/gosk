package writer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/munnik/gosk/database"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// fakeHistory records what the handler asked for and answers with what the
// spec put in it.
type fakeHistory struct {
	selfContext, vesselContext string
	paths                      []string
	from, to                   time.Time
	resolution                 time.Duration
	buckets                    []database.HistoryBucket
	pathList, contextList      []string
	err                        error
	calls                      int
}

func (f *fakeHistory) ReadHistoryBuckets(ctx context.Context, selfContext, vesselContext string, paths []string, from, to time.Time, resolution time.Duration) ([]database.HistoryBucket, error) {
	f.calls++
	f.selfContext, f.vesselContext, f.paths, f.from, f.to, f.resolution = selfContext, vesselContext, paths, from, to, resolution
	return f.buckets, f.err
}

func (f *fakeHistory) ReadHistoryPaths(ctx context.Context, vesselContext string, from, to time.Time) ([]string, error) {
	f.calls++
	f.vesselContext, f.from, f.to = vesselContext, from, to
	return f.pathList, f.err
}

func (f *fakeHistory) ReadHistoryContexts(ctx context.Context, from, to time.Time) ([]string, error) {
	f.calls++
	f.from, f.to = from, to
	return f.contextList, f.err
}

func f64(f float64) *float64 { return &f }

var _ = Describe("SignalK history API", func() {
	const self = "vessels.urn:mrn:imo:mmsi:244770688"
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	var (
		fake    *fakeHistory
		handler *historyHandler
	)

	BeforeEach(func() {
		fake = &fakeHistory{}
		handler = newHistoryHandler(self, fake)
		handler.now = func() time.Time { return now }
	})

	get := func(url string) (*http.Response, map[string]interface{}) {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, url, nil))
		response := recorder.Result()
		body, _ := io.ReadAll(response.Body)
		var decoded map[string]interface{}
		if len(body) > 0 && body[0] == '{' {
			Expect(json.Unmarshal(body, &decoded)).To(Succeed())
		}
		return response, decoded
	}

	expectBadRequest := func(url string, message string) {
		calls := fake.calls
		response, body := get(url)
		ExpectWithOffset(1, response.StatusCode).To(Equal(http.StatusBadRequest), url)
		ExpectWithOffset(1, body["error"]).To(ContainSubstring(message), url)
		ExpectWithOffset(1, fake.calls).To(Equal(calls), "the database must not be asked for an invalid request")
	}

	Describe("routing", func() {
		It("serves the same endpoints under both mount points", func() {
			for _, prefix := range []string{SignalKHistoryV1Path, SignalKHistoryV2Path} {
				response, _ := get(prefix + "contexts?from=2026-12-02T10:00:00Z&to=2026-12-02T11:00:00Z")
				Expect(response.StatusCode).To(Equal(http.StatusOK), prefix)
				Expect(response.Header.Get("Content-Type")).To(Equal("application/json"))
			}
			Expect(fake.calls).To(Equal(2))
		})

		It("answers 404 for an unknown endpoint", func() {
			response, _ := get(SignalKHistoryV1Path + "snapshots?from=2026-12-02T10:00:00Z")
			Expect(response.StatusCode).To(Equal(http.StatusNotFound))
		})

		It("answers 405 for anything but GET", func() {
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, SignalKHistoryV1Path+"values", nil))
			Expect(recorder.Code).To(Equal(http.StatusMethodNotAllowed))
			Expect(recorder.Header().Get("Allow")).To(Equal("GET"))
		})

		It("refuses a provider other than gosk", func() {
			expectBadRequest(SignalKHistoryV1Path+"contexts?from=2026-12-02T10:00:00Z&provider=influx", "Requested provider not found! (influx)")
			expectBadRequest(SignalKHistoryV1Path+"values?paths=a.b&from=2026-12-02T10:00:00Z&sourcePolicy=all", "sourcePolicy parameter is not supported")
			response, _ := get(SignalKHistoryV1Path + "contexts?from=2026-12-02T10:00:00Z&provider=gosk")
			Expect(response.StatusCode).To(Equal(http.StatusOK))
		})
	})

	Describe("time range", func() {
		values := SignalKHistoryV1Path + "values?paths=navigation.speedOverGround&resolution=1h&"

		It("takes from and to, both inclusive, in UTC, at the precision given", func() {
			response, body := get(values + "from=2026-12-02T10:00:00.1234567%2B01:00&to=2026-12-02T11:00:00Z")
			Expect(response.StatusCode).To(Equal(http.StatusOK))
			Expect(body["range"]).To(Equal(map[string]interface{}{"from": "2026-12-02T09:00:00.1234567Z", "to": "2026-12-02T11:00:00Z"}))
			Expect(fake.from).To(Equal(time.Date(2026, 12, 2, 9, 0, 0, 123456700, time.UTC)))

			response, _ = get(values + "from=2026-12-02T10:00:00%2B01:00&to=2026-12-02T11:00:00Z")
			Expect(response.StatusCode).To(Equal(http.StatusOK))
			Expect(fake.from).To(Equal(time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)))
			Expect(fake.to).To(Equal(time.Date(2026, 12, 2, 11, 0, 0, 0, time.UTC)))
		})

		It("takes from and a duration in seconds", func() {
			response, _ := get(values + "from=2026-12-02T10:00:00Z&duration=900")
			Expect(response.StatusCode).To(Equal(http.StatusOK))
			Expect(fake.to).To(Equal(time.Date(2026, 12, 2, 10, 15, 0, 0, time.UTC)))
		})

		It("takes to and an ISO 8601 duration", func() {
			response, _ := get(values + "to=2026-12-02T10:00:00Z&duration=PT1H30M")
			Expect(response.StatusCode).To(Equal(http.StatusOK))
			Expect(fake.from).To(Equal(time.Date(2026, 12, 2, 8, 30, 0, 0, time.UTC)))
			response, _ = get(values + "to=2026-12-02T10:00:00Z&duration=P1W")
			Expect(response.StatusCode).To(Equal(http.StatusOK))
			Expect(fake.from).To(Equal(time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)))
		})

		It("ends now when only from, or only a duration, is given", func() {
			response, _ := get(values + "from=2026-12-02T10:00:00Z")
			Expect(response.StatusCode).To(Equal(http.StatusOK))
			Expect(fake.to).To(Equal(now))
			response, _ = get(values + "duration=P1D")
			Expect(response.StatusCode).To(Equal(http.StatusOK))
			Expect(fake.from).To(Equal(now.Add(-24 * time.Hour)))
			Expect(fake.to).To(Equal(now))
		})

		It("refuses the combinations the reference refuses", func() {
			expectBadRequest(values+"to=2026-12-02T10:00:00Z", "Either from or duration parameter is required")
			expectBadRequest(values+"from=2026-12-02T09:00:00Z&to=2026-12-02T10:00:00Z&duration=60", "Cannot specify all of from, to, and duration")
			expectBadRequest(values+"from=2026-12-02T10:00:00Z&to=2026-12-02T10:00:00Z", "from parameter must be before to parameter")
			expectBadRequest(values+"from=yesterday", "from parameter must be a valid ISO 8601 timestamp")
			expectBadRequest(values+"from=2026-12-02T10:00:00Z&to=noon", "to parameter must be a valid ISO 8601 timestamp")
			expectBadRequest(values+"from=2026-12-02T10:00:00Z&duration=P1M", "duration parameter must be an ISO 8601 duration")
			expectBadRequest(values+"from=2026-12-02T10:00:00Z&duration=-5", "duration parameter must be an ISO 8601 duration")
			// more seconds than a time.Duration holds, in both notations
			expectBadRequest(values+"from=2026-12-02T10:00:00Z&duration=99999999999999", "duration parameter must be an ISO 8601 duration")
			expectBadRequest(values+"from=2026-12-02T10:00:00Z&duration=P99999999999W", "duration parameter must be an ISO 8601 duration")
		})
	})

	Describe("values", func() {
		const range1h = "from=2026-12-02T10:00:00Z&to=2026-12-02T11:00:00Z"
		values := SignalKHistoryV1Path + "values?" + range1h + "&"

		It("resolves the self aliases and passes other contexts through", func() {
			for _, c := range []string{"", "&context=self", "&context=vessels.self"} {
				response, body := get(values + "paths=navigation.speedOverGround&resolution=60" + c)
				Expect(response.StatusCode).To(Equal(http.StatusOK))
				Expect(fake.vesselContext).To(Equal(self))
				Expect(fake.selfContext).To(Equal(self))
				Expect(body["context"]).To(Equal(self))
			}
			response, body := get(values + "paths=navigation.speedOverGround&resolution=60&context=vessels.urn:mrn:imo:mmsi:123456789")
			Expect(response.StatusCode).To(Equal(http.StatusOK))
			Expect(fake.vesselContext).To(Equal("vessels.urn:mrn:imo:mmsi:123456789"))
			Expect(body["context"]).To(Equal("vessels.urn:mrn:imo:mmsi:123456789"))
		})

		It("parses the paths grammar and asks the database each path once", func() {
			response, body := get(values + "resolution=60&paths=navigation.speedOverGround,navigation.speedOverGround:max,%20navigation.position,navigation.position:last,navigation.state:last,a.b:mid")
			Expect(response.StatusCode).To(Equal(http.StatusOK))
			Expect(fake.paths).To(Equal([]string{"navigation.speedOverGround", "navigation.position", "navigation.state", "a.b"}))
			Expect(body["values"]).To(Equal([]interface{}{
				map[string]interface{}{"path": "navigation.speedOverGround", "method": "average"},
				map[string]interface{}{"path": "navigation.speedOverGround", "method": "max"},
				map[string]interface{}{"path": "navigation.position", "method": "first"},
				map[string]interface{}{"path": "navigation.position", "method": "last"},
				map[string]interface{}{"path": "navigation.state", "method": "last"},
				map[string]interface{}{"path": "a.b", "method": "mid"},
			}))
		})

		It("refuses what it does not support instead of approximating it", func() {
			expectBadRequest(values+"resolution=60", "paths parameter is required")
			expectBadRequest(values+"resolution=60&paths=a.b,,c.d", "empty path")
			expectBadRequest(values+"resolution=60&paths=navigation.speedOverGround:sma:5", "method sma is not supported")
			expectBadRequest(values+"resolution=60&paths=navigation.speedOverGround:ema", "method ema is not supported")
			expectBadRequest(values+"resolution=60&paths=navigation.speedOverGround:middle_index", "method middle_index is not supported")
			expectBadRequest(values+"resolution=60&paths=navigation.speedOverGround:median", "unknown method median")
			expectBadRequest(values+"resolution=60&paths=navigation.speedOverGround:max:5", "takes no parameter")
			expectBadRequest(values+"resolution=60&paths=navigation.speedOverGround%7Cn2k.can0.115", "filtering on a source")
			expectBadRequest(values+"resolution=60&paths=navigation.speed%20over%20ground", "invalid path")
			expectBadRequest(values+"resolution=60&paths=a.b%3Bdrop", "invalid path")
			many := ""
			for i := 0; i <= HistoryMaxPaths; i++ {
				many += fmt.Sprintf(",p%d", i)
			}
			expectBadRequest(values+"resolution=60&paths="+many[1:], "at most 50 paths")
		})

		It("reads the resolution as seconds or a time expression, and picks one when absent", func() {
			for input, expected := range map[string]time.Duration{"10": 10 * time.Second, "10s": 10 * time.Second, "1m": time.Minute, "1h": time.Hour, "1d": 24 * time.Hour} {
				response, _ := get(values + "paths=a.b&resolution=" + input)
				Expect(response.StatusCode).To(Equal(http.StatusOK), input)
				Expect(fake.resolution).To(Equal(expected), input)
			}
			// an hour in about a thousand buckets: 3.6 s, rounded up to 4 s
			response, _ := get(values + "paths=a.b")
			Expect(response.StatusCode).To(Equal(http.StatusOK))
			Expect(fake.resolution).To(Equal(4 * time.Second))
			// and never finer than a second
			response, _ = get(SignalKHistoryV1Path + "values?paths=a.b&from=2026-12-02T10:00:00Z&to=2026-12-02T10:00:10Z")
			Expect(response.StatusCode).To(Equal(http.StatusOK))
			Expect(fake.resolution).To(Equal(time.Second))

			expectBadRequest(values+"paths=a.b&resolution=0", "resolution parameter must be a whole number of seconds")
			expectBadRequest(values+"paths=a.b&resolution=1w", "resolution parameter must be a whole number of seconds")
			expectBadRequest(values+"paths=a.b&resolution=2.5", "resolution parameter must be a whole number of seconds")
			expectBadRequest(values+"paths=a.b&resolution=36028797018963968", "resolution parameter must be at most")
			expectBadRequest(values+"paths=a.b&resolution=400d", "resolution parameter must be at most")
			expectBadRequest(values+"paths=a.b&resolution=99999999999999999999", "resolution parameter must be a whole number of seconds")
		})

		It("refuses a range with more buckets than it serves", func() {
			// 7 days at 1 minute is 10080 buckets
			expectBadRequest(SignalKHistoryV1Path+"values?paths=a.b&duration=P7D&resolution=1m", "has 10081 buckets, at most 2000")
			// 2000 buckets exactly is fine - the range starts on a bucket boundary
			response, _ := get(SignalKHistoryV1Path + "values?paths=a.b&from=2026-12-02T10:00:00Z&to=2026-12-02T10:33:19Z&resolution=1")
			Expect(response.StatusCode).To(Equal(http.StatusOK))
			// counting the bucket the range starts in, and the one it ends in
			Expect(countTimeBuckets(time.Date(2026, 12, 2, 10, 0, 30, 0, time.UTC), time.Date(2026, 12, 2, 10, 2, 30, 0, time.UTC), time.Minute)).To(Equal(3))
			Expect(countTimeBuckets(time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC), time.Date(2026, 12, 2, 10, 2, 0, 0, time.UTC), time.Minute)).To(Equal(3))
			// TimescaleDB aligns buckets to Monday 2000-01-03, so a 1 hour
			// bucket starts on the hour and a 7 day one on a Monday
			Expect(alignTimeBucket(time.Date(2026, 12, 2, 10, 20, 0, 0, time.UTC), time.Hour)).To(Equal(time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)))
			Expect(alignTimeBucket(time.Date(2026, 12, 2, 10, 20, 0, 0, time.UTC), 7*24*time.Hour)).To(Equal(time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)))
		})

		It("lays the buckets out as rows in the order of the request", func() {
			t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
			t1 := t0.Add(time.Minute)
			t2 := t0.Add(2 * time.Minute)
			fake.buckets = []database.HistoryBucket{
				{Bucket: t0, Path: "navigation.position", First: map[string]interface{}{"latitude": 51.7, "longitude": 4.86, "altitude": 2.0}, Last: map[string]interface{}{"latitude": 51.8}},
				{Bucket: t0, Path: "navigation.speedOverGround", Average: f64(2.5), Min: f64(2), Max: f64(3), First: 2.0, Last: 3.0},
				{Bucket: t0, Path: "navigation.state", First: "moored", Last: "motoring"},
				// a bucket with only the string path: the numeric cells stay null
				{Bucket: t1, Path: "navigation.state", First: "motoring", Last: "motoring"},
				// a bucket in which the only requested methods have nothing: no row
				{Bucket: t2, Path: "navigation.position", First: "not a position"},
			}
			response, body := get(values + "resolution=60&paths=navigation.speedOverGround,navigation.speedOverGround:max,navigation.speedOverGround:mid,navigation.speedOverGround:min,navigation.position:last,navigation.position,navigation.state:last")
			Expect(response.StatusCode).To(Equal(http.StatusOK))
			Expect(body["range"]).To(Equal(map[string]interface{}{"from": "2026-12-02T10:00:00Z", "to": "2026-12-02T11:00:00Z"}))
			Expect(body["data"]).To(Equal([]interface{}{
				[]interface{}{"2026-12-02T10:00:00.000Z", 2.5, 3.0, 2.5, 2.0, nil, []interface{}{4.86, 51.7}, "motoring"},
				[]interface{}{"2026-12-02T10:01:00.000Z", nil, nil, nil, nil, nil, nil, "motoring"},
			}))
		})

		It("averages an angle as a circular mean in the path's convention", func() {
			t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
			// 350 and 10 degrees: the mean course is north, not 180
			sin350, cos350 := math.Sin(350*math.Pi/180), math.Cos(350*math.Pi/180)
			sin10, cos10 := math.Sin(10*math.Pi/180), math.Cos(10*math.Pi/180)
			fake.buckets = []database.HistoryBucket{
				{Bucket: t0, Path: "navigation.courseOverGroundTrue", Average: f64(math.Pi), AverageSin: f64((sin350 + sin10) / 2), AverageCos: f64((cos350 + cos10) / 2)},
				// 350 degrees alone: a course stays in [0, 2pi)
				{Bucket: t0, Path: "navigation.headingTrue", Average: f64(350 * math.Pi / 180), AverageSin: f64(sin350), AverageCos: f64(cos350)},
				// -10 degrees of apparent wind angle: a relative angle stays signed
				{Bucket: t0, Path: "environment.wind.angleApparent", Average: f64(-10 * math.Pi / 180), AverageSin: f64(-sin10), AverageCos: f64(cos10)},
				// opposite courses have no mean direction
				{Bucket: t0, Path: "navigation.courseOverGroundMagnetic", Average: f64(math.Pi / 2), AverageSin: f64(0), AverageCos: f64(1e-17)},
				// rate of turn is in rad/s and not an angle: the plain average
				{Bucket: t0, Path: "navigation.rateOfTurn", Average: f64(math.Pi), AverageSin: f64(0), AverageCos: f64(-1)},
			}
			response, body := get(values + "resolution=60&paths=navigation.courseOverGroundTrue,navigation.headingTrue,environment.wind.angleApparent,navigation.courseOverGroundMagnetic,navigation.rateOfTurn")
			Expect(response.StatusCode).To(Equal(http.StatusOK))
			row := body["data"].([]interface{})[0].([]interface{})
			Expect(row[1]).To(BeNumerically("~", 0, 1e-9))
			Expect(row[2]).To(BeNumerically("~", 350*math.Pi/180, 1e-9))
			Expect(row[3]).To(BeNumerically("~", -10*math.Pi/180, 1e-9))
			Expect(row[4]).To(BeNil())
			Expect(row[5]).To(Equal(math.Pi))
		})

		It("tells a timeout from a failure", func() {
			fake.err = database.ErrHistoryTimeout
			response, body := get(values + "resolution=60&paths=a.b")
			Expect(response.StatusCode).To(Equal(http.StatusGatewayTimeout))
			Expect(body["error"]).To(ContainSubstring("timed out"))

			fake.err = errors.New("connection refused")
			response, body = get(values + "resolution=60&paths=a.b")
			Expect(response.StatusCode).To(Equal(http.StatusInternalServerError))
			Expect(body["error"]).To(Equal("the history query failed"))
		})
	})

	Describe("paths and contexts", func() {
		It("lists the paths of one context, or of all of them", func() {
			fake.pathList = []string{"navigation.position", "navigation.speedOverGround"}
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, SignalKHistoryV2Path+"paths?from=2026-12-02T10:00:00Z&to=2026-12-02T11:00:00Z&context=vessels.self", nil))
			Expect(recorder.Code).To(Equal(http.StatusOK))
			Expect(recorder.Body.String()).To(MatchJSON(`["navigation.position","navigation.speedOverGround"]`))
			Expect(fake.vesselContext).To(Equal(self))

			handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, SignalKHistoryV2Path+"paths?from=2026-12-02T10:00:00Z", nil))
			Expect(fake.vesselContext).To(Equal(""))
			Expect(fake.to).To(Equal(now))
		})

		It("lists the contexts", func() {
			fake.contextList = []string{self}
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, SignalKHistoryV2Path+"contexts?duration=3600", nil))
			Expect(recorder.Code).To(Equal(http.StatusOK))
			Expect(recorder.Body.String()).To(MatchJSON(fmt.Sprintf(`[%q]`, self)))
			Expect(fake.from).To(Equal(now.Add(-time.Hour)))
		})

		It("needs a time range too", func() {
			expectBadRequest(SignalKHistoryV2Path+"paths", "Either from or duration parameter is required")
			expectBadRequest(SignalKHistoryV2Path+"contexts", "Either from or duration parameter is required")
		})
	})
})
