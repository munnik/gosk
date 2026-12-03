# The Signal K server in `gosk write signalk`

`gosk write signalk` serves the data of a vessel as a
[Signal K 1.7.0](https://signalk.org/specification/1.7.0/doc/) server: the
REST API, the WebSocket stream with the subscription protocol, and the
History API that signalk-server defines beside the specification. This
is what a client can expect, and what it cannot.

The process reads mapped data from nanomsg (the `rateLimit` stage on a
vessel node), keeps the latest value per context and path in a cache,
and has a PostgreSQL/TimescaleDB connection to the same database the
`write postgresql` stage fills. Its configuration is `SignalKConfig` in
`config/main.go`: `url` to listen on, `self_context`
(`vessels.urn:mrn:imo:mmsi:244770688`), `database` and `cache`.

## Discovery and REST

| Request | Answer |
|---|---|
| `GET /signalk` | The discovery document: `endpoints.v1` with `version` 1.7.0, `signalk-http` and `signalk-ws` (https/wss when `X-Forwarded-Proto: https`), and `server` `{id: gosk, version: <gosk version>}`. |
| `GET /signalk/v1/api/` (or without the slash) | The full model: `version`, `self`, `vessels`, `sources`. |
| `GET /signalk/v1/api/<path>` | The part of the model at that path, any depth; `vessels/self` stands for the configured vessel. 404 when there is nothing there. |
| `GET /signalk/v1/api/vessels/<id>/<path>/meta` | The `units` and `description` of any vessel key the specification defines, whether a value was ever seen or not. |
| `PUT` anything | 405 with the response envelope: gosk only reports, it acts on nothing. |
| `/signalk/v1/auth/*`, `/signalk/v1/access/*` | 501 with the envelope: no authentication, no device access requests (the specification allows that, as long as the server says 501). |
| `/signalk/v1/snapshot`, `/signalk/v1/playback` | 501 with the envelope (both optional in the specification). |

A leaf of the model is `{value, timestamp, $source, source: {label, type}, meta}`:
`timestamp` in UTC, `$source` the connector label that keys the top-level
`sources` object, `meta` when the specification knows the path. The
vessel's `mmsi` and `name` sit at its root. The cache keeps one value per
context and path, so a leaf never has the multiple-source `values`
object.

## The stream

`GET /signalk/v1/stream` upgrades to a WebSocket. The server sends the
hello first: `{name: gosk, version: 1.7.0, timestamp, self, roles:
[master, main]}`. Then deltas:

```json
{"context": "vessels.urn:mrn:imo:mmsi:244770688",
 "updates": [{"$source": "GPS", "source": {"label": "GPS", "type": "NMEA0183"},
              "timestamp": "2026-12-02T10:00:00Z",
              "values": [{"path": "navigation.speedOverGround", "value": 2.5}]}]}
```

Static vessel data comes as the specification has it, with an empty
path: `{"path": "", "value": {"mmsi": "244770688", "name": "Lambert"}}`.
A client that only wants values skips it.

Options on the URL: `?subscribe=self|all|none` (default `self`),
`?sendCachedValues=true|false` (default `true`: the current values of
what is subscribed are sent on connect and on every subscribe). An
unsupported value is refused with 400.

The first value of every leaf on a connection is preceded by a meta
delta for it when the specification knows the path, as the specification
requires of a server that sends meta:

```json
{"context": "vessels.urn:mrn:imo:mmsi:244770688",
 "updates": [{"timestamp": "2026-12-02T10:00:00Z",
              "meta": [{"path": "navigation.speedOverGround", "value": {"units": "m/s", "description": "..."}}]}]}
```

Subscription messages follow the specification:

```json
{"context": "vessels.self", "subscribe": [{"path": "navigation.*", "period": 1000, "policy": "ideal", "minPeriod": 200}]}
{"context": "*", "unsubscribe": [{"path": "*"}]}
```

`path` matches segment by segment; `*` in the middle is one segment, `*`
at the end the rest. `context` is exact, `vessels.*` or `*`;
`vessels.self` is the configured vessel. `period` and `minPeriod` are
milliseconds (1 to a day). Policies: `instant` sends every value as it
comes, never faster than `minPeriod` (the newest value wins while
waiting); `ideal` (the default) does the same and repeats the last value
after `period` when nothing new came; `fixed` sends the last value every
`period` only. Where several subscriptions cover a path their eager
parts combine, so none receives less than it asked for. The
`?subscribe=` stream is a subscription too (instant, everything), which
an unsubscribe of `*` removes. An unsubscribe removes subscriptions made
with the same context and path patterns, as signalk-server does; a
narrower path cannot be carved out of `*`.

Refused (logged, not subscribed): `format` other than `delta`, an unknown
`policy`, a period that is zero, negative, fractional below a millisecond
or over a day.

Requests in the stream get the envelope: `put` 405, `login`, `validate`,
`logout`, `accessRequest` 501, `query` 404; `requestId` is echoed. A
delta a client sends is ignored. A client that stops reading gets no
further frames queued once 256 wait for it: its scheduler waits, its
inbox of 1024 messages fills and later messages for that connection are
dropped, until the client reads again or a frame to it fails to go out
within 15 seconds, which closes it; answering pings does not extend that.

## The History API

As [signalk-server](https://github.com/SignalK/signalk-server) defines it
(the specification has no history chapter), under both
`/signalk/v1/history/` and `/signalk/v2/api/history/`:

```
GET .../history/values?context=&from=&to=&duration=&paths=&resolution=
GET .../history/paths?context=&from=&to=&duration=
GET .../history/contexts?from=&to=&duration=
```

- `context`: absent, `self` or `vessels.self` is the configured vessel;
  anything else is used as given (another vessel on a central server).
  For `/paths` an absent context means every context, as the reference
  provider's does.
- `from`, `to` RFC 3339, both inclusive; `duration` in seconds or ISO
  8601 (`PT1H`, `P1D`, `P1W`; years and months refused). Combinations as
  signalk-server: from+to, from+duration, to+duration, from alone (to is
  now), duration alone (to is now).
- `paths`: comma separated `path[:method]`, at most 50. Methods
  `average` (default), `min`, `max`, `first`, `last`, `mid`;
  `navigation.position` defaults to `first`. `sma`, `ema`,
  `middle_index`, a `|sourceRef` filter and `sourcePolicy` are refused
  with 400 rather than approximated: every source of a path is
  aggregated together.
- `resolution`: whole seconds (`10`) or `10s`, `1m`, `1h`, `1d`; absent
  gives about a thousand buckets. At most 2000 buckets per request, else
  400.

The answer:

```json
{"context": "vessels.urn:mrn:imo:mmsi:244770688",
 "range": {"from": "2026-12-02T09:00:00Z", "to": "2026-12-02T10:00:00Z"},
 "values": [{"path": "navigation.speedOverGround", "method": "average"},
            {"path": "navigation.position", "method": "last"}],
 "data": [["2026-12-02T09:00:00.000Z", 2.5, [4.866, 51.700]],
          ["2026-12-02T09:00:10.000Z", 2.6, null]]}
```

Columns are in request order (a path may appear twice with different
methods). Rows are TimescaleDB `time_bucket` starts, aligned to
multiples of the resolution since 2000-01-03 UTC, so the first row can
start before `from`. A bucket in which none of the columns has a value is
not emitted; within a row a missing column is `null`. Positions are
`[longitude, latitude]`; strings (`navigation.state:last`) as stored;
`average`/`min`/`max`/`mid` of a non-numeric path are `null`.

Averages of angles are circular means: in `[0, 2π)` for
`courseOverGround*`, `heading*`, wind `direction*`, current `set*`,
`bearing*`; in `(-π, π]` for wind `angle*`, `rudderAngle`, `leewayAngle`,
`magneticVariation`, `magneticDeviation`. Opposite directions in one
bucket have no mean and give `null`. `rateOfTurn` and everything else
is the plain mean.

The rows are read raw from the hypertables, never from the 5 min/1 hour
continuous aggregates beside gosk's schema on the servers: those cast
through a function that drops every negative sample. Measured on a
vessel node: 1 h at 10 s in 50 ms, 24 h at 5 min in 350 ms, 7 days at
1 h in 2.5 s. Four queries run at once, each cancelled with its client
and bounded by a 60 s `statement_timeout`; 504 when it runs out, 500 on
a database failure, 400 `{"error": "..."}` for anything invalid.

## Not implemented

Optional in the specification, and answered as it prescribes for a server
without them:

- Acting on PUT (405), authentication and device access requests (501),
  snapshot and playback (501).
- The TCP and UDP streams (MAY).
- mDNS/DNS-SD advertising (SHOULD; the nodes serve behind nginx on
  localhost).

Left out, where the specification would have it:

- The multiple-source `values` object on a leaf, and a subscription to
  one source of a path (`path.values[source]`): the cache keeps one value
  per context and path.
- Notifications raised from meta `zones` (no zones are configured; gosk's
  own notification paths come from the mapper).
- The `format: full` subscription (refused, see above).
- Metadata for keys outside `vessels` (aircraft, aton, sar): the table
  holds the vessel keys only.
- Meta is not resent while a connection remembers it was sent, since the
  specification's meta never changes and there is no per-vessel meta
  (zones, display names) to change it. The memory holds 4096 leaves;
  past that it starts over and a leaf's meta precedes its next value
  again.
