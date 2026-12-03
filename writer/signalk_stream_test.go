package writer

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	"github.com/lxzan/gws"
	"github.com/munnik/gosk/config"
	"github.com/munnik/gosk/database"
	"github.com/munnik/gosk/message"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// wsClient is the client side of a stream connection in the tests: it
// keeps every text message it receives.
type wsClient struct {
	gws.BuiltinEventHandler
	mu       sync.Mutex
	messages []map[string]interface{}
}

func (c *wsClient) OnMessage(socket *gws.Conn, m *gws.Message) {
	defer m.Close()
	var decoded map[string]interface{}
	if err := json.Unmarshal(m.Bytes(), &decoded); err != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.messages = append(c.messages, decoded)
}

func (c *wsClient) received() []map[string]interface{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]map[string]interface{}(nil), c.messages...)
}

// paths are the paths of every delta value received so far, in order.
func (c *wsClient) paths() []string {
	result := make([]string, 0)
	for _, m := range c.received() {
		updates, _ := m["updates"].([]interface{})
		for _, u := range updates {
			values, _ := u.(map[string]interface{})["values"].([]interface{}) // nil for a meta delta
			for _, v := range values {
				result = append(result, v.(map[string]interface{})["path"].(string))
			}
		}
	}
	return result
}

var _ = Describe("SignalK stream over a socket", func() {
	const self = "vessels.urn:mrn:imo:mmsi:244000001"
	var (
		w      *SignalKWriter
		h      *Handler
		server *httptest.Server
	)
	source := *message.NewSource().WithLabel("GPS").WithType("NMEA0183")
	mapped := func(context, path string, value interface{}) *message.Mapped {
		return message.NewMapped().WithContext(context).WithOrigin(self).AddUpdate(
			message.NewUpdate().WithSource(source).WithTimestamp(time.Now()).AddValue(message.NewValue().WithPath(path).WithValue(value)))
	}

	BeforeEach(func() {
		w = &SignalKWriter{
			config: &config.SignalKConfig{SelfContext: self, Version: "test"},
			cache:  database.NewBigCache(&config.BigCacheConfig{LifeWindow: 60, HardMaxCacheSize: 8}),
		}
		h = NewHanlder(w)
		upgrader := gws.NewUpgrader(h, &gws.ServerOption{Recovery: gws.Recovery})
		mux := http.NewServeMux()
		mux.HandleFunc(SignalKWSPath, w.serveStream(upgrader))
		server = httptest.NewServer(mux)
		// what a client connecting later finds in the cache
		w.updateFullDataModel(mapped(self, "navigation.speedOverGround", 1.5))
	})
	AfterEach(func() {
		server.Close()
	})

	connect := func(query string) (*wsClient, *gws.Conn) {
		c := &wsClient{}
		socket, _, err := gws.NewClient(c, &gws.ClientOption{Addr: "ws" + strings.TrimPrefix(server.URL, "http") + SignalKWSPath + query})
		ExpectWithOffset(1, err).ShouldNot(HaveOccurred())
		go socket.ReadLoop()
		return c, socket
	}

	It("greets with the hello, then the cached values with their meta, then live values about self", func() {
		c, _ := connect("")
		Eventually(c.received).Should(HaveLen(3))
		hello := c.received()[0]
		Expect(hello["name"]).To(Equal("gosk"))
		Expect(hello["version"]).To(Equal(SignalKVersion))
		Expect(hello["self"]).To(Equal(self))
		Expect(hello["roles"]).To(Equal([]interface{}{"master", "main"}))
		Expect(hello["timestamp"]).NotTo(BeEmpty())
		Expect(c.received()[1]["updates"].([]interface{})[0].(map[string]interface{})).To(HaveKey("meta"), "the meta of the cached leaves")
		Expect(c.paths()).To(Equal([]string{"navigation.speedOverGround"}), "the cache")

		h.Broadcast(mapped("vessels.urn:mrn:imo:mmsi:244000002", "navigation.speedOverGround", 3.0))
		h.Broadcast(mapped(self, "navigation.courseOverGroundTrue", 1.0))
		Eventually(c.paths).Should(Equal([]string{"navigation.speedOverGround", "navigation.courseOverGroundTrue"}))
		received := c.received()
		delta := received[len(received)-1]
		Expect(received[len(received)-2]["updates"].([]interface{})[0].(map[string]interface{})).To(HaveKey("meta"), "the meta of the new leaf first")
		Expect(delta["context"]).To(Equal(self))
		update := delta["updates"].([]interface{})[0].(map[string]interface{})
		Expect(update["$source"]).To(Equal("GPS"))
		Expect(update["source"]).To(Equal(map[string]interface{}{"label": "GPS", "type": "NMEA0183"}))
		Expect(update["timestamp"]).NotTo(BeEmpty())
		Expect(update).NotTo(HaveKey("origin"))
	})

	It("honours subscribe=none and sendCachedValues=false, and subscribe messages", func() {
		c, socket := connect("?subscribe=none&sendCachedValues=false")
		Eventually(c.received).Should(HaveLen(1), "the hello only")
		h.Broadcast(mapped(self, "navigation.speedOverGround", 2.0))
		Consistently(c.received, "100ms").Should(HaveLen(1))

		Expect(socket.WriteString(`{"context":"vessels.self","subscribe":[{"path":"navigation.courseOverGroundTrue","policy":"instant"}]}`)).To(Succeed())
		// the subscribe is handled asynchronously: keep offering until it is
		Eventually(func() []string {
			h.Broadcast(mapped(self, "navigation.courseOverGroundTrue", 1.0))
			h.Broadcast(mapped(self, "navigation.speedOverGround", 2.0))
			return c.paths()
		}).Should(ContainElement("navigation.courseOverGroundTrue"))
		Expect(c.paths()).NotTo(ContainElement("navigation.speedOverGround"))

		Expect(socket.WriteString(`{"context":"*","unsubscribe":[{"path":"*"}]}`)).To(Succeed())
		Eventually(func() int {
			before := len(c.paths())
			h.Broadcast(mapped(self, "navigation.courseOverGroundTrue", 1.0))
			time.Sleep(20 * time.Millisecond)
			return len(c.paths()) - before
		}).Should(Equal(0))

		// a message that is not a request at all is ignored
		Expect(socket.WriteString(`not json`)).To(Succeed())
		Expect(socket.WriteString(`{"context":"vessels.self","updates":[{"values":[{"path":"a.b","value":1}]}]}`)).To(Succeed())
		Expect(socket.WriteString(`{"hello":"there"}`)).To(Succeed())
		Consistently(c.received, "50ms").Should(HaveLen(len(c.received())))
	})

	It("answers requests it cannot act on with the specification's envelope", func() {
		c, socket := connect("?subscribe=none&sendCachedValues=false")
		Eventually(c.received).Should(HaveLen(1))
		Expect(socket.WriteString(`{"requestId":"6b0e776f-811a-4b35-980e-b93405371bc5","context":"vessels.self","put":{"path":"steering.autopilot.target.headingTrue","value":1.52}}`)).To(Succeed())
		Eventually(c.received).Should(HaveLen(2))
		Expect(c.received()[1]).To(Equal(map[string]interface{}{
			"requestId": "6b0e776f-811a-4b35-980e-b93405371bc5", "state": "COMPLETED", "statusCode": 405.0, "result": 405.0,
			"message": "gosk only reports what the vessel's instruments say, it does not act on PUT requests",
		}))
		Expect(socket.WriteString(`{"requestId":"1234","login":{"username":"john","password":"doe"}}`)).To(Succeed())
		Eventually(c.received).Should(HaveLen(3))
		Expect(c.received()[2]["statusCode"]).To(Equal(501.0))
		Expect(c.received()[2]["result"]).To(Equal(501.0))
		Expect(socket.WriteString(`{"requestId":"1234","query":true}`)).To(Succeed())
		Eventually(c.received).Should(HaveLen(4))
		Expect(c.received()[3]["statusCode"]).To(Equal(404.0))
		Expect(socket.WriteString(`{"logout":{"token":"x"}}`)).To(Succeed())
		Eventually(c.received).Should(HaveLen(5))
		Expect(c.received()[4]).NotTo(HaveKey("requestId"))
	})

	It("refuses streaming options it does not support", func() {
		for _, query := range []string{"?subscribe=some", "?sendCachedValues=maybe"} {
			response, err := http.Get(server.URL + SignalKWSPath + query)
			Expect(err).ShouldNot(HaveOccurred())
			Expect(response.StatusCode).To(Equal(http.StatusBadRequest), query)
			response.Body.Close()
		}
	})

	It("forgets a client that disconnects", func() {
		_, socket := connect("")
		Eventually(func() int { n := 0; h.clients.Range(func(string, *client) bool { n++; return true }); return n }).Should(Equal(1))
		socket.WriteClose(1000, nil)
		Eventually(func() int { n := 0; h.clients.Range(func(string, *client) bool { n++; return true }); return n }).Should(Equal(0))
	})
})
