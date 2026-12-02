package writer

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/munnik/gosk/config"
	"github.com/munnik/gosk/database"
	"github.com/munnik/gosk/message"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("SignalK REST API", func() {
	const self = "vessels.urn:mrn:imo:mmsi:244000001"
	const other = "vessels.urn:mrn:imo:mmsi:244000002"
	at := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	var (
		w  *SignalKWriter
		ts *httptest.Server
	)
	mapped := func(context, path string, label string, value interface{}) *message.Mapped {
		return message.NewMapped().WithContext(context).WithOrigin(self).AddUpdate(
			message.NewUpdate().WithSource(*message.NewSource().WithLabel(label).WithType("NMEA0183")).WithTimestamp(at).AddValue(message.NewValue().WithPath(path).WithValue(value)))
	}

	BeforeEach(func() {
		w = &SignalKWriter{
			config: &config.SignalKConfig{SelfContext: self, Version: "0.42"},
			cache:  database.NewBigCache(&config.BigCacheConfig{LifeWindow: 60, HardMaxCacheSize: 8}),
		}
		mux := http.NewServeMux()
		mux.HandleFunc(SignalKEndpointsPath, w.serveEndpoints)
		mux.HandleFunc(SignalKHTTPPath, w.serveFullDataModel)
		mux.HandleFunc("/signalk/v1/api", w.serveFullDataModel)
		mux.HandleFunc(SignalKAuthPath, serveAuth)
		mux.HandleFunc(SignalKSnapshotPath+"/", serveNotImplemented)
		mux.HandleFunc(SignalKPlaybackPath, serveNotImplemented)
		ts = httptest.NewServer(mux)

		w.updateFullDataModel(mapped(self, "navigation.speedOverGround", "GPS", 2.5))
		w.updateFullDataModel(mapped(self, "navigation.position", "GPS", message.Position{Latitude: f64(51.7), Longitude: f64(4.8)}))
		w.updateFullDataModel(mapped(self, "propulsion.port.revolutions", "Engine", 20.0))
		w.updateFullDataModel(mapped(self, "", "AIS", message.VesselInfo{MMSI: strPtr("244000001"), Name: strPtr("Lambert")}))
		w.updateFullDataModel(mapped(other, "navigation.speedOverGround", "AIS", 3.0))
	})
	AfterEach(func() {
		ts.Close()
	})

	get := func(path string) (*http.Response, string) {
		response, err := http.Get(ts.URL + path)
		ExpectWithOffset(1, err).ShouldNot(HaveOccurred())
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		return response, string(body)
	}

	It("serves the discovery document", func() {
		response, body := get("/signalk")
		Expect(response.StatusCode).To(Equal(http.StatusOK))
		Expect(response.Header.Get("Content-Type")).To(Equal("application/json"))
		var doc endpoints
		Expect(json.Unmarshal([]byte(body), &doc)).To(Succeed())
		Expect(doc.Endpoints["v1"].Version).To(Equal("1.7.0"))
		Expect(doc.Endpoints["v1"].SignalKHTTP).To(Equal(ts.URL + "/signalk/v1/api/"))
		Expect(doc.Endpoints["v1"].SignalKWS).To(Equal("ws" + ts.URL[4:] + "/signalk/v1/stream"))
		Expect(doc.Server).To(Equal(server{Id: "gosk", Version: "0.42"}))

		// behind a TLS-terminating proxy
		request, _ := http.NewRequest(http.MethodGet, ts.URL+"/signalk", nil)
		request.Header.Set("X-Forwarded-Proto", "https")
		response, err := http.DefaultClient.Do(request)
		Expect(err).ShouldNot(HaveOccurred())
		Expect(json.NewDecoder(response.Body).Decode(&doc)).To(Succeed())
		Expect(doc.Endpoints["v1"].SignalKHTTP).To(HavePrefix("https://"))
		Expect(doc.Endpoints["v1"].SignalKWS).To(HavePrefix("wss://"))

		response, _ = get("/signalkx")
		Expect(response.StatusCode).To(Equal(http.StatusNotFound))
	})

	It("serves the full model at the API root, with and without the trailing slash", func() {
		for _, path := range []string{"/signalk/v1/api/", "/signalk/v1/api"} {
			response, body := get(path)
			Expect(response.StatusCode).To(Equal(http.StatusOK), path)
			Expect(response.Header.Get("Content-Type")).To(Equal("application/json"))
			var model map[string]interface{}
			Expect(json.Unmarshal([]byte(body), &model)).To(Succeed())
			Expect(model["version"]).To(Equal("1.7.0"))
			Expect(model["self"]).To(Equal(self))
			vessels := model["vessels"].(map[string]interface{})
			Expect(vessels).To(HaveLen(2))
			vessel := vessels["urn:mrn:imo:mmsi:244000001"].(map[string]interface{})
			Expect(vessel["mmsi"]).To(Equal("244000001"))
			Expect(vessel["name"]).To(Equal("Lambert"))
			speed := vessel["navigation"].(map[string]interface{})["speedOverGround"].(map[string]interface{})
			Expect(speed).To(Equal(map[string]interface{}{
				"value":     2.5,
				"timestamp": "2026-12-02T10:00:00Z",
				"$source":   "GPS",
				"source":    map[string]interface{}{"label": "GPS", "type": "NMEA0183"},
				"meta":      map[string]interface{}{"units": "m/s", "description": "Vessel speed over ground. If converting from AIS 'HIGH' value, set to 102.2 (Ais max value) and add warning in notifications"},
			}))
			position := vessel["navigation"].(map[string]interface{})["position"].(map[string]interface{})
			Expect(position["value"]).To(Equal(map[string]interface{}{"latitude": 51.7, "longitude": 4.8}))
			Expect(model["sources"]).To(Equal(map[string]interface{}{
				"GPS":    map[string]interface{}{"label": "GPS", "type": "NMEA0183"},
				"Engine": map[string]interface{}{"label": "Engine", "type": "NMEA0183"},
				"AIS":    map[string]interface{}{"label": "AIS", "type": "NMEA0183"},
			}))
		}
	})

	It("serves any depth of the tree, vessels/self standing for the configured vessel", func() {
		response, body := get("/signalk/v1/api/vessels/self")
		Expect(response.StatusCode).To(Equal(http.StatusOK))
		var vessel map[string]interface{}
		Expect(json.Unmarshal([]byte(body), &vessel)).To(Succeed())
		Expect(vessel["name"]).To(Equal("Lambert"))
		Expect(vessel).To(HaveKey("navigation"))
		Expect(vessel).To(HaveKey("propulsion"))

		_, body = get("/signalk/v1/api/vessels/self/navigation/speedOverGround/value")
		Expect(body).To(Equal("2.5"))
		_, body = get("/signalk/v1/api/vessels/self/propulsion/port/revolutions/")
		Expect(body).To(MatchJSON(`{"value":20,"timestamp":"2026-12-02T10:00:00Z","$source":"Engine","source":{"label":"Engine","type":"NMEA0183"},"meta":{"units":"Hz","description":"Engine revolutions (x60 for RPM)"}}`))
		_, body = get("/signalk/v1/api/vessels/urn:mrn:imo:mmsi:244000002/navigation/speedOverGround/value")
		Expect(body).To(Equal("3"))
		_, body = get("/signalk/v1/api/self")
		Expect(body).To(Equal(`"` + self + `"`))
		_, body = get("/signalk/v1/api/sources/GPS/type")
		Expect(body).To(Equal(`"NMEA0183"`))

		response, _ = get("/signalk/v1/api/vessels/self/navigation/depth")
		Expect(response.StatusCode).To(Equal(http.StatusNotFound))
		response, _ = get("/signalk/v1/api/vessels/urn:mrn:imo:mmsi:999999999")
		Expect(response.StatusCode).To(Equal(http.StatusNotFound))
	})

	It("serves the meta of any key the specification defines, value or no value", func() {
		_, body := get("/signalk/v1/api/vessels/self/navigation/speedOverGround/meta")
		Expect(body).To(MatchJSON(`{"units":"m/s","description":"Vessel speed over ground. If converting from AIS 'HIGH' value, set to 102.2 (Ais max value) and add warning in notifications"}`))
		_, body = get("/signalk/v1/api/vessels/self/navigation/speedOverGround/meta/units")
		Expect(body).To(Equal(`"m/s"`))
		// never seen a value for it
		response, body := get("/signalk/v1/api/vessels/self/environment/depth/belowKeel/meta")
		Expect(response.StatusCode).To(Equal(http.StatusOK))
		Expect(body).To(MatchJSON(`{"units":"m","description":"Depth below keel"}`))
		response, _ = get("/signalk/v1/api/vessels/urn:mrn:imo:mmsi:244000002/environment/depth/belowKeel/meta")
		Expect(response.StatusCode).To(Equal(http.StatusOK), "for any vessel")
		response, _ = get("/signalk/v1/api/vessels/self/environment/depth/belowSomething/meta")
		Expect(response.StatusCode).To(Equal(http.StatusNotFound), "not a key of the specification")
	})

	It("survives odd paths", func() {
		for _, path := range []string{
			"/signalk/v1/api/vessels/self/navigation/speedOverGround/meta/-1",
			"/signalk/v1/api/vessels/self/navigation/speedOverGround/meta/units/0",
			"/signalk/v1/api/vessels//navigation",
			"/signalk/v1/api/vessels/urn:mrn:imo:mmsi:244000001%2Fx",
			"/signalk/v1/api/vessels/~1",
			"/signalk/v1/api/vessels/self/navigation/speedOverGround/value/x",
		} {
			response, _ := get(path)
			Expect(response.StatusCode).To(Equal(http.StatusNotFound), path)
		}
		// an encoded id resolves to the one key
		_, body := get("/signalk/v1/api/vessels/urn%3Amrn%3Aimo%3Ammsi%3A244000001/name")
		Expect(body).To(Equal(`"Lambert"`))
	})

	It("answers access requests with 501", func() {
		mux := http.NewServeMux()
		mux.HandleFunc(SignalKAccessPath, serveAuth)
		access := httptest.NewServer(mux)
		defer access.Close()
		response, err := http.Post(access.URL+"/signalk/v1/access/requests", "application/json", strings.NewReader(`{"clientId":"1234","description":"a device"}`))
		Expect(err).ShouldNot(HaveOccurred())
		response.Body.Close()
		Expect(response.StatusCode).To(Equal(http.StatusNotImplemented))
	})

	It("answers a PUT with the envelope that says it does not act on them", func() {
		request, _ := http.NewRequest(http.MethodPut, ts.URL+"/signalk/v1/api/vessels/self/steering/autopilot/target/headingTrue", strings.NewReader(`{"value": 1.52}`))
		response, err := http.DefaultClient.Do(request)
		Expect(err).ShouldNot(HaveOccurred())
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		Expect(response.StatusCode).To(Equal(http.StatusMethodNotAllowed))
		Expect(response.Header.Get("Allow")).To(Equal("GET"))
		Expect(response.Header.Get("Content-Type")).To(Equal("application/json"))
		Expect(body).To(MatchJSON(`{"state":"COMPLETED","statusCode":405,"result":405,"message":"gosk only reports what the vessel's instruments say, it does not act on PUT requests"}`))

		request, _ = http.NewRequest(http.MethodPut, ts.URL+"/signalk", nil)
		response, err = http.DefaultClient.Do(request)
		Expect(err).ShouldNot(HaveOccurred())
		response.Body.Close()
		Expect(response.StatusCode).To(Equal(http.StatusMethodNotAllowed))
	})

	It("answers the authentication endpoints with 501, as a server without authentication must", func() {
		for method, path := range map[string]string{http.MethodPost: "/signalk/v1/auth/login", "PATCH": "/signalk/v1/auth/validate", http.MethodPut: "/signalk/v1/auth/logout"} {
			request, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(`{"username":"me","password":"secret"}`))
			response, err := http.DefaultClient.Do(request)
			Expect(err).ShouldNot(HaveOccurred())
			body, _ := io.ReadAll(response.Body)
			response.Body.Close()
			Expect(response.StatusCode).To(Equal(http.StatusNotImplemented), path)
			Expect(body).To(MatchJSON(`{"state":"COMPLETED","statusCode":501,"result":501,"message":"gosk does not implement authentication"}`))
		}
	})

	It("answers snapshot and playback with 501", func() {
		for _, path := range []string{"/signalk/v1/snapshot/vessels/self?time=2026-12-02T10:00:00Z", "/signalk/v1/playback?startTime=2026-12-02T10:00:00Z"} {
			response, body := get(path)
			Expect(response.StatusCode).To(Equal(http.StatusNotImplemented), path)
			Expect(body).To(ContainSubstring(`"statusCode":501`))
		}
	})
})
