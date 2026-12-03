package writer

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/munnik/gosk/message"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// recorder is a sender that keeps what the scheduler sent.
type recorder struct {
	mu       sync.Mutex
	payloads [][]byte
	closed   string
	// hold keeps the write callbacks from completing, to play a client
	// that does not read.
	hold bool
	held []func(error)
}

func (r *recorder) send(payload []byte, done func(error)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.payloads = append(r.payloads, payload)
	if r.hold {
		r.held = append(r.held, done)
		return
	}
	go done(nil)
}

// release lets the held write callbacks complete, with err, and stops
// holding.
func (r *recorder) release(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hold = false
	for _, done := range r.held {
		go done(err)
	}
	r.held = nil
}

func (r *recorder) close(reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = reason
}

// values are the path/value pairs sent so far, in order, as "context path=value".
func (r *recorder) values() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	result := make([]string, 0)
	for _, p := range r.payloads {
		var d delta
		Expect(json.Unmarshal(p, &d)).To(Succeed())
		if len(d.Updates) > 0 && d.Updates[0].Values == nil {
			continue // a meta delta
		}
		for _, u := range d.Updates {
			for _, v := range u.Values {
				b, _ := json.Marshal(v.Value)
				result = append(result, d.Context+" "+v.Path+"="+string(b))
			}
		}
	}
	return result
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.payloads)
}

