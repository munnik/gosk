package writer

import (
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/munnik/gosk/logger"
	"github.com/munnik/gosk/message"
	"go.uber.org/zap"
)

// The Signal K subscription protocol
// (https://signalk.org/specification/1.7.0/doc/subscription_protocol.html)
// for the WebSocket stream. A connection starts with what its
// ?subscribe=self|all|none query parameter asks for and changes it with
// subscribe/unsubscribe messages:
//
//	{"context": "vessels.self", "subscribe": [{"path": "navigation.*", "period": 1000, "policy": "ideal", "minPeriod": 200}]}
//	{"context": "*", "unsubscribe": [{"path": "*"}]}
//
// The ?subscribe= stream and an instant subscription without minPeriod
// are a plain pass-through. Every other timing is kept per context, path
// and source, since a subscription covers every source of a path and one
// must not throttle another.
//
// Every connection has one goroutine, its scheduler (see client.run), that
// owns its subscriptions, the last value it saw per path, what it still has
// to send and when: the policies are about timing and only one place may
// keep time for a connection. Broadcast hands it the messages, OnMessage
// hands it the commands, and nothing else touches its state.
const (
	// The defaults of the subscription protocol for a subscribe message.
	DefaultSubscriptionPeriod = time.Second
	DefaultSubscriptionPolicy = "ideal"

	// subscriptionQueueLength is how many messages and requests may wait
	// for one connection's scheduler; it only does arithmetic and
	// non-blocking writes, so a full queue means the process itself is
	// starved, and a message is dropped for that connection rather than
	// holding up the others.
	subscriptionQueueLength = 1024
	// maxPendingWrites is how many frames may wait in a connection's
	// write queue before the scheduler waits for the client to take some:
	// the queue is unbounded, and a kiosk that lost its network would
	// otherwise collect every delta until the process ran out of memory.
	// While the scheduler waits its inbox fills and messages for that
	// connection are dropped; a client that is gone rather than slow
	// fails its write at WriteTimeout, which stops it. A burst
	// larger than this (cached values of many contexts on connect) is
	// therefore slowed down, not mistaken for a dead client.
	maxPendingWrites = 256
	// maxMetaSent bounds the leaves a connection remembers the meta of;
	// past it the memory is dropped and meta goes out again before a
	// leaf's next value, which a client must accept anyway. A vessel's
	// own leaves are a few hundred; subscribe=all on a busy waterway
	// would otherwise collect every passing target for the life of the
	// connection.
	maxMetaSent = 4096
)

// subscription is one entry of a subscribe message, with the defaults
// filled in and vessels.self resolved.
type subscription struct {
	context   string
	path      string
	period    time.Duration
	minPeriod time.Duration
	policy    string
}

// subscribeRequest is a subscribe or unsubscribe message from a client.
type subscribeRequest struct {
	Context     string              `json:"context"`
	Subscribe   []subscriptionEntry `json:"subscribe"`
	Unsubscribe []subscriptionEntry `json:"unsubscribe"`
}

// subscriptionEntry is one entry of a subscribe or unsubscribe list. The
// periods are milliseconds; they are read as floats since a JSON 1000.0
// must not fail the whole request.
type subscriptionEntry struct {
	Path      string   `json:"path"`
	Period    *float64 `json:"period"`
	Format    string   `json:"format"`
	Policy    string   `json:"policy"`
	MinPeriod *float64 `json:"minPeriod"`
}

// matches says whether the subscription covers a value in context at path.
func (s subscription) matches(context, path string) bool {
	return matchContext(s.context, context) && matchPath(s.path, path)
}

// matchContext matches a subscription's context against a value's: "*"
// and "vessels.*" are wildcards, anything else is exact. vessels.self is
// resolved before it gets here.
func matchContext(pattern, context string) bool {
	switch pattern {
	case "*":
		return true
	case context:
		return true
	}
	if strings.HasSuffix(pattern, ".*") {
		return strings.HasPrefix(context, pattern[:len(pattern)-1])
	}
	return false
}

