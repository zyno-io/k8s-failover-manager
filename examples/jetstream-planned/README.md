# Planned JetStream and TailJet rehearsal

The profile uses two disposable JetStream domains, two copies of the TailJet
relay and one disposable MySQL writer shared by the relays. It takes an
in-memory snapshot of one bounded staging stream, including its durable
consumer state. It expects the primary to have three brokers and the
failover site one. Both sites may also run in one disposable cluster
using `--dns-suffix svc.cluster.local` on the profile.

Prepare dedicated namespaces and create the same `jetstream-drill-auth`
Secret at both sites. Use independent random hexadecimal values for the
keys `mysql-root`, `control-db`, `relay-pri`, `relay-fo`, `nats-manage`,
`nats-publish`, and `nats-consume`. The fixture SQL account privileges and
authentication settings are for the disposable MySQL server. The publisher,
consumer, and management accounts are separate inside each canary broker.

Render `fixture.py` for each site with the chosen storage class and pinned
NATS, MySQL 8.4, and TailJet images. Within a Cilium mesh, supply the local and
peer cluster names. The fixture exports the client endpoints and permits
their test identities. Broker routes stay within the local site. Wait for
the broker and MySQL StatefulSets and primary TailJet to be ready. The
standby TailJet should stay unready with its SQL login locked.

On the coordinator, mount `handoff.py` from an immutable ConfigMap named
`jetstream-drill-actions`. Build a ZIP from the packages in
`requirements.txt`, with `nats/` and `pymysql/` at its root. Mount the
archive as `packages.zip` in a second immutable ConfigMap named
`jetstream-drill-deps`. Use the same Python 3.13 or newer image for seeding
and both handoffs.

Render and apply `profile.py --seed` with a unique run ID and wait for the
Job to succeed. It publishes event 1 through TailJet and commits its SQL
receipt before closing the consumer without acknowledging the message.
Apply the profile with the same inputs and omit `--seed`. Submit a planned
operation using the current `status.operationToken` and `target: Failover`.
After completion, request `target: Primary` with the new token.

The restore step locks the old relay's SQL login, ends its existing sessions,
pauses the old durable, and verifies the old publisher cannot append to the
frozen stream. Restore waits for the stream and durable consumer replicas
to converge. The consumer stays paused while the action checks its delivered
position, acknowledgment floor, and pending state against the source.
The target consumes the deliberately unacknowledged event with no second
SQL receipt. TailJet then publishes
through its own identity from the saved GTID position, and the consumer
records and double-ACKs the next event. The post-publication Job checks
the alias through the consumer identity. The return path replaces only
the same fixture's parked stream after verifying its recorded boundary.

Inspect the two `FailoverEvent` records and expect three events and three
unique receipts. Restart the demoted relay in each direction and verify
its SQL login remains locked. Remove the dedicated namespaces and their
volumes after the rehearsal. If an action fails, inspect the active
transition and its Job logs before changing either site's state.

This implements the snapshot path for one small rehearsal stream. Shared
broker acceptance also requires NACK ownership, admission controls for
real publishers and consumers, and a protected snapshot location.
