package writer

import (
	"encoding/json"
	"net/http"

	"github.com/lxzan/gws"
	"github.com/munnik/gosk/logger"
	"go.uber.org/zap"
)

// The request/response part of the specification
// (https://signalk.org/specification/1.7.0/doc/request_response.html,
// put.html, security.html, streaming_api.html): what a client may ask of
// a server beyond reading, and how the server answers. gosk reports what
// a vessel's instruments say and acts on nothing, so every request is
// answered with the envelope that says so, with the status code the
// specification gives the case:
//
//   - PUT (over HTTP or in a message): 405, the server does not support
//     the request;
//   - login, validate, logout, access requests: 501, authentication is
//     not implemented, which the specification allows as long as the
//     server says so with 501;
//   - a query for a pending request: 404, there never is one;
//   - history snapshot and playback: 501, which the specification allows.
const (
	SignalKAuthPath     = "/signalk/v1/auth/"
	SignalKAccessPath   = "/signalk/v1/access/"
	SignalKSnapshotPath = "/signalk/v1/snapshot"
	SignalKPlaybackPath = "/signalk/v1/playback"

	putMessage  = "gosk only reports what the vessel's instruments say, it does not act on PUT requests"
	authMessage = "gosk does not implement authentication"
)

// response is the specification's response envelope.
type response struct {
	RequestId  string `json:"requestId,omitempty"`
	State      string `json:"state"`
	StatusCode int    `json:"statusCode"`
	// Result repeats StatusCode under the name the security chapter uses
	// for the login, validate and logout replies.
	Result  int    `json:"result,omitempty"`
	Message string `json:"message,omitempty"`
}

func completed(requestId string, statusCode int, message string) response {
	return response{RequestId: requestId, State: "COMPLETED", StatusCode: statusCode, Result: statusCode, Message: message}
}

// writeResponse writes an envelope over HTTP, with its status code as the
// HTTP status as the specification has it.
func writeResponse(rw http.ResponseWriter, r response) {
	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(r.StatusCode)
	json.NewEncoder(rw).Encode(r)
}

// servePut answers a PUT (or any other write) on the REST API.
func servePut(rw http.ResponseWriter, r *http.Request) {
	rw.Header().Set("Allow", http.MethodGet)
	writeResponse(rw, completed("", http.StatusMethodNotAllowed, putMessage))
}

// serveAuth answers the login, validate and logout endpoints, and the
// access requests of devices (access_requests.html), with the 501 the
// specification wants from a server without authentication.
func serveAuth(rw http.ResponseWriter, r *http.Request) {
	writeResponse(rw, completed("", http.StatusNotImplemented, authMessage))
}

// serveNotImplemented answers the optional endpoints gosk does not have.
func serveNotImplemented(rw http.ResponseWriter, r *http.Request) {
	writeResponse(rw, completed("", http.StatusNotImplemented, "gosk does not implement "+r.URL.Path))
}

// clientMessage is any message a client sends over the stream, looked at
// for what kind of request it is.
type clientMessage struct {
	RequestId     string          `json:"requestId"`
	Subscribe     json.RawMessage `json:"subscribe"`
	Unsubscribe   json.RawMessage `json:"unsubscribe"`
	Put           json.RawMessage `json:"put"`
	Login         json.RawMessage `json:"login"`
	Validate      json.RawMessage `json:"validate"`
	Logout        json.RawMessage `json:"logout"`
	AccessRequest json.RawMessage `json:"accessRequest"`
	Query         json.RawMessage `json:"query"`
	Updates       json.RawMessage `json:"updates"`
}

// answer is the envelope a client message gets back, false for one that
// gets none: a subscription request (handled by the scheduler), a delta
// the client sends (the specification says nothing about those; gosk
// stores nothing a client says) or something unknown.
func (m clientMessage) answer() (response, bool) {
	switch {
	case m.Put != nil:
		return completed(m.RequestId, http.StatusMethodNotAllowed, putMessage), true
	case m.Login != nil, m.Validate != nil, m.Logout != nil, m.AccessRequest != nil:
		return completed(m.RequestId, http.StatusNotImplemented, authMessage), true
	case m.Query != nil:
		return completed(m.RequestId, http.StatusNotFound, "no request with this id is pending"), true
	}
	return response{}, false
}

func (m clientMessage) isSubscription() bool {
	return m.Subscribe != nil || m.Unsubscribe != nil
}

// reply writes an envelope to a stream client.
func reply(socket *gws.Conn, r response) {
	payload, err := json.Marshal(r)
	if err != nil {
		logger.GetLogger().Warn("Could not marshal a response", zap.Error(err))
		return
	}
	socket.WriteAsync(gws.OpcodeText, payload, nil)
}