// matchPath matches a subscription's path against a value's, segment by
// segment: "*" in the middle matches any one segment, "*" at the end
// matches the rest ("propulsion.*.oilTemperature", "propulsion.port.*").
// A pattern of "*" matches every path, the empty one of static vessel data
// included.
func matchPath(pattern, path string) bool {
	if pattern == "*" || pattern == path {
		return true
	}
	patternSegments := strings.Split(pattern, ".")
	pathSegments := strings.Split(path, ".")
	for i, segment := range patternSegments {
		if segment == "*" && i == len(patternSegments)-1 {
			return len(pathSegments) > i
		}
		if i >= len(pathSegments) {
			return false
		}
		if segment != "*" && segment != pathSegments[i] {
			return false
		}
	}
	return len(patternSegments) == len(pathSegments)
}

// sender is what the scheduler needs from a connection: gws.Conn in
// production, a recorder in the tests.
type sender interface {
	// send queues payload for the client without blocking; done is called
	// once it is written or has failed.
	send(payload []byte, done func(error))
	// close disconnects the client, telling it why when it still listens.
	close(reason string)
}

// inboxItem is what the scheduler receives: a message to deliver
// (*message.Mapped) or a request to apply (subscribeRequest). Both go
// through the one inbox so a value cannot overtake the subscription that
// admits it.
type inboxItem interface{}

// timing is what the subscriptions covering a value add up to. Several
// may cover it, and no subscription may receive less than it asked for,
// so the eager parts combine: a value goes out at once if any of them is
// instant or ideal, held back no longer than the shortest minPeriod, and
// is repeated on the shortest period of the ideal and fixed ones.
type timing struct {
	immediate bool
	minPeriod time.Duration
	// resend is the period of the repeats, zero for none.
	resend time.Duration
}

// pathState is what the scheduler remembers per context, path and source.
type pathState struct {
	// last is the newest value seen, resent by the ideal and fixed
	// policies.
	last message.SingleValueMapped
	// pending says last has not been sent yet: it arrived within
	// minPeriod of the previous send, or belongs to a fixed subscription,
	// and waits for holdUntil or repeatAt, whichever comes first.
	pending bool
	// lastSent is when a value of this path last went out.
	lastSent time.Time
	// holdUntil is when a pending value may go out (lastSent plus
	// minPeriod); zero when nothing is held.
	holdUntil time.Time
	// repeatAt is when the last value is sent again (lastSent plus the
	// resend period); zero when the path is not repeated.
	repeatAt time.Time
}

// due is when the scheduler has to look at the path again: the earlier of
// its two deadlines, zero when neither is set.
func (s *pathState) due() time.Time {
	switch {
	case s.holdUntil.IsZero():
		return s.repeatAt
	case s.repeatAt.IsZero(), s.holdUntil.Before(s.repeatAt):
		return s.holdUntil
	}
	return s.repeatAt
}

// idle says nothing is scheduled for the path.
func (s *pathState) idle() bool {
	return !s.pending && s.holdUntil.IsZero() && s.repeatAt.IsZero()
}

// clock is what the scheduler keeps time with, replaceable by the tests.
type clock interface {
	now() time.Time
	// newTimer gives a timer that fires once after d.
	newTimer(d time.Duration) timer
}

type timer interface {
	channel() <-chan time.Time
	reset(d time.Duration)
	stop()
}

type realClock struct{}

func (realClock) now() time.Time { return time.Now() }
func (realClock) newTimer(d time.Duration) timer {
	return realTimer{time.NewTimer(d)}
}

type realTimer struct{ t *time.Timer }

func (t realTimer) channel() <-chan time.Time { return t.t.C }
func (t realTimer) stop()                     { t.t.Stop() }
func (t realTimer) reset(d time.Duration) {
	if !t.t.Stop() {
		select {
		case <-t.t.C:
		default:
		}
	}
	t.t.Reset(d)
}

