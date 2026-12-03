# Checkpoint event storage

Run checkpoint events are public inspection data. New `run.<status>` checkpoint
events use envelope `version: 2` and payload `event_version: 2`. Their payload
contains run identity, optional origin identity, execution generation, workflow
reference, status, start/finish timestamps and optional failure class/error.
The event type and global sequence cursor retain their existing meaning.

These transitions deliberately omit job results, run outputs and normalized
usage. Inspect the authoritative run/execution records and attempts for those
values. Recovery continues to use those records, never the event stream. Both
aggregate record updates and their compact event remain in the existing
checkpoint transaction, with the same ownership and control arbitration.
The pending-input resume path also emits a compact `run.waiting` event without
admitting a new execution generation.

Previously retained full-run payloads remain unchanged and are returned with
envelope `version: 1`. Specialized admission, claim, resume and control events
also retain version 1. Readers must select the payload contract by envelope
version and type; a version-2 checkpoint payload is not a `Run`. The persisted
`event_version` marker supplies that distinction on reopen without changing the
database schema or rewriting historical events. Existing diagnostic redaction
still happens before persistence.

The writer places the marker first, retaining the exact JSON prefix
`{"event_version":2,`. Inspection checks only this fixed prefix for `run.*`
events rather than scanning old full-run payloads while holding the store's
single SQL connection. This check identifies the stored framing and does not
validate JSON; event data continues to be returned as retained. Consumers may
decode payload JSON normally after choosing the envelope version.

## Bounded growth measurement

`TestCheckpointEventGrowth` saves one additional completed job per checkpoint,
each with a fixed 1,024-byte output, using disposable SQLite databases. Its
fixed run ID and timestamps isolate growth from incidental metadata. A local
run produced these byte counts:

| Jobs/checkpoints | Compact progress events | Former full-run event encoding | Aggregate serialization | Two aggregate record writes | Closed database |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 100 | 17,600 | 5,633,500 | 5,633,500 | 11,267,000 | 737,280 |
| 200 | 35,200 | 22,387,000 | 22,387,000 | 44,774,000 | 1,105,920 |
| 400 | 70,400 | 89,254,000 | 89,254,000 | 178,508,000 | 1,822,720 |

Compact progress-event payload bytes double when job count doubles. The former
event column sums `json.Marshal(run)` for the identical fixture; it is an
encoding comparison, not a second database run. Aggregate serialization sums
the actual checkpoint codec's output lengths once per save. Each save still
writes those bytes to both `runs.record` and `executions.record`; that column
counts logical record bytes, excluding admission, SQLite pages, WAL and other
SQL overhead. Closed database size is measured after closing SQLite and can
vary with SQLite's page allocation. This fixture does not measure latency or
physical device write amplification.

The aggregate checkpoint codec and record layout remain unchanged. Their
quadratic cumulative serialization/write volume is a separate persistence
tradeoff; this change only removes repeated aggregates from retained events.
Incremental job storage is deferred rather than changing recovery authority
and atomic checkpoint semantics as part of this event change.