var _ = Describe("SignalK stream subscriptions", func() {
	const (
		self  = "vessels.urn:mrn:imo:mmsi:244000001"
		other = "vessels.urn:mrn:imo:mmsi:244000002"
	)
	source := *message.NewSource().WithLabel("GPS").WithType("NMEA0183")
	at := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	mapped := func(context, path string, value interface{}) *message.Mapped {
		return message.NewMapped().WithContext(context).WithOrigin(self).AddUpdate(
			message.NewUpdate().WithSource(source).WithTimestamp(at).AddValue(message.NewValue().WithPath(path).WithValue(value)))
	}
	request := func(text string) subscribeRequest {
		var r subscribeRequest
		Expect(json.Unmarshal([]byte(text), &r)).To(Succeed())
		return r
	}

	var (
		rec *recorder
		c   *client
	)
	start := func(mode string, cached func() []message.SingleValueMapped) {
		rec = &recorder{}
		c = newClient("test", self, rec, cached)
		go c.run(initialSubscriptions(mode, self))
	}
	AfterEach(func() {
		if c != nil {
			c.stop()
			c = nil
		}
	})

	Describe("matching", func() {
		It("matches paths segment by segment with wildcards", func() {
			Expect(matchPath("*", "navigation.position")).To(BeTrue())
			Expect(matchPath("*", "")).To(BeTrue(), "the empty path of static vessel data")
			Expect(matchPath("navigation.position", "navigation.position")).To(BeTrue())
			Expect(matchPath("navigation.position", "navigation.positionX")).To(BeFalse())
			Expect(matchPath("navigation.*", "navigation.position")).To(BeTrue())
			Expect(matchPath("navigation.*", "navigation.gnss.satellites")).To(BeTrue(), "a trailing * matches the rest")
			Expect(matchPath("navigation.*", "navigation")).To(BeFalse())
			Expect(matchPath("navigation.*", "propulsion.port.revolutions")).To(BeFalse())
			Expect(matchPath("propulsion.*.revolutions", "propulsion.port.revolutions")).To(BeTrue())
			Expect(matchPath("propulsion.*.revolutions", "propulsion.port.drive.revolutions")).To(BeFalse(), "a * in the middle is one segment")
			Expect(matchPath("propulsion.*.revolutions", "propulsion.port")).To(BeFalse())
		})

		It("matches contexts exactly or by wildcard", func() {
			Expect(matchContext("*", self)).To(BeTrue())
			Expect(matchContext("vessels.*", self)).To(BeTrue())
			Expect(matchContext("vessels.*", "aircraft.urn:mrn:x")).To(BeFalse())
			Expect(matchContext(self, self)).To(BeTrue())
			Expect(matchContext(self, other)).To(BeFalse())
		})
	})

	Describe("deltas", func() {
		It("writes the specification's delta and nothing of gosk's own", func() {
			s := *message.NewSource().WithLabel("GPS").WithType("NMEA0183")
			payloads := deltas([]message.SingleValueMapped{
				{Context: self, Origin: self, Source: s, Timestamp: at, Path: "navigation.speedOverGround", Value: 2.5},
				{Context: self, Origin: self, Source: s, Timestamp: at, Path: "", Value: message.VesselInfo{Name: strPtr("Lambert")}},
				{Context: other, Origin: self, Source: s, Timestamp: at, Path: "navigation.position", Value: message.Position{Latitude: f64(51.7), Longitude: f64(4.8)}},
			})
			Expect(payloads).To(HaveLen(2))
			Expect(payloads[0]).To(MatchJSON(`{"context":"vessels.urn:mrn:imo:mmsi:244000001","updates":[
				{"$source":"GPS","source":{"label":"GPS","type":"NMEA0183"},"timestamp":"2026-12-02T10:00:00Z","values":[{"path":"navigation.speedOverGround","value":2.5}]},
				{"$source":"GPS","source":{"label":"GPS","type":"NMEA0183"},"timestamp":"2026-12-02T10:00:00Z","values":[{"path":"","value":{"name":"Lambert"}}]}]}`))
			Expect(payloads[1]).To(MatchJSON(`{"context":"vessels.urn:mrn:imo:mmsi:244000002","updates":[
				{"$source":"GPS","source":{"label":"GPS","type":"NMEA0183"},"timestamp":"2026-12-02T10:00:00Z","values":[{"path":"navigation.position","value":{"latitude":51.7,"longitude":4.8}}]}]}`))
		})
	})

	Describe("the subscribe query parameter", func() {
		It("passes everything about self through by default", func() {
			start("", nil)
			c.offer(mapped(self, "navigation.speedOverGround", 1.0))
			c.offer(mapped(other, "navigation.speedOverGround", 2.0))
			c.offer(mapped(self, "navigation.speedOverGround", 3.0))
			Eventually(rec.values).Should(Equal([]string{self + " navigation.speedOverGround=1", self + " navigation.speedOverGround=3"}))
			Consistently(rec.values, "50ms").Should(HaveLen(2))
		})

		It("passes everything through for all", func() {
			start("all", nil)
			c.offer(mapped(self, "navigation.speedOverGround", 1.0))
			c.offer(mapped(other, "navigation.speedOverGround", 2.0))
			Eventually(rec.values).Should(Equal([]string{self + " navigation.speedOverGround=1", other + " navigation.speedOverGround=2"}))
		})

		It("sends nothing for none until the client subscribes", func() {
			start("none", nil)
			c.offer(mapped(self, "navigation.speedOverGround", 1.0))
			Consistently(rec.count, "50ms").Should(Equal(0))
			c.control(request(`{"context":"vessels.self","subscribe":[{"path":"navigation.*","policy":"instant"}]}`))
			c.offer(mapped(self, "navigation.speedOverGround", 2.0))
			c.offer(mapped(self, "propulsion.port.revolutions", 3.0))
			Eventually(rec.values).Should(Equal([]string{self + " navigation.speedOverGround=2"}))
		})
	})

	Describe("subscribe and unsubscribe messages", func() {
		It("unsubscribes everything with the wildcards, the default stream included", func() {
			start("self", nil)
			c.offer(mapped(self, "navigation.speedOverGround", 1.0))
			Eventually(rec.values).Should(HaveLen(1))
			c.control(request(`{"context":"*","unsubscribe":[{"path":"*"}]}`))
			c.offer(mapped(self, "navigation.speedOverGround", 2.0))
			Consistently(rec.values, "50ms").Should(HaveLen(1))
		})

		It("unsubscribes one subscription by its own patterns", func() {
			start("none", nil)
			c.control(request(`{"context":"vessels.self","subscribe":[{"path":"navigation.*","policy":"instant"},{"path":"propulsion.*","policy":"instant"}]}`))
			c.control(request(`{"context":"vessels.self","unsubscribe":[{"path":"navigation.*"}]}`))
			c.offer(mapped(self, "navigation.speedOverGround", 1.0))
			c.offer(mapped(self, "propulsion.port.revolutions", 2.0))
			Eventually(rec.values).Should(Equal([]string{self + " propulsion.port.revolutions=2"}))
		})

		It("ignores a subscription in a format other than delta, or with an unknown policy", func() {
			start("none", nil)
			c.control(request(`{"context":"vessels.self","subscribe":[{"path":"navigation.*","format":"full"},{"path":"propulsion.*","policy":"sometimes"},{"path":"environment.*","policy":"instant"}]}`))
			c.offer(mapped(self, "navigation.speedOverGround", 1.0))
			c.offer(mapped(self, "propulsion.port.revolutions", 2.0))
			c.offer(mapped(self, "environment.depth.belowTransducer", 3.0))
			Eventually(rec.values).Should(Equal([]string{self + " environment.depth.belowTransducer=3"}))
		})
	})

	// The timing of the policies is tested by driving the scheduler's
	// methods directly on a clock the test moves, so no spec depends on
	// how fast the machine running it happens to be.
	Describe("policies", func() {
		var fc *fakeClock
		sync := func(subscribe string) {
			rec = &recorder{}
			c = newClient("test", self, rec, nil)
			fc = &fakeClock{t: at}
			c.clock = fc
			c.subscriptions = initialSubscriptions("none", self)
			c.handleRequest(request(subscribe))
		}
		speed := func(v float64) *message.Mapped { return mapped(self, "navigation.speedOverGround", v) }

		It("holds back values that come faster than minPeriod, newest wins, and instant never repeats", func() {
			sync(`{"context":"vessels.self","subscribe":[{"path":"navigation.speedOverGround","policy":"instant","minPeriod":100}]}`)
			c.handleMessage(speed(1))
			Expect(rec.values()).To(HaveLen(1))
			fc.advance(30 * time.Millisecond)
			c.handleMessage(speed(2))
			c.handleMessage(speed(3))
			Expect(rec.values()).To(HaveLen(1))
			fc.advance(30 * time.Millisecond)
			c.handleDue()
			Expect(rec.values()).To(HaveLen(1), "not due yet")
			fc.advance(40 * time.Millisecond)
			c.handleDue()
			Expect(rec.values()).To(Equal([]string{self + " navigation.speedOverGround=1", self + " navigation.speedOverGround=3"}))
			fc.advance(time.Hour)
			c.handleDue()
			Expect(rec.values()).To(HaveLen(2))
		})

		It("repeats the last value every period for ideal when nothing new comes", func() {
			sync(`{"context":"vessels.self","subscribe":[{"path":"navigation.speedOverGround","period":1000}]}`)
			c.handleMessage(speed(1))
			Expect(rec.values()).To(HaveLen(1), "ideal is instant too")
			fc.advance(999 * time.Millisecond)
			c.handleDue()
			Expect(rec.values()).To(HaveLen(1))
			fc.advance(time.Millisecond)
			c.handleDue()
			Expect(rec.values()).To(HaveLen(2))
			fc.advance(500 * time.Millisecond)
			c.handleMessage(speed(2))
			Expect(rec.values()).To(HaveLen(3), "a new value goes at once")
			fc.advance(500 * time.Millisecond)
			c.handleDue()
			Expect(rec.values()).To(HaveLen(3), "and restarts the period")
			fc.advance(500 * time.Millisecond)
			c.handleDue()
			Expect(rec.values()[3]).To(Equal(self + " navigation.speedOverGround=2"))
		})

		It("sends on the beat only for fixed", func() {
			sync(`{"context":"vessels.self","subscribe":[{"path":"navigation.speedOverGround","policy":"fixed","period":1000}]}`)
			c.handleMessage(speed(1))
			c.handleMessage(speed(2))
			Expect(rec.values()).To(BeEmpty())
			fc.advance(time.Second)
			c.handleDue()
			Expect(rec.values()).To(Equal([]string{self + " navigation.speedOverGround=2"}))
			fc.advance(time.Second)
			c.handleDue()
			Expect(rec.values()).To(HaveLen(2), "the last value again")
		})

		It("combines the subscriptions that cover a path: at once for one, repeated for the other", func() {
			sync(`{"context":"vessels.self","subscribe":[{"path":"navigation.speedOverGround","policy":"fixed","period":1000},{"path":"navigation.*","policy":"instant"}]}`)
			c.handleMessage(speed(1))
			Expect(rec.values()).To(HaveLen(1), "instant wins the delivery")
			fc.advance(time.Second)
			c.handleDue()
			Expect(rec.values()).To(HaveLen(2), "fixed keeps its beat")
		})

		It("keeps the timing per source", func() {
			sync(`{"context":"vessels.self","subscribe":[{"path":"navigation.speedOverGround","policy":"instant","minPeriod":1000}]}`)
			c.handleMessage(speed(1))
			other := mapped(self, "navigation.speedOverGround", 2.0)
			other.Updates[0].Source.Label = "Radar"
			c.handleMessage(other)
			Expect(rec.values()).To(HaveLen(2), "another source is not throttled by the first")
		})

		It("repeats on time even while a value is held back by a longer minPeriod", func() {
			sync(`{"context":"vessels.self","subscribe":[{"path":"navigation.speedOverGround","policy":"ideal","period":1000,"minPeriod":10000}]}`)
			c.handleMessage(speed(1))
			fc.advance(100 * time.Millisecond)
			c.handleMessage(speed(2))
			Expect(rec.values()).To(HaveLen(1), "held back")
			fc.advance(900 * time.Millisecond)
			c.handleDue()
			Expect(rec.values()).To(Equal([]string{self + " navigation.speedOverGround=1", self + " navigation.speedOverGround=2"}), "the repeat sends the newest value")
		})

		It("reckons the deadlines again when the subscriptions change", func() {
			sync(`{"context":"vessels.self","subscribe":[{"path":"navigation.speedOverGround","policy":"instant","minPeriod":10000}]}`)
			c.handleMessage(speed(1))
			fc.advance(100 * time.Millisecond)
			c.handleMessage(speed(2))
			Expect(rec.values()).To(HaveLen(1), "held back for ten seconds")
			// a second, eager subscription on the same path lets it go now
			c.handleRequest(request(`{"context":"vessels.self","subscribe":[{"path":"navigation.speedOverGround","policy":"instant"}]}`))
			Expect(rec.values()).To(HaveLen(2), "sent at once, and nothing is remembered")
			Expect(c.states).To(BeEmpty())
			c.handleMessage(speed(3))
			Expect(rec.values()).To(HaveLen(3))
			Expect(c.states).To(BeEmpty())

			// and taking the long minPeriod away by unsubscribing lets a held value go on the next look
			c.handleRequest(request(`{"context":"*","unsubscribe":[{"path":"*"}]}`))
			c.handleRequest(request(`{"context":"vessels.self","subscribe":[{"path":"navigation.speedOverGround","policy":"instant","minPeriod":10000},{"path":"navigation.speedOverGround","policy":"ideal","period":500,"minPeriod":10000}]}`))
			c.handleMessage(speed(4))
			fc.advance(100 * time.Millisecond)
			c.handleMessage(speed(5))
			Expect(rec.values()).To(HaveLen(4))
			c.handleRequest(request(`{"context":"vessels.self","unsubscribe":[{"path":"navigation.speedOverGround"}]}`))
			Expect(c.states).To(BeEmpty(), "both subscriptions had this very path")
		})

		It("refuses a period it cannot keep", func() {
			sync(`{"context":"vessels.self","subscribe":[{"path":"navigation.speedOverGround","period":0.0001},{"path":"navigation.courseOverGroundTrue","minPeriod":-5},{"path":"navigation.headingTrue","period":1e12},{"path":"navigation.position","period":1000.0,"policy":"instant"}]}`)
			Expect(c.subscriptions).To(HaveLen(1))
			Expect(c.subscriptions[0].path).To(Equal("navigation.position"))
			Expect(c.subscriptions[0].period).To(Equal(time.Second))
		})

		It("schedules the first repeat when a subscription with a period is added", func() {
			sync(`{"context":"vessels.self","subscribe":[{"path":"navigation.speedOverGround","policy":"instant","minPeriod":10}]}`)
			c.handleMessage(speed(1))
			c.handleRequest(request(`{"context":"vessels.self","subscribe":[{"path":"navigation.speedOverGround","period":1000}]}`))
			fc.advance(time.Second)
			c.handleDue()
			Expect(rec.values()).To(HaveLen(2))
			c.handleRequest(request(`{"context":"*","unsubscribe":[{"path":"*"}]}`))
			Expect(c.states).To(BeEmpty())
		})

		It("forgets idle paths, and a plain pass-through keeps no state at all", func() {
			sync(`{"context":"vessels.self","subscribe":[{"path":"navigation.courseOverGroundTrue","policy":"instant"},{"path":"navigation.speedOverGround","policy":"instant","minPeriod":10}]}`)
			c.handleMessage(mapped(self, "navigation.courseOverGroundTrue", 1.0))
			Expect(c.states).To(BeEmpty())
			c.handleMessage(speed(1))
			Expect(c.states).To(HaveLen(1))
			fc.advance(sweepInterval)
			c.sweep(fc.now())
			Expect(c.states).To(BeEmpty())
		})
	})

	Describe("cached values", func() {
		cached := func() []message.SingleValueMapped {
			return []message.SingleValueMapped{
				{Context: self, Origin: self, Source: source, Timestamp: at, Path: "navigation.speedOverGround", Value: 1.5},
				{Context: self, Origin: self, Source: source, Timestamp: at, Path: "propulsion.port.revolutions", Value: 20.0},
				{Context: other, Origin: self, Source: source, Timestamp: at, Path: "navigation.speedOverGround", Value: 7.0},
			}
		}

		It("sends the current values of the default stream on connect, their meta first", func() {
			start("self", cached)
			Eventually(rec.values).Should(ConsistOf(self+" navigation.speedOverGround=1.5", self+" propulsion.port.revolutions=20"))
			Expect(rec.count()).To(Equal(2), "the meta delta and the values delta")
			var meta map[string]interface{}
			rec.mu.Lock()
			first := rec.payloads[0]
			rec.mu.Unlock()
			Expect(json.Unmarshal(first, &meta)).To(Succeed())
			Expect(meta["context"]).To(Equal(self))
			update := meta["updates"].([]interface{})[0].(map[string]interface{})
			Expect(update["timestamp"]).NotTo(BeEmpty())
			Expect(update["meta"]).To(ConsistOf(
				map[string]interface{}{"path": "navigation.speedOverGround", "value": map[string]interface{}{"units": "m/s", "description": "Vessel speed over ground. If converting from AIS 'HIGH' value, set to 102.2 (Ais max value) and add warning in notifications"}},
				map[string]interface{}{"path": "propulsion.port.revolutions", "value": map[string]interface{}{"units": "Hz", "description": "Engine revolutions (x60 for RPM)"}},
			))
		})

		It("sends the current values a subscription covers when it is made", func() {
			start("none", cached)
			Consistently(rec.count, "50ms").Should(Equal(0))
			c.control(request(`{"context":"vessels.*","subscribe":[{"path":"navigation.*","policy":"instant"}]}`))
			Eventually(rec.values).Should(ConsistOf(self+" navigation.speedOverGround=1.5", other+" navigation.speedOverGround=7"))
		})

		It("sends nothing when the client turned it off", func() {
			start("self", nil)
			Consistently(rec.count, "50ms").Should(Equal(0))
		})

		It("sends the meta of a leaf before its first value, whether cached or live, and once", func() {
			start("self", nil)
			c.offer(mapped(self, "navigation.speedOverGround", 1.0))
			c.offer(mapped(self, "navigation.speedOverGround", 2.0))
			c.offer(mapped(self, "notifications.connectors.AIS.connected", true))
			Eventually(rec.values).Should(HaveLen(3))
			Expect(rec.count()).To(Equal(4), "one meta delta, three value deltas")
			var meta map[string]interface{}
			rec.mu.Lock()
			first := rec.payloads[0]
			rec.mu.Unlock()
			Expect(json.Unmarshal(first, &meta)).To(Succeed())
			Expect(meta["updates"].([]interface{})[0].(map[string]interface{})["meta"]).To(HaveLen(1))
		})

		It("forgets which meta it sent past maxMetaSent leaves, and sends it again", func() {
			start("all", nil)
			target := func(i int) string { return fmt.Sprintf("vessels.urn:mrn:imo:mmsi:2440%05d", i) }
			for i := 0; i < maxMetaSent; i++ {
				c.offer(mapped(target(i), "navigation.speedOverGround", 1.0))
				if i%256 == 255 {
					// the inbox is shorter than this; let the scheduler catch up
					Eventually(rec.values).Should(HaveLen(i + 1))
				}
			}
			Eventually(rec.values).Should(HaveLen(maxMetaSent))
			Expect(rec.count()).To(Equal(2*maxMetaSent), "a meta delta per leaf")
			c.offer(mapped(target(0), "navigation.speedOverGround", 2.0))
			Eventually(rec.values).Should(HaveLen(maxMetaSent + 1))
			Expect(rec.count()).To(Equal(2*maxMetaSent+1), "a known leaf, no meta")
			c.offer(mapped(target(maxMetaSent), "navigation.speedOverGround", 1.0))
			Eventually(rec.values).Should(HaveLen(maxMetaSent + 2))
			Expect(rec.count()).To(Equal(2*maxMetaSent+3), "a new leaf past the cap: meta, and the memory starts over")
			c.offer(mapped(target(0), "navigation.speedOverGround", 3.0))
			Eventually(rec.values).Should(HaveLen(maxMetaSent + 3))
			Expect(rec.count()).To(Equal(2*maxMetaSent+5), "the forgotten leaf gets its meta again")
		})
	})

	It("waits for a client that does not read, and goes on when it does", func() {
		rec = &recorder{hold: true}
		c = newClient("test", self, rec, nil)
		go c.run(initialSubscriptions("self", self))
		extra := 10
		for i := 0; i < maxPendingWrites+extra; i++ {
			c.offer(mapped(self, "navigation.speedOverGround", float64(i)))
		}
		Eventually(rec.count).Should(Equal(maxPendingWrites), "the meta frame and the first values; then the scheduler waits")
		Consistently(rec.count, 100*time.Millisecond).Should(Equal(maxPendingWrites))
		Expect(rec.closed).To(BeEmpty(), "not closed: the socket's deadline decides that")
		rec.release(nil)
		Eventually(rec.count).Should(Equal(maxPendingWrites+extra+1), "every value and the one meta frame")
		Expect(c.done).NotTo(BeClosed())
	})

	It("stops when a write fails", func() {
		rec = &recorder{hold: true}
		c = newClient("test", self, rec, nil)
		go c.run(initialSubscriptions("self", self))
		c.offer(mapped(self, "navigation.speedOverGround", 1.0))
		Eventually(rec.count).Should(Equal(2))
		rec.release(errors.New("broken pipe"))
		Eventually(c.done).Should(BeClosed())
	})
})

func strPtr(s string) *string { return &s }

// fakeClock is a clock the tests move by hand.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// newTimer is never waited on by the tests, which call the scheduler's
// methods directly; it exists to satisfy the interface.
func (c *fakeClock) newTimer(d time.Duration) timer { return realClock{}.newTimer(time.Hour) }