// client is the scheduler of one connection.
type client struct {
	name          string
	selfContext   string
	conn          sender
	subscriptions []subscription
	states        map[string]*pathState
	inbox         chan inboxItem
	// cached gives the current values for the sendCachedValues option
	// on subscribe; nil when the client turned it off.
	cached func() []message.SingleValueMapped
	// metaSent remembers the leaves (context|path) whose meta this
	// connection has had, so the meta goes before the first value of a
	// leaf and not again: a server that sends meta must send it for every
	// leaf a client subscribes to, before or with its values, and only
	// again when it changes, which the specification's meta never does.
	// Bounded by maxMetaSent.
	metaSent map[string]bool
	done     chan struct{}
	stopOnce sync.Once
	// pendingWrites counts frames handed to the connection and not yet
	// written, see maxPendingWrites; only the scheduler goroutine touches
	// it, the callbacks hand their result back through written.
	pendingWrites int
	written       chan error
	clock         clock
}

func newClient(name, selfContext string, conn sender, cached func() []message.SingleValueMapped) *client {
	return &client{
		name:        name,
		selfContext: selfContext,
		conn:        conn,
		states:      make(map[string]*pathState),
		inbox:       make(chan inboxItem, subscriptionQueueLength),
		cached:      cached,
		metaSent:    make(map[string]bool),
		done:        make(chan struct{}),
		written:     make(chan error, maxPendingWrites+1),
		clock:       realClock{},
	}
}

// offer hands the scheduler a message; when its queue is full the message
// is dropped for this connection, see subscriptionQueueLength.
func (c *client) offer(m *message.Mapped) {
	select {
	case c.inbox <- m:
	default:
		logger.GetLogger().Warn("Dropping a message for a websocket client whose queue is full", zap.String("Name", c.name))
	}
}

// control hands the scheduler a subscribe or unsubscribe request. Unlike
// a message it is never dropped: it waits for room. The inbox is only
// full when the process is starved or the scheduler is waiting on a
// client that does not read (see maxPendingWrites); the wait here then
// holds that connection's read loop and nothing else, until the client
// reads again or the socket's deadline closes it, which stops the client
// and ends the wait.
func (c *client) control(request subscribeRequest) {
	c.post(request)
}

// reply hands the scheduler a frame to write as is: the envelope's answer
// to a request. It goes the way of the values so that a client that does
// not read cannot have it queued without bound; see maxPendingWrites.
func (c *client) reply(payload []byte) {
	c.post(payload)
}

func (c *client) post(item inboxItem) {
	select {
	case c.inbox <- item:
	case <-c.done:
	}
}

// stop ends the scheduler; the connection is closed by then or is being
// closed by the scheduler itself.
func (c *client) stop() {
	c.stopOnce.Do(func() { close(c.done) })
}

// initialSubscriptions are what ?subscribe= gives a connection: a
// pass-through of everything about self, or everything, or nothing.
// These are subscriptions like any other so an unsubscribe of "*" removes
// them too.
func initialSubscriptions(mode, selfContext string) []subscription {
	switch mode {
	case "all":
		return []subscription{{context: "*", path: "*", policy: "instant"}}
	case "none":
		return nil
	default:
		return []subscription{{context: selfContext, path: "*", policy: "instant"}}
	}
}

// sweepInterval is how often idle state is forgotten, see sweep.
const sweepInterval = time.Minute

// run is the scheduler loop; it returns when the client is stopped.
func (c *client) run(initial []subscription) {
	c.subscriptions = initial
	if c.cached != nil && len(initial) > 0 {
		c.sendCached(c.cached(), initial)
	}
	t := c.clock.newTimer(sweepInterval)
	defer t.stop()
	nextSweep := c.clock.now().Add(sweepInterval)
	for {
		c.arm(t, nextSweep)
		select {
		case <-c.done:
			return
		case item := <-c.inbox:
			switch item := item.(type) {
			case *message.Mapped:
				c.handleMessage(item)
			case subscribeRequest:
				c.handleRequest(item)
			case []byte:
				c.write(item)
			}
		case <-t.channel():
			c.handleDue()
			if now := c.clock.now(); !now.Before(nextSweep) {
				c.sweep(now)
				nextSweep = now.Add(sweepInterval)
			}
		case err := <-c.written:
			if !c.completed(err) {
				return
			}
		}
	}
}

