package writer

import (
	"encoding/json"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/lxzan/gws"
	"github.com/munnik/gosk/logger"
	"github.com/munnik/gosk/message"
	"go.uber.org/zap"
)

const (
	PingInterval = 5 * time.Second
	PingWait     = 10 * time.Second
	// WriteTimeout is how long one frame may take to go out. It is set
	// per write, from the write queue itself, so what the peer sends
	// (pongs, requests) cannot extend it: a peer that answers pings but
	// stops reading fails its next write and is closed.
	WriteTimeout = PingInterval + PingWait
	// maxPendingPongs bounds the pongs queued for a client that pings
	// without reading; past it a ping goes unanswered, which RFC 6455
	// allows when pings come faster than pongs go out.
	maxPendingPongs = 16

	// The per-connection options the stream URL carries, stored in the
	// socket's session by the HTTP handler before the read loop starts
	// (see SignalKWriter.WriteMapped) and read by OnOpen.
	sessionName             = "name"
	sessionSubscribe        = "subscribe"
	sessionSendCachedValues = "sendCachedValues"
	sessionPendingPongs     = "pendingPongs"
)

// helloMessage is what the server says first on a new connection
// (streaming_api.html): the roles and the Signal K version it must give,
// the name, self and timestamp it may.
type helloMessage struct {
	Name      string   `json:"name"`
	Version   string   `json:"version"`
	Timestamp string   `json:"timestamp"`
	Self      string   `json:"self"`
	Roles     []string `json:"roles"`
}

type Handler struct {
	w        *SignalKWriter
	sessions *gws.ConcurrentMap[string, *gws.Conn]
	clients  *gws.ConcurrentMap[string, *client]
}

func NewHanlder(w *SignalKWriter) *Handler {
	result := &Handler{
		w:        w,
		sessions: gws.NewConcurrentMap[string, *gws.Conn](),
		clients:  gws.NewConcurrentMap[string, *client](),
	}
	go result.ping()

	return result
}

func (h *Handler) getName(socket *gws.Conn) string {
	name, exist := socket.Session().Load(sessionName)
	if exist {
		return name.(string)
	} else {
		name = uuid.Must(uuid.NewUUID()).String()
		socket.Session().Store(sessionName, name)
	}

	return name.(string)
}

// gwsSender adapts a gws connection to what the scheduler writes to.
type gwsSender struct {
	socket *gws.Conn
}

func (s gwsSender) send(payload []byte, done func(error)) {
	writeAsync(s.socket, gws.OpcodeText, payload, done)
}

// writeAsync queues one frame on the connection's write queue, as gws's
// WriteAsync does, giving it WriteTimeout from the moment it is written.
// done, when given, gets the write's result.
func writeAsync(socket *gws.Conn, opcode gws.Opcode, payload []byte, done func(error)) {
	socket.Async(func() {
		_ = socket.SetWriteDeadline(time.Now().Add(WriteTimeout))
		err := socket.WriteMessage(opcode, payload)
		if done != nil {
			done(err)
		}
	})
}

// close disconnects a client the scheduler gave up on. The close frame is
// written from its own goroutine since WriteClose waits for the write
// mutex, which the stuck write of a client that stopped reading holds;
// closing the connection underneath frees that write and ends the read
// loop, whose OnClose cleans up.
func (s gwsSender) close(reason string) {
	go s.socket.WriteClose(1008, []byte(reason))
	_ = s.socket.NetConn().Close()
}

func (h *Handler) OnOpen(socket *gws.Conn) {
	name := h.getName(socket)
	if conn, ok := h.sessions.Load(name); ok {
		go conn.WriteClose(1000, []byte("connection replaced"))
	}
	_ = socket.SetReadDeadline(time.Now().Add(PingInterval + PingWait))
	h.sessions.Store(name, socket)
	logger.GetLogger().Info(
		"New websocket connection",
		zap.String("Name", name),
	)
	// The hello, which the specification has the server send first.
	hello, _ := json.Marshal(helloMessage{
		Name:      SignalKServerId,
		Version:   SignalKVersion,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		Self:      h.w.config.SelfContext,
		Roles:     []string{"master", "main"},
	})
	writeAsync(socket, gws.OpcodeText, hello, nil)

	mode, _ := socket.Session().Load(sessionSubscribe)
	cached := h.w.cachedValues
	if sendCached, ok := socket.Session().Load(sessionSendCachedValues); ok && sendCached == false {
		cached = nil
	}
	c := newClient(name, h.w.config.SelfContext, gwsSender{socket}, cached)
	h.clients.Store(name, c)
	modeString, _ := mode.(string)
	go c.run(initialSubscriptions(modeString, h.w.config.SelfContext))
}

