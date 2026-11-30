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

## Site enrollment

- Put two TLS-verified, narrowly scoped kubeconfigs in a mounted Secret
  as `pri` and `fo`. They need direct API access independent of the databases
  and Warpgate. The action never uses an exec plugin or depends on a local
  kubeconfig context. The kubeconfig identities must be able to read the
  database resources, run commands in the named probes and database pods,
  replace the selected proxies, and update only the delegated resources.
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
| PostgreSQL | `pooler` |
| PXC | `channel`, `replicaChannel` with site-specific TLS-verified upstreams, `preserveUsers` |

Each gate entry carries its Cilium policy `name` and complete `closed` and
`open` specs. The ordinary probe command `/probes/check-gates` receives the
expected state and must test every relevant direct and proxy path before
printing that state. The scoped writer probe `/probes/check-writer` must
perform a TLS-verified write through each of the engine's aliases,
then return exactly the provided marker. Keep those fixture contracts
and the inventory versioned together.

Use `profile.py --engine postgres` or `--engine pxc` with a pinned image
containing kubectl and Python 3.10 or later. Submit a planned request with the current
`status.operationToken`. A failed gate holds the operation. Establish the
current engine roles and client admission before repairing a partial
handoff.

PXC samples standby before primary and rejects standby-only GTIDs before
touching the client gates.
Resolve and verify any differences through the engine's recovery procedure.
CNPG requires a fresh demotion token with the original system ID and
timeline and a shutdown checkpoint covering the final flushed WAL.