// completed books one finished write; false when it failed and the
// client is stopped.
func (c *client) completed(err error) bool {
	c.pendingWrites--
	if err != nil {
		c.stop()
		return false
	}
	return true
}

// arm sets the timer for the earliest due path, or the next sweep.
func (c *client) arm(t timer, nextSweep time.Time) {
	earliest := nextSweep
	for _, s := range c.states {
		if due := s.due(); !due.IsZero() && due.Before(earliest) {
			earliest = due
		}
	}
	t.reset(max(earliest.Sub(c.clock.now()), 0))
}

// sweep forgets the state of paths with nothing scheduled that have not
// been heard of for a sweep interval, so a client subscribed to
// everything does not remember every AIS target that ever passed.
func (c *client) sweep(now time.Time) {
	for key, s := range c.states {
		if s.idle() && now.Sub(s.lastSent) >= sweepInterval {
			delete(c.states, key)
		}
	}
}

// effective is the timing of a value, or false when no subscription
// covers it.
func (c *client) effective(context, path string) (timing, bool) {
	var result timing
	found := false
	for _, s := range c.subscriptions {
		if !s.matches(context, path) {
			continue
		}
		switch s.policy {
		case "instant", "ideal":
			if !found || !result.immediate || s.minPeriod < result.minPeriod {
				result.minPeriod = s.minPeriod
			}
			result.immediate = true
		}
		switch s.policy {
		case "ideal", "fixed":
			if result.resend == 0 || s.period < result.resend {
				result.resend = s.period
			}
		}
		found = true
	}
	return result, found
}

func stateKey(v message.SingleValueMapped) string {
	return v.Context + "|" + v.Path + "|" + v.Source.Label
}

// handleMessage applies the timing to each value of a message and sends
// what may go out now, as one delta.
func (c *client) handleMessage(m *message.Mapped) {
	now := c.clock.now()
	var out []message.SingleValueMapped
	for _, v := range m.ToSingleValueMapped() {
		t, ok := c.effective(v.Context, v.Path)
		if !ok {
			continue
		}
		key := stateKey(v)
		if t.passThrough() {
			// a plain pass-through needs no state; one left over from an
			// earlier timing is obsolete now that the newest value goes out
			delete(c.states, key)
			out = append(out, v)
			continue
		}
		state := c.states[key]
		if state == nil {
			state = &pathState{}
			c.states[key] = state
		}
		state.last = v
		switch {
		case !t.immediate:
			// fixed: sent on the period's beat only, never when it arrives
			state.pending = true
			if state.repeatAt.IsZero() {
				state.repeatAt = now.Add(t.resend)
			}
		case now.Sub(state.lastSent) < t.minPeriod:
			// too soon: the newest value waits for the beat, and overrides
			// whatever waited before it; a repeat that is due sooner sends
			// it sooner
			state.pending = true
			state.holdUntil = state.lastSent.Add(t.minPeriod)
		default:
			out = append(out, v)
			state.sent(now, t)
		}
	}
	c.send(out)
}

// passThrough says a value with this timing goes out as it comes, with
// nothing to remember.
func (t timing) passThrough() bool {
	return t.immediate && t.minPeriod == 0 && t.resend == 0
}

// sent records that the last value went out now.
func (s *pathState) sent(now time.Time, t timing) {
	s.pending = false
	s.lastSent = now
	s.holdUntil = time.Time{}
	s.repeatAt = repeatAfter(t, now)
}

// repeatAfter is when a value sent at sentAt is sent again: after the
// resend period when the timing has one, never otherwise.
func repeatAfter(t timing, sentAt time.Time) time.Time {
	if t.resend > 0 {
		return sentAt.Add(t.resend)
	}
	return time.Time{}
}

