# Planned PostgreSQL and PXC profiles

These profiles are candidates for an enrolled site pair. They need the
delegated role values, gates, probes and independent Kubernetes credentials
described below. Rehearse a pair in both directions before enrolling a shared
datastore.

Run the coordinator on the failover site with its cluster role set to failover. The renderer emits a coordinated
`FailoverService` with explicit aliases on both sites. PostgreSQL switches
its pooled and direct aliases in the same operation. PXC switches the
writer alias. The pre-action fences both sites, disconnects old proxy and
SQL sessions, and switches the engine. The post-action verifies both client
paths and reverse replication before opening application admission.

To adopt an existing MySQL alias, pass its Service name with `--pxc-alias`
and its namespace with `--namespace`. Keep the Job inputs in that namespace
and grant the Job access to the database resources in `db`. If the existing
primary Service points straight to a local HAProxy name, pass that name as
`--pxc-peer-primary-address` to preserve the primary alias's destination
until the first planned handoff.

## Site enrollment

- Mount the primary site's rotating scoped kubeconfig as `kubeconfig` in
  the credential Secret. Verify direct API access independent of the
  databases and Warpgate. The standby Job uses its projected ServiceAccount
  token and the local Kubernetes CA. Each identity needs permissions for
  the named database resources, probes and role delegates, and for
  disconnecting the selected proxies.
- Add `k8s-failover.zyno.io/alias-owner` to each existing alias and arrange
  for the GitOps owner to preserve the live ExternalName value.
- Supply dedicated ConfigMaps for Helm values defining just the CNPG
  `extraSpec.replica` or PXC `pxc.replicationChannels` fields. Set annotation
  `k8s-failover.zyno.io/role-owner` to `postgres` or `pxc`. Reference them
  from the HelmRelease's `valuesFrom` and remove inline fields that would
  override them. Leave their watch/reconciliation active during handoffs.
  GitOps must preserve their live values.
- Install both engines' Cilium gates and preserve the needed operator,
  replication and health traffic. Annotate the gates with
  `k8s-failover.zyno.io/gate-owner`. Use the site's ordinary client probe
  to verify the closed and open states. Preserve an explicit TLS-verified
  writer probe lane while the normal client gate is closed.
- Prepare a disposable witness database with a single row `id=1` in a
  `k8sfm_handoff_witness` table and a `marker` column that accepts a 32-character
  string. The profile writes this row at the target and waits for the
  exact value at the former writer before allowing clients back in.

The immutable runbook ConfigMap contains `handoff.py` and `sites.json`. The
inventory has keys `pri` and `fo` with the fields below.

| Scope | Required fields |
| --- | --- |
| Site | `namespaceUID` for the database namespace |
| Per engine | `instance`, `roleValues`, `helmRelease`, `gatePolicies`, `gateProbe`, `writerProbe`, `witnessDatabase` |
| PostgreSQL | `pooler`, `meshGateHosts` for the pooled and direct exported Services |
| PXC | `channel`, `replicaChannel` with site-specific TLS-verified upstreams, `preserveUsers` |

Each gate entry carries its Cilium policy `name` and complete `closed` and
`open` specs. Mount `probe.py` and the site-specific `endpoints.json` into
the probe Pods at `/probes`. The ordinary gate probe uses every relevant
direct and proxy target from `gates` and first verifies an independent
`control` endpoint stays reachable. All endpoints use `host` and `port`.
The PostgreSQL probe uses this image's packaged script and psql. Run its
ordinary probe with `gateProbeNamespace` set to the application-side
namespace. Both sites check the destination's exported pooled and direct
Services, including after the old pooler Pods are replaced.
The scoped writer probe uses the `writers` list and the witness
`database`. Mount the client trust chain at `/db-trust/ca.crt` and supply
its scoped `SQL_PROBE_USER` and `SQL_PROBE_PASSWORD`. The writer probe
needs the corresponding psql or mysql client. It verifies TLS and writes
the given marker through each alias before printing that marker.
Version the probe inventory with the profile.

Set `writerProbeCommand` to an explicit executable and arguments when
the writer probe uses a native SQL client container. The action appends
`write <marker> <target-instance>`. The probe must TLS-verify the alias,
confirm the selected instance, and print the committed marker.

Use `profile.py --engine postgres` or `--engine pxc` with a pinned image
containing kubectl and Python 3.10 or later. Submit a planned request with the current
`status.operationToken`. A failed gate holds the operation. Establish the
current engine roles and client admission before repairing a partial
handoff.

The default-branch image workflow publishes
`ghcr.io/zyno-io/k8s-failover-manager-sql-handoff`. Use its digest with
`--action-program /opt/k8s-failover-manager/handoff.py` and mount only the
site inventory in the runbook ConfigMap.

PXC samples standby before primary and rejects standby-only GTIDs before
touching the client gates.
Resolve and verify any differences through the engine's recovery procedure.
Run `handoff.py <engine> preflight` with the mounted inventory and standard
source and target variables to verify API identity, delegation, engine roles,
and replication position without changing either site.
During handoff the source is made read-only, the receiver catches up, and
the source replica role is persisted before promotion. Both sides remain
fenced during the brief reciprocal replication configuration. The action
checks the GTID boundary again after persisting that role.
CNPG requires a fresh demotion token with the original system ID and
timeline and a shutdown checkpoint covering the final flushed WAL.