func (h *Handler) OnClose(socket *gws.Conn, err error) {
	name := h.getName(socket)
	if _, ok := h.sessions.Load(name); ok {
		h.sessions.Delete(name)
	}
	if c, ok := h.clients.Load(name); ok {
		c.stop()
		h.clients.Delete(name)
	}
	logger.GetLogger().Warn(
		"Websocket connection closed",
		zap.String("Name", name),
		zap.Error(err),
	)
}

func (h *Handler) OnPing(socket *gws.Conn, payload []byte) {
	_ = socket.SetReadDeadline(time.Now().Add(PingInterval + PingWait))
	// the callbacks of one connection run one at a time, so the counter
	// is made here without a race
	pending, ok := socket.Session().Load(sessionPendingPongs)
	if !ok {
		pending = new(atomic.Int32)
		socket.Session().Store(sessionPendingPongs, pending)
	}
	counter := pending.(*atomic.Int32)
	if counter.Load() >= maxPendingPongs {
		return
	}
	counter.Add(1)
	writeAsync(socket, gws.OpcodePong, payload, func(error) { counter.Add(-1) })
}

func (h *Handler) OnPong(socket *gws.Conn, payload []byte) {
	_ = socket.SetReadDeadline(time.Now().Add(PingInterval + PingWait))
}

// OnMessage handles what a client sends: subscribe and unsubscribe
// requests go to the connection's scheduler, requests gosk cannot act on
// get the specification's answer (see signalk_requests.go), anything else
// is logged.
func (h *Handler) OnMessage(socket *gws.Conn, m *gws.Message) {
	defer m.Close()
	_ = socket.SetReadDeadline(time.Now().Add(PingInterval + PingWait))
	name := h.getName(socket)
	var parsed clientMessage
	if err := json.Unmarshal(m.Bytes(), &parsed); err != nil {
		logger.GetLogger().Warn(
			"Received a message from the client that is not JSON",
			zap.String("Name", name),
			zap.ByteString("Message", m.Bytes()),
			zap.Error(err),
		)
		return
	}
	if parsed.isSubscription() {
		var request subscribeRequest
		if err := json.Unmarshal(m.Bytes(), &request); err != nil {
			logger.GetLogger().Warn(
				"Received a subscription request that does not parse",
				zap.String("Name", name),
				zap.ByteString("Message", m.Bytes()),
				zap.Error(err),
			)
			return
		}
		if c, ok := h.clients.Load(name); ok {
			c.control(request)
		}
		return
	}
	if r, ok := parsed.answer(); ok {
		// through the scheduler, which bounds what waits for a client
		if c, ok := h.clients.Load(name); ok {
			reply(c, r)
		}
		return
	}
	if parsed.Updates != nil {
		// a delta from the client: the specification does not say what a
		// server does with one, and gosk stores nothing a client says
		return
	}
	logger.GetLogger().Info(
		"Received a message from the client that is not a request",
		zap.String("Name", name),
		zap.ByteString("Message", m.Bytes()),
	)
}

// Broadcast offers a message to every connection's scheduler, which
// decides what of it the client gets and when.
func (h *Handler) Broadcast(m *message.Mapped) {
	h.clients.Range(func(key string, c *client) bool {
		c.offer(m)
		return true
	})
}

func (h *Handler) ping() {
	ticker := time.NewTicker(PingInterval)

	for range ticker.C {
		h.sessions.Range(func(key string, conn *gws.Conn) bool {
			// asynchronously, so one connection whose write is stuck
			// does not hold back the pings of the others
			writeAsync(conn, gws.OpcodePing, []byte("Ping"), nil)
			return true
		})
	}
}