// handleDue sends what is due: values held back by minPeriod, the beat of
// fixed subscriptions, the repeats of ideal ones.
func (c *client) handleDue() {
	now := c.clock.now()
	var out []message.SingleValueMapped
	for key, state := range c.states {
		if due := state.due(); due.IsZero() || due.After(now) {
			continue
		}
		t, ok := c.effective(state.last.Context, state.last.Path)
		if !ok {
			delete(c.states, key)
			continue
		}
		out = append(out, state.last)
		state.sent(now, t)
	}
	c.send(out)
}

// handleRequest applies a subscribe or unsubscribe request.
func (c *client) handleRequest(request subscribeRequest) {
	for _, entry := range request.Unsubscribe {
		c.unsubscribe(request.Context, entry.Path)
	}
	var added []subscription
	for _, entry := range request.Subscribe {
		s, ok := c.newSubscription(request.Context, entry)
		if !ok {
			continue
		}
		c.subscriptions = append(c.subscriptions, s)
		added = append(added, s)
	}
	if len(added) > 0 && c.cached != nil {
		c.sendCached(c.cached(), added)
	}
	// What is remembered follows the subscriptions: a path nothing covers
	// any more is forgotten, the deadlines of the others are reckoned
	// again from when they were last sent, so one that gained a resend
	// period gets its first repeat, one that lost its minPeriod sends
	// what it held (handleDue sees a deadline in the past), and one that
	// has become a plain pass-through sends what it held and is forgotten.
	var out []message.SingleValueMapped
	for key, state := range c.states {
		t, ok := c.effective(state.last.Context, state.last.Path)
		if !ok {
			delete(c.states, key)
			continue
		}
		if t.passThrough() {
			if state.pending {
				out = append(out, state.last)
			}
			delete(c.states, key)
			continue
		}
		if state.pending && t.immediate {
			state.holdUntil = state.lastSent.Add(t.minPeriod)
		} else {
			state.holdUntil = time.Time{}
		}
		if t.resend > 0 {
			if state.repeatAt.IsZero() || state.lastSent.Add(t.resend).Before(state.repeatAt) {
				state.repeatAt = state.lastSent.Add(t.resend)
			}
		} else {
			state.repeatAt = time.Time{}
		}
	}
	c.send(out)
}

// resolveContext maps the self aliases of a request to the configured
// context.
func (c *client) resolveContext(context string) string {
	switch context {
	case "", "self", "vessels.self":
		return c.selfContext
	}
	return context
}

// newSubscription reads one entry of a subscribe message, with the
// specification's defaults. An entry this server cannot honour is
// refused (logged, and not subscribed) rather than approximated.
func (c *client) newSubscription(context string, entry subscriptionEntry) (subscription, bool) {
	if entry.Path == "" {
		return subscription{}, false
	}
	if entry.Format != "" && entry.Format != "delta" {
		// the full format sends the subtree of the full model instead of
		// deltas; not implemented, and a client that asked for it would
		// not understand deltas, so it gets nothing rather than the wrong
		// thing
		logger.GetLogger().Warn("Ignoring a subscription in a format other than delta", zap.String("Name", c.name), zap.String("Format", entry.Format), zap.String("Path", entry.Path))
		return subscription{}, false
	}
	s := subscription{context: c.resolveContext(context), path: entry.Path, period: DefaultSubscriptionPeriod, policy: DefaultSubscriptionPolicy}
	var ok bool
	if s.period, ok = milliseconds(entry.Period, DefaultSubscriptionPeriod); !ok {
		logger.GetLogger().Warn("Ignoring a subscription with an unusable period", zap.String("Name", c.name), zap.Float64p("Period", entry.Period), zap.String("Path", entry.Path))
		return subscription{}, false
	}
	if s.minPeriod, ok = milliseconds(entry.MinPeriod, 0); !ok {
		logger.GetLogger().Warn("Ignoring a subscription with an unusable minPeriod", zap.String("Name", c.name), zap.Float64p("MinPeriod", entry.MinPeriod), zap.String("Path", entry.Path))
		return subscription{}, false
	}
	switch entry.Policy {
	case "instant", "ideal", "fixed":
		s.policy = entry.Policy
	case "":
	default:
		logger.GetLogger().Warn("Ignoring a subscription with an unknown policy", zap.String("Name", c.name), zap.String("Policy", entry.Policy), zap.String("Path", entry.Path))
		return subscription{}, false
	}
	return s, true
}

