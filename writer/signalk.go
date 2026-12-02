package writer

import (
	"net/http"
	"strings"
	"time"

	"github.com/lxzan/gws"
	"github.com/munnik/gosk/config"
	"github.com/munnik/gosk/database"
	"github.com/munnik/gosk/logger"
	"github.com/munnik/gosk/message"
	"github.com/munnik/gosk/nanomsg"
	"go.uber.org/zap"
)

const (
	SignalKEndpointsPath = "/signalk"
	SignalKHTTPPath      = "/signalk/v1/api/"
	SignalKWSPath        = "/signalk/v1/stream"

	// SignalKVersion is the version of the Signal K specification this
	// server implements: what the discovery document, the full model and
	// the hello call version (the specification wants the three equal;
	// gosk's own version is the discovery document's server.version).
	SignalKVersion = "1.7.0"
	// SignalKServerId names this server in the discovery document and the
	// hello (the specification wants those equal too).
	SignalKServerId = "gosk"
)

type SignalKWriter struct {
	config   *config.SignalKConfig
	database *database.PostgresqlDatabase
	cache    *database.BigCache
}

func NewSignalKWriter(c *config.SignalKConfig) *SignalKWriter {
	return &SignalKWriter{
		config:   c,
		database: database.NewPostgresqlDatabase(c.PostgresqlConfig),
		cache:    database.NewBigCache(c.BigCacheConfig),
	}
}

func (w *SignalKWriter) WriteMapped(subscriber *nanomsg.Subscriber[message.Mapped]) {
	// fill the cache with data from the database
	w.readFromDatabase()
	h := NewHanlder(w)
	upgrader := gws.NewUpgrader(h, &gws.ServerOption{
		// Messages from a client are subscribe and unsubscribe requests,
		// which must be applied in the order they were sent, so no
		// parallel OnMessage; the handler only parses them and hands them
		// to the connection's scheduler anyway.
		ParallelEnabled:   false,
		Recovery:          gws.Recovery,                         // Exception recovery
		PermessageDeflate: gws.PermessageDeflate{Enabled: true}, // Enable compression
	})
	logger.GetLogger().Info("SignalK server is ready to serve")

	go func() {
		receiveBuffer := make(chan *message.Mapped, bufferCapacity)
		defer close(receiveBuffer)
		go subscriber.Receive(receiveBuffer)
		for mapped := range receiveBuffer {
			w.updateFullDataModel(mapped)
			h.Broadcast(mapped)
		}
	}()

	http.HandleFunc(SignalKWSPath, w.serveStream(upgrader))
	http.HandleFunc(SignalKEndpointsPath, w.serveEndpoints)
	// The trailing slash makes it a subtree pattern: every path under the
	// API root, which is what the REST API is; the slash-less root is the
	// same document.
	http.HandleFunc(SignalKHTTPPath, w.serveFullDataModel)
	http.HandleFunc(strings.TrimSuffix(SignalKHTTPPath, "/"), w.serveFullDataModel)
	http.HandleFunc(SignalKAuthPath, serveAuth)
	http.HandleFunc(SignalKAccessPath, serveAuth)
	http.HandleFunc(SignalKSnapshotPath, serveNotImplemented)
	http.HandleFunc(SignalKSnapshotPath+"/", serveNotImplemented)
	http.HandleFunc(SignalKPlaybackPath, serveNotImplemented)
	history := newHistoryHandler(w.config.SelfContext, w.database)
	http.Handle(SignalKHistoryV1Path, history)
	http.Handle(SignalKHistoryV2Path, history)

	// listen to port
	err := http.ListenAndServe(w.config.URL.Host, nil)
	if err != nil {
		logger.GetLogger().Fatal(
			"Could not listen and serve",
			zap.String("Host", w.config.URL.Host),
			zap.String("Error", err.Error()),
		)
	}
}

// serveStream upgrades a request to the WebSocket stream, after checking
// the streaming options of the specification it carries: an option it
// does not know is ignored, a value it does not support is refused. The
// options go into the socket's session for the handler's OnOpen.
func (w *SignalKWriter) serveStream(upgrader *gws.Upgrader) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		query := request.URL.Query()
		mode := query.Get("subscribe")
		switch mode {
		case "", "self", "all", "none":
		default:
			http.Error(writer, "subscribe must be self, all or none", http.StatusBadRequest)
			return
		}
		sendCached := true
		switch query.Get("sendCachedValues") {
		case "", "true":
		case "false":
			sendCached = false
		default:
			http.Error(writer, "sendCachedValues must be true or false", http.StatusBadRequest)
			return
		}
		socket, err := upgrader.Upgrade(writer, request)
		if err != nil {
			return
		}
		socket.Session().Store(sessionSubscribe, mode)
		socket.Session().Store(sessionSendCachedValues, sendCached)
		go func() {
			socket.ReadLoop() // Blocking prevents the context from being GC.
		}()
	}
}

func (w *SignalKWriter) readFromDatabase() {
	mapped, err := w.database.ReadMostRecentMapped(time.Now().Add(-time.Second * time.Duration(w.config.BigCacheConfig.LifeWindow)))
	if err != nil {
		logger.GetLogger().Warn(
			"Could not retrieve the most recent mapped data from database",
			zap.String("Error", err.Error()),
		)
		return
	}
	w.cache.WriteMapped(mapped...)
}

func (w *SignalKWriter) updateFullDataModel(mapped *message.Mapped) {
	w.cache.WriteMapped(mapped)
}

// cachedValues are the current values, one per context and path, for a
// stream client that wants them on subscribing (sendCachedValues).
func (w *SignalKWriter) cachedValues() []message.SingleValueMapped {
	mapped, err := w.cache.ReadMapped("")
	if err != nil {
		logger.GetLogger().Warn("Could not read the cache for a stream client", zap.Error(err))
		return nil
	}
	result := make([]message.SingleValueMapped, 0, len(mapped))
	for _, m := range mapped {
		result = append(result, m.ToSingleValueMapped()...)
	}
	return result
}
