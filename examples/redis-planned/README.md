# Planned Redis handoff rehearsal

This fixture uses two disposable Redis instances with AOF and one Sentinel
per site. The app account has access to drill keys. The two data instances
share credentials for replication and use persistent config and ACL files.
Each Sentinel uses its own monitoring account with no permission to change
replication roles. A standalone Sentinel can otherwise attempt to correct
replica topology even when it lacks election quorum.

Provide the same `redis-drill-auth` Secret with independent `admin`, `app`,
`observer`, and `sentinel` passwords in the dedicated namespace at both sites. Render
`fixture.py` once for each site, choosing the existing StorageClass and the
same pinned Redis image. Pass both Cilium cluster identities for the
two-cluster fixture. Without them, the fixture uses ordinary cluster DNS and
both site manifests can run in one disposable cluster.

On the coordinator, mount `handoff.sh` from an immutable ConfigMap named
`redis-drill-actions`. Apply the output of `profile.py`. Set its DNS suffix to
`svc.cluster.local` for a single-cluster drill. Use the operator with leader
election enabled.

Run `client.cjs` with ioredis 6.0.0 in the coordinator namespace, using
`SENTINEL_HOST=sentinel-active`, `APP_PASSWORD`, and `SENTINEL_PASSWORD`.
For the mesh fixture, label the pod with `app=redis-drill-client` and
`s24.dev/trusted-mesh-access=true`. Observe the original client acquire
its short-lived drill lease and complete a write before submitting the
operation. After the connection moves, the client acquires a fresh lease
before resuming writes. The previous lease can delay this until its TTL
expires. The process logs the writer and its PID after its first guarded
write at each endpoint. Keep the same process open through both directions.

Use the published `status.operationToken` to request `mode: Planned` with
`target: Failover`. Wait for `status.lastCompletedOperation` to record that
request and for the original client to write through the promoted service.
Restart the old writer and check that it is still following the new writer,
that app authentication is disabled there, and that a write with operator
credentials returns `READONLY`. Repeat with a fresh token and
`target: Primary`. Tear down only the drill workloads and their volumes.

The runbook assumes one known replica and the dedicated app account is the
only application write path. An ACL fence closes that path to existing
connections and persists across restart. A shared Redis release also needs
proof of Sentinel fencing, all client and lease-holder fences, and persistence
on the specific replica when the source has multiple replicas.