// maxSubscriptionPeriod bounds period and minPeriod: a day, beyond which a
// value is not a subscription but a request.
const maxSubscriptionPeriod = 24 * time.Hour

// milliseconds reads a period field: absent gives the default, a whole
// number of milliseconds from one to a day is taken, anything else (zero,
// negative, fractional below a millisecond, absurdly large, NaN) is
// refused rather than rounded into a timer that never fires or spins.
func milliseconds(field *float64, fallback time.Duration) (time.Duration, bool) {
	if field == nil {
		return fallback, true
	}
	ms := *field
	if ms != ms || ms < 1 || ms > float64(maxSubscriptionPeriod/time.Millisecond) {
		return 0, false
	}
	return time.Duration(ms) * time.Millisecond, true
}

// unsubscribe removes the subscriptions an unsubscribe entry names: all
// of them for context "*" and path "*", otherwise those subscribed with
// these very patterns (vessels.self and the configured context being the
// same) - as signalk-server does. A narrower path cannot be carved out of
// a wider subscription: a client that wants everything but one path
// unsubscribes from "*" and subscribes to what it wants.
func (c *client) unsubscribe(context, path string) {
	context = c.resolveContext(context)
	kept := c.subscriptions[:0]
	for _, s := range c.subscriptions {
		contextMatches := context == "*" || s.context == context
		pathMatches := path == "*" || s.path == path
		if !(contextMatches && pathMatches) {
			kept = append(kept, s)
		}
	}
	c.subscriptions = kept
}

// sendCached offers the current values covered by the new subscriptions,
// so a client has every value at once rather than when it next changes.
// The values go through the timing like any other, so a fixed
// subscription waits for its beat even here.
func (c *client) sendCached(values []message.SingleValueMapped, added []subscription) {
	// one message per context, since a Mapped has one; a cache with
	// several (?subscribe=all) gives several
	byContext := make(map[string]*message.Mapped)
	order := make([]string, 0)
	for _, v := range values {
		for _, s := range added {
			if s.matches(v.Context, v.Path) {
				d := byContext[v.Context]
				if d == nil {
					d = message.NewMapped().WithContext(v.Context).WithOrigin(v.Origin)
					byContext[v.Context] = d
					order = append(order, v.Context)
				}
				d.AddUpdate(message.NewUpdate().WithSource(v.Source).WithTimestamp(v.Timestamp).AddValue(message.NewValue().WithPath(v.Path).WithValue(v.Value)))
				break
			}
		}
	}
	for _, context := range order {
		c.handleMessage(byContext[context])
	}
}

// send writes values as one Signal K delta per context, each value its
// own update since each has its own source and timestamp, preceded by a
// meta delta for the leaves this connection has not had the meta of yet.
func (c *client) send(values []message.SingleValueMapped) {
	if len(values) == 0 {
		return
	}
	var firstSeen []message.SingleValueMapped
	for _, v := range values {
		key := v.Context + "|" + v.Path
		if c.metaSent[key] {
			continue
		}
		if len(c.metaSent) >= maxMetaSent {
			c.metaSent = make(map[string]bool)
		}
		c.metaSent[key] = true
		firstSeen = append(firstSeen, v)
	}
	for _, payload := range metaDeltas(firstSeen) {
		if !c.write(payload) {
			return
		}
	}
	for _, payload := range deltas(values) {
		if !c.write(payload) {
			return
		}
	}
}

