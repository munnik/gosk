# The outbox beside the count protocol

> Kept as the record of an intermediate stage. The `transfer-outbox-bridge`
> branch this describes was merged into `master` as PR #28 on 2026-10-24
> and nothing is built from it since; PR #33 (2026-10-31) then brought the
> full outbox, with the migrations that drop the `transfer_*` tables and
> the `uuid` columns, so `master` no longer runs the count protocol at all
> and the only `gosk transfer` subcommands left are `send`, `receive`,
> `seed` and `digest`. `DEPLOY_OUTBOX.md` is the plan that took the fleet
> from this stage to that one.

The bridge was `master` plus the transfer outbox, with nothing taken away.
It existed so that the fleet could run both transfer protocols at once,
towards two servers:

- `gosk transfer respond` on a vessel kept answering the central server's
  count protocol (`gosk transfer request`), as it always had;
- `gosk transfer send` on the same vessel, from the same database, delivered
  each minute of mapped data to a second server running `gosk transfer
  receive`, which stored and acknowledged it.

What it carried from the `transfer-outbox` branch: `database/outbox.go`,
`transfer/{outbox,send,receive,seed,digest,digest_respond,validate}.go`, the
`outbox` and `external_migrations` options of the database configuration,
the MQTT client's persistent sessions and subscription checks, the writer's
retry backoff and the migration retry. The three migrations that create
`transfer_outbox`, `transfer_received` and the epoch tables are on `master`
as well, see "Going back".

What it left out, on purpose: the migrations that drop the `transfer_*`
tables and the `uuid` columns, the removal of the uuid from every message,
and the columnstore migrations. The old protocol needed the first two, and
the third was a decision of its own (`DEPLOY_OUTBOX.md`, step 1). All three
are on `master` since PR #33.

## What running both meant

- The vessel's mapped writer did the outbox bookkeeping (`outbox: true`),
  so every gosk process on the vessel had to be the bridge build. The
  message format was unchanged from `master`, so a mixed pipeline still
  worked, but only the bridge's writer marked buckets.
- The two protocols share nothing but the database. The responder reads
  `mapped_data` by uuid, the sender by time; neither writes what the other
  reads.
- Only one server may acknowledge. An acknowledgement lets the vessel forget
  the minute, so a second acknowledging receiver would split the fleet's
  data between the two servers. The server that runs the count protocol
  runs no receiver.
- The MQTT client keeps a persistent session, under a stable client id, only
  for the outbox roles (`mqtt.sessionRoles`). A vessel runs two `write mqtt`
  processes against the same broker with the same username, and a derived
  client id for those would have them disconnecting each other.
- Migration numbers: the bridge added no migration of its own - the three
  it needed were on `master` (see "Going back"). The newest was
  `20261020120000`. The full outbox's drop migrations were numbered
  `20261017120100` and `20261017120200` at the time, which sort below
  that, and golang-migrate would have skipped them on a database that ran
  the bridge. They were renumbered `20261031130000` and `20261031130100`
  for PR #33, and that is what they are called on `master`.

## Going back

`master` carried the same three migrations since "The outbox tables, ahead
of the outbox" (its PR #30), and had to be deployed before the bridge was:
golang-migrate refuses to start from a schema version the binary has no
migration for, and a deploy that is rolled back to an older build - which
deploy-rs does on its own when an activation fails - would otherwise leave
every gosk process refusing the database. With the tables on both sides,
the two builds replaced each other freely, and going back was deploying
`master` again: `transfer_outbox` simply stopped being written. None of
this applies to a `master` from PR #33 on, whose drop migrations are the
irreversible step `DEPLOY_OUTBOX.md` is about.

Only a `master` build from before PR #30 did not know the version, and
only for one of those did the database need its version set back first,
in the gosk user's schema:

```sql
UPDATE schema_migrations SET version = 20261015120000, dirty = false;
```

Set it forward again (`version = 20261020120000`) before deploying any
build that has the three migrations - the bridge or a `master` from PR
#30 on - or that build runs them a second time, fails on the sequence that
already exists, and leaves the schema marked dirty.
