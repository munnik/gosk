package database_test

import (
	"context"
	"encoding/json"
	"math"
	"time"

	"github.com/google/uuid"
	. "github.com/munnik/gosk/database"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("History", Ordered, func() {
	const (
		self  = "vessels.urn:mrn:imo:mmsi:244000001"
		other = "vessels.urn:mrn:imo:mmsi:244000002"
	)
	// t0 is on a 10 second boundary, so the buckets below are known.
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	degrees := func(d float64) float64 { return d * math.Pi / 180 }

	insert := func(table, origin, vesselContext, path string, at time.Time, value interface{}) {
		// pgx sends a Go string to a jsonb column as it is, which is not
		// JSON; the writer encodes every value first (see mappedInsert)
		encoded, err := json.Marshal(value)
		ExpectWithOffset(1, err).ShouldNot(HaveOccurred())
		_, err = db.GetConnection().Exec(context.Background(),
			`INSERT INTO "`+table+`" ("time", "connector", "type", "context", "path", "value", "uuid", "origin", "transfer_uuid") VALUES ($1, 'test', 'test', $2, $3, $4, $5, $6, $7)`,
			at, vesselContext, path, encoded, uuid.New(), origin, uuid.New())
		ExpectWithOffset(1, err).ShouldNot(HaveOccurred())
	}

	BeforeAll(func() {
		own := func(path string, at time.Time, value interface{}) {
			insert("mapped_data_matching_context", self, self, path, at, value)
		}
		// speed: a negative sample must count, the aggregates on the
		// servers lose those and this API exists to not do that
		own("navigation.speedOverGround", t0, 2.0)
		own("navigation.speedOverGround", t0.Add(5*time.Second), -4.0)
		own("navigation.speedOverGround", t0.Add(12*time.Second), 6.0)
		own("navigation.speedOverGround", t0.Add(20*time.Second), 8.0) // exactly at "to" below
		own("navigation.speedOverGround", t0.Add(21*time.Second), 100.0)
		// a course that wraps through north
		own("navigation.courseOverGroundTrue", t0, degrees(350))
		own("navigation.courseOverGroundTrue", t0.Add(5*time.Second), degrees(10))
		// objects and strings
		own("navigation.position", t0, map[string]interface{}{"latitude": 51.7, "longitude": 4.86})
		own("navigation.position", t0.Add(5*time.Second), map[string]interface{}{"latitude": 51.8, "longitude": 4.87, "altitude": 2.0})
		own("navigation.state", t0, "moored")
		own("navigation.state", t0.Add(5*time.Second), "motoring")
		// a bool and a JSON null: not numbers, no statistics
		own("notifications.connectors.AIS.connected", t0, true)
		own("notifications.test", t0, nil)

		// another vessel: her own readings (a central server has those in
		// matching_context) and what this vessel heard about her over AIS
		insert("mapped_data_matching_context", other, other, "navigation.speedOverGround", t0, 1.0)
		insert("mapped_data_other_context", self, other, "navigation.speedOverGround", t0.Add(5*time.Second), 3.0)
		insert("mapped_data_other_context", self, other, "navigation.courseOverGroundTrue", t0, 1.0)
	})

	AfterAll(func() {
		_, err := db.GetConnection().Exec(context.Background(), `TRUNCATE "mapped_data_matching_context", "mapped_data_other_context"`)
		Expect(err).ShouldNot(HaveOccurred())
	})

	byPath := func(buckets []HistoryBucket, path string) []HistoryBucket {
		result := make([]HistoryBucket, 0)
		for _, b := range buckets {
			if b.Path == path {
				result = append(result, b)
			}
		}
		return result
	}

	It("buckets the vessel's own samples, both ends of the range included", func() {
		buckets, err := db.ReadHistoryBuckets(context.Background(), self, self,
			[]string{"navigation.speedOverGround", "navigation.courseOverGroundTrue", "navigation.position", "navigation.state", "notifications.connectors.AIS.connected", "notifications.test", "never.sampled"},
			t0, t0.Add(20*time.Second), 10*time.Second)
		Expect(err).ShouldNot(HaveOccurred())

		speed := byPath(buckets, "navigation.speedOverGround")
		Expect(speed).To(HaveLen(3))
		Expect(speed[0].Bucket).To(BeTemporally("==", t0))
		Expect(*speed[0].Average).To(Equal(-1.0))
		Expect(*speed[0].Min).To(Equal(-4.0))
		Expect(*speed[0].Max).To(Equal(2.0))
		Expect(speed[0].First).To(Equal(2.0))
		Expect(speed[0].Last).To(Equal(-4.0))
		Expect(speed[1].Bucket).To(BeTemporally("==", t0.Add(10*time.Second)))
		Expect(*speed[1].Average).To(Equal(6.0))
		Expect(speed[2].Bucket).To(BeTemporally("==", t0.Add(20*time.Second)))
		Expect(*speed[2].Average).To(Equal(8.0), "the sample at 'to' belongs to the range, the one after it does not")

		course := byPath(buckets, "navigation.courseOverGroundTrue")
		Expect(course).To(HaveLen(1))
		Expect(*course[0].Average).To(BeNumerically("~", math.Pi, 1e-9), "the plain average, which is wrong for a course")
		Expect(math.Atan2(*course[0].AverageSin, *course[0].AverageCos)).To(BeNumerically("~", 0, 1e-9), "the circular mean, which is right")

		position := byPath(buckets, "navigation.position")
		Expect(position).To(HaveLen(1))
		Expect(position[0].Average).To(BeNil())
		Expect(position[0].First).To(Equal(map[string]interface{}{"latitude": 51.7, "longitude": 4.86}))
		Expect(position[0].Last).To(Equal(map[string]interface{}{"latitude": 51.8, "longitude": 4.87, "altitude": 2.0}))

		state := byPath(buckets, "navigation.state")
		Expect(state).To(HaveLen(1))
		Expect(state[0].First).To(Equal("moored"))
		Expect(state[0].Last).To(Equal("motoring"))

		Expect(byPath(buckets, "notifications.connectors.AIS.connected")[0].First).To(Equal(true))
		Expect(byPath(buckets, "notifications.test")[0].Last).To(BeNil())
		Expect(byPath(buckets, "never.sampled")).To(BeEmpty())

		// ordered by bucket, then path
		for i := 1; i < len(buckets); i++ {
			Expect(buckets[i-1].Bucket.After(buckets[i].Bucket)).To(BeFalse())
			if buckets[i-1].Bucket.Equal(buckets[i].Bucket) {
				Expect(buckets[i-1].Path < buckets[i].Path).To(BeTrue())
			}
		}
	})

	It("reads another vessel from both tables", func() {
		buckets, err := db.ReadHistoryBuckets(context.Background(), self, other,
			[]string{"navigation.speedOverGround", "navigation.courseOverGroundTrue"}, t0, t0.Add(time.Minute), time.Minute)
		Expect(err).ShouldNot(HaveOccurred())
		speed := byPath(buckets, "navigation.speedOverGround")
		Expect(speed).To(HaveLen(1))
		Expect(*speed[0].Average).To(Equal(2.0), "her own 1.0 and the 3.0 heard over AIS")
		Expect(byPath(buckets, "navigation.courseOverGroundTrue")).To(HaveLen(1))
	})

	It("lists paths and contexts in the range", func() {
		paths, err := db.ReadHistoryPaths(context.Background(), self, t0, t0.Add(time.Minute))
		Expect(err).ShouldNot(HaveOccurred())
		Expect(paths).To(Equal([]string{"navigation.courseOverGroundTrue", "navigation.position", "navigation.speedOverGround", "navigation.state", "notifications.connectors.AIS.connected", "notifications.test"}))

		paths, err = db.ReadHistoryPaths(context.Background(), other, t0, t0.Add(time.Minute))
		Expect(err).ShouldNot(HaveOccurred())
		Expect(paths).To(Equal([]string{"navigation.courseOverGroundTrue", "navigation.speedOverGround"}))

		paths, err = db.ReadHistoryPaths(context.Background(), "", t0.Add(time.Second), t0.Add(6*time.Second))
		Expect(err).ShouldNot(HaveOccurred())
		Expect(paths).To(Equal([]string{"navigation.courseOverGroundTrue", "navigation.position", "navigation.speedOverGround", "navigation.state"}))

		contexts, err := db.ReadHistoryContexts(context.Background(), t0, t0.Add(time.Minute))
		Expect(err).ShouldNot(HaveOccurred())
		Expect(contexts).To(Equal([]string{self, other}))

		contexts, err = db.ReadHistoryContexts(context.Background(), t0.Add(time.Hour), t0.Add(2*time.Hour))
		Expect(err).ShouldNot(HaveOccurred())
		Expect(contexts).To(BeEmpty())
	})

	It("gives up with the caller", func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := db.ReadHistoryBuckets(ctx, self, self, []string{"navigation.speedOverGround"}, t0, t0.Add(time.Minute), time.Minute)
		Expect(err).To(MatchError(ErrHistoryTimeout))

		ctx, cancel = context.WithTimeout(context.Background(), time.Millisecond)
		defer cancel()
		time.Sleep(2 * time.Millisecond)
		_, err = db.ReadHistoryContexts(ctx, t0, t0.Add(time.Minute))
		Expect(err).To(MatchError(ErrHistoryTimeout))
	})
})