// write queues one frame for the client, waiting first when too many
// are queued already, see maxPendingWrites. false when the client is
// stopped meanwhile, by a failed write or its close.
func (c *client) write(payload []byte) bool {
	// book the writes that finished meanwhile first: the scheduler's
	// select takes inbox items and finished writes in no particular
	// order
	for c.pendingWrites > 0 {
		select {
		case err := <-c.written:
			if !c.completed(err) {
				return false
			}
			continue
		default:
		}
		break
	}
	for c.pendingWrites >= maxPendingWrites {
		select {
		case err := <-c.written:
			if !c.completed(err) {
				return false
			}
		case <-c.done:
			return false
		}
	}
	c.pendingWrites++
	c.conn.send(payload, func(err error) {
		select {
		case c.written <- err:
		case <-c.done:
		}
	})
	return true
}

// delta is a Signal K delta message as the stream sends it: the fields the
// specification defines and nothing of gosk's own (origin, the uuids).
type delta struct {
	Context string        `json:"context"`
	Updates []deltaUpdate `json:"updates"`
}

// metaUpdate is an update that carries meta instead of values: the full
// meta of every leaf it names, which is the only form the specification
// allows (never a partial one).
type metaUpdate struct {
	Timestamp time.Time    `json:"timestamp"`
	Meta      []deltaValue `json:"meta"`
}

type metaDeltaMessage struct {
	Context string       `json:"context"`
	Updates []metaUpdate `json:"updates"`
}

// metaDeltas are the meta deltas, one per context, for the leaves among
// values that the specification defines; none for values it defines none
// of.
func metaDeltas(values []message.SingleValueMapped) [][]byte {
	order := make([]string, 0)
	byContext := make(map[string]*metaUpdate)
	now := time.Now().UTC()
	for _, v := range values {
		if v.Path == "" {
			continue
		}
		meta, ok := metaFor(v.Path)
		if !ok {
			continue
		}
		update := byContext[v.Context]
		if update == nil {
			update = &metaUpdate{Timestamp: now}
			byContext[v.Context] = update
			order = append(order, v.Context)
		}
		update.Meta = append(update.Meta, deltaValue{Path: v.Path, Value: meta})
	}
	result := make([][]byte, 0, len(order))
	for _, context := range order {
		payload, err := json.Marshal(metaDeltaMessage{Context: context, Updates: []metaUpdate{*byContext[context]}})
		if err != nil {
			logger.GetLogger().Warn("Could not marshal a meta delta", zap.Error(err))
			continue
		}
		result = append(result, payload)
	}
	return result
}

type deltaUpdate struct {
	// SourceRef is the key of this source in the full model's sources
	// object, see serveFullDataModel.
	SourceRef string       `json:"$source"`
	Source    deltaSource  `json:"source"`
	Timestamp time.Time    `json:"timestamp"`
	Values    []deltaValue `json:"values"`
}

type deltaSource struct {
	Label string `json:"label"`
	Type  string `json:"type"`
}

type deltaValue struct {
	Path  string      `json:"path"`
	Value interface{} `json:"value"`
}

// sourceRef is the $source of a value: the connector's label, which is
// what keys the full model's sources object.
func sourceRef(s message.Source) string {
	return s.Label
}

// deltas marshals values as one delta per context, in the order the
// values came.
func deltas(values []message.SingleValueMapped) [][]byte {
	order := make([]string, 0)
	byContext := make(map[string]*delta)
	for _, v := range values {
		d := byContext[v.Context]
		if d == nil {
			d = &delta{Context: v.Context}
			byContext[v.Context] = d
			order = append(order, v.Context)
		}
		d.Updates = append(d.Updates, deltaUpdate{
			SourceRef: sourceRef(v.Source),
			Source:    deltaSource{Label: v.Source.Label, Type: v.Source.Type},
			Timestamp: v.Timestamp.UTC(),
			Values:    []deltaValue{{Path: v.Path, Value: v.Value}},
		})
	}
	result := make([][]byte, 0, len(order))
	for _, context := range order {
		payload, err := json.Marshal(byContext[context])
		if err != nil {
			logger.GetLogger().Warn("Could not marshal a delta", zap.Error(err))
			continue
		}
		result = append(result, payload)
	}
	return result
}
