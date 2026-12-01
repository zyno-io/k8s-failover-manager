"""Planned CNPG and PXC actions for pre-enrolled, delegated SQL clusters."""

import base64
from dataclasses import dataclass
import json
import os
from pathlib import Path
from tempfile import TemporaryDirectory
import re
import subprocess
import sys
import time
from uuid import uuid4

NS = "db"
IDENTIFIER = re.compile(r"[a-z][a-z0-9_]*")
GTID = re.compile(r"[A-Za-z0-9:,_-]+")


def require(ok, reason):
    if not ok:
        raise RuntimeError(reason)


class CommandFailed(RuntimeError):
    pass


@dataclass(frozen=True)
class Site:
    key: str
    config: dict
    kubeconfig: str = ""

    def kubectl(self, *args, timeout=30):
        command = ["kubectl", f"--kubeconfig={self.kubeconfig}", "-n", NS, *args]
        result = subprocess.run(command, text=True, capture_output=True, timeout=timeout, check=False)
        if result.returncode:
            raise CommandFailed(f"{self.key} {' '.join(args[:2])}: {result.stderr.strip()}")
        return result.stdout.strip()

    def get(self, kind, name=None, *options):
        args = ["get", kind]
        if name:
            args.append(name)
        return json.loads(self.kubectl(*args, *options, "-o", "json"))

    def change(self, kind, obj, path, value):
        metadata = obj["metadata"]
        patch = [
            {"op": "test", "path": "/metadata/uid", "value": metadata["uid"]},
            {"op": "test", "path": "/metadata/resourceVersion", "value": metadata["resourceVersion"]},
            {"op": "add", "path": path, "value": value},
        ]
        self.kubectl("patch", kind, metadata["name"], "--type=json", "-p", json.dumps(patch))

    def check_identity(self):
        namespace = self.get("namespace", NS)
        require(namespace["metadata"]["uid"] == self.config["namespaceUID"],
                f"{self.key} kubeconfig does not identify the expected database namespace")

    def owner(self, engine):
        instance = self.config[engine]["instance"]
        kind = "clusters.postgresql.cnpg.io" if engine == "postgres" else "perconaxtradbclusters.pxc.percona.com"
        return self.get(kind, instance)

    def values(self, engine):
        config = self.config[engine]
        name = config["roleValues"]
        release = self.get("helmreleases.helm.toolkit.fluxcd.io", config["helmRelease"])
        spec = release["spec"]
        root, field = ("extraSpec", "replica") if engine == "postgres" else ("pxc", "replicationChannels")
        require(any(ref.get("kind") == "ConfigMap" and ref.get("name") == name
                    and ref.get("valuesKey", "values.yaml") == "values.yaml"
                    and not ref.get("targetPath") for ref in spec.get("valuesFrom", [])),
                "HelmRelease does not consume the delegated role values")
        require(field not in spec.get("values", {}).get(root, {}), "inline Helm values override the delegated role")
        require(not spec.get("suspend"), "the chart owner is suspended")
        values = self.get("configmap", name)
        require(values["metadata"]["annotations"]["k8s-failover.zyno.io/role-owner"] == engine,
                "chart role configuration is not delegated to this profile")
        return values

    def publish_role(self, engine, role):
        values = self.values(engine)
        writing = {"extraSpec": {"replica": role}} if engine == "postgres" else {"pxc": {"replicationChannels": role}}
        require("values.yaml" in values.get("data", {}), "delegated role values key is missing")
        self.change("configmap", values, "/data/values.yaml", json.dumps(writing))
        # Older helm-controllers do not watch HelmRelease valuesFrom sources.
        release = self.config[engine]["helmRelease"]
        self.kubectl("annotate", "helmreleases.helm.toolkit.fluxcd.io", release,
                     f"reconcile.fluxcd.io/requestedAt={uuid4().hex}", "--overwrite")

    def set_gate(self, engine, state):
        policies = self.config[engine]["gatePolicies"]
        require(policies, "no client gates in the topology")
        for policy in policies:
            current = self.get("ciliumnetworkpolicies.cilium.io", policy["name"])
            require(current["metadata"]["annotations"]["k8s-failover.zyno.io/gate-owner"] == engine,
                    f"{policy['name']} is not delegated to this profile")
            if current["spec"] != policy[state]:
                # Use a fresh resource version so drift cannot be overwritten.
                self.change("ciliumnetworkpolicies.cilium.io", current, "/spec", policy[state])

    def guard_gates(self, engine, expected, host=None):
        # Test from an ordinary client path using a probe with a fixed identity.
        # Its exit status must distinguish policy rejection from tooling errors.
        config = self.config[engine]
        namespace = config.get("gateProbeNamespace", NS)
        probe = config["gateProbe"]
        args = ["--namespace", namespace, "exec", f"pod/{probe}", "--", "python3",
                "/probes/probe.py", engine, "gates", expected]
        if host:
            args.append(host)
        result = self.kubectl(*args, timeout=45)
        require(result == expected, f"{self.key} client admission was not observed as {expected}")

    def app_writes(self, engine, operation, instance):
        probe = self.config[engine]["writerProbe"]
        native = self.config[engine].get("writerProbeCommand")
        if native:
            command = [*native, "write", operation, instance]
        else:
            command = ["python3", "/probes/probe.py", engine, "writer", operation, instance]

        def write_probe():
            result = self.kubectl("exec", f"pod/{probe}", "--", *command, timeout=75)
            require(result == operation, f"{self.key} DNS/TLS and write probe did not confirm the operation")
            return True

        if engine == "postgres":
            # The writer can become writable before PgBouncer reconnects to
            # it. Retry the same disposable marker while admission is closed.
            wait_for(write_probe, f"{self.key} PostgreSQL pooled and direct writes did not become ready", timeout=170)
        else:
            write_probe()


def wait_for(check, reason, timeout=260):
    deadline = time.monotonic() + timeout
    last_error = None
    while time.monotonic() < deadline:
        try:
            result = check()
            if result:
                return result
        except (CommandFailed, subprocess.TimeoutExpired) as err:
            last_error = err
        time.sleep(3)
    raise RuntimeError(f"{reason}. Last API/SQL error: {last_error}")


def verify_admission(site, peer, engine, expected):
    site.guard_gates(engine, expected)
    if engine == "pxc":
        peer.guard_gates(engine, expected, host=site.config["pxc"]["meshGateHost"])
    if engine == "postgres":
        for host in site.config[engine]["meshGateHosts"]:
            peer.guard_gates(engine, expected, host=host)
    return True


def pg_query(site, instance, sql, database="postgres"):
    require(IDENTIFIER.fullmatch(database), "invalid PostgreSQL database")
    return site.kubectl(
        "exec", f"pod/{instance}", "-c", "postgres", "--", "psql",
        "-X", "-qAt", "-v", "ON_ERROR_STOP=1", "-U", "postgres", "-d", database,
        "-c", "SET statement_timeout='10s'; " + sql,
    )


def pg_role(site):
    obj = site.owner("postgres")
    identity = obj["spec"]["replica"].get("self", obj["metadata"]["name"])
    primary = obj["status"]["currentPrimary"]
    state = pg_query(site, primary, """
      SELECT json_build_object(
        'recovery', pg_is_in_recovery(),
        'system', (pg_control_system()).system_identifier::text,
        'position', CASE WHEN pg_is_in_recovery() THEN pg_last_wal_replay_lsn() ELSE pg_current_wal_flush_lsn() END,
        'timeline', (pg_control_checkpoint()).timeline_id
      )
    """)
    return obj, identity, json.loads(state)


def lsn_number(value):
    hi, low = value.split("/")
    return (int(hi, 16) << 32) + int(low, 16)


def disconnect_proxy(site, selector, deployment=None):
    old = site.get("pods", None, "-l", selector)["items"]
    require(old, f"no proxy instances to drain for {selector}")
    if deployment:
        site.kubectl("rollout", "restart", f"deployment/{deployment}")
    else:
        for pod in old:
            site.kubectl("delete", "pod", pod["metadata"]["name"], "--wait=false")
    old_uids = {pod["metadata"]["uid"] for pod in old}

    def replaced():
        current = site.get("pods", None, "-l", selector)["items"]
        return bool(current) and not any(pod["metadata"]["uid"] in old_uids for pod in current)

    wait_for(replaced, f"old connections remain on {selector}")


def pg_drain(site, peer, cluster):
    pooler = site.config["postgres"]["pooler"]
    pooler_spec = site.get("poolers.postgresql.cnpg.io", pooler)["spec"]["pgbouncer"]
    require(not pooler_spec.get("authQuerySecret")
            and not pooler_spec.get("authQuery")
            and not any(pooler_spec.get("parameters", {}).get(key) for key in ("auth_user", "auth_dbname")),
            "PostgreSQL drain requires the built-in PgBouncer authentication configuration")
    disconnect_proxy(site, f"cnpg.io/poolerName={pooler}", deployment=pooler)
    wait_for(lambda: verify_admission(site, peer, "postgres", "closed"),
             "former writer admission changed after pooler replacement")
    pods = site.get("pods", None, "-l", f"cnpg.io/cluster={cluster},cnpg.io/podRole=instance")
    instances = [pod["metadata"]["name"] for pod in pods["items"] if not pod["metadata"].get("deletionTimestamp")]
    require(instances, f"no PostgreSQL members found at {site.key}")
    for instance in instances:
        # A new pooler may keep its certificate-authenticated password lookup
        # connection open while its ordinary client ingress is fenced.
        app_sessions = """
          backend_type='client backend' AND client_addr IS NOT NULL AND pid<>pg_backend_pid()
          AND (usename='cnpg_pooler_pgbouncer' AND datname='postgres' AND state='idle') IS NOT TRUE
        """
        pg_query(site, instance, f"SELECT pg_terminate_backend(pid, 5000) FROM pg_stat_activity WHERE {app_sessions}")
        remaining = f"""
          SELECT (SELECT count(*) FROM pg_stat_activity WHERE {app_sessions})
            + (SELECT count(*) FROM pg_prepared_xacts)
        """
        wait_for(lambda: pg_query(site, instance, remaining) == "0",
                 f"client sessions or prepared transactions remain on {instance}", timeout=20)


def pg_preflight(source, standby):
    b, bid, standby_state = pg_role(standby)
    a, aid, source_state = pg_role(source)
    require(not source_state["recovery"] and standby_state["recovery"]
            and source_state["system"] == standby_state["system"], "unexpected initial PostgreSQL role or system ID")
    require(source_state["timeline"] == standby_state["timeline"]
            and lsn_number(standby_state["position"]) <= lsn_number(source_state["position"]),
            "PostgreSQL replica position is outside the current writer timeline")
    require(a["spec"]["replica"]["primary"] == b["spec"]["replica"]["primary"] == aid,
            "the clusters disagree on the configured PostgreSQL writer")
    require(a["spec"]["replica"]["source"] == bid and b["spec"]["replica"]["source"] == aid,
            "the reverse PostgreSQL sources are not configured")
    return a, b, aid, bid


def pg_handoff(source, standby):
    a, b, aid, bid = pg_preflight(source, standby)
    pg_drain(source, standby, a["metadata"]["name"])
    a, _, source_state = pg_role(source)
    require(not source_state["recovery"], "source writer changed during drain")
    committed = lsn_number(source_state["position"])
    # The return leg may be reading WAL from the archive without streaming.
    pg_query(source, a["status"]["currentPrimary"], "SELECT pg_switch_wal()")
    wait_for(lambda: lsn_number(pg_role(standby)[2]["position"]) >= committed,
             "target did not reach the final flushed WAL position")

    old_token = a["status"].get("demotionToken")
    role = dict(a["spec"]["replica"], primary=bid, source=bid)
    role.pop("promotionToken", None)
    source.publish_role("postgres", role)

    def fresh_token():
        live = source.owner("postgres")
        require(live["metadata"]["uid"] == a["metadata"]["uid"], "source CNPG cluster was replaced")
        token = live["status"].get("demotionToken")
        if live["spec"]["replica"]["primary"] == bid and token and token != old_token:
            return token
        return None

    token = wait_for(fresh_token, "no fresh CNPG demotion token")
    decoded = json.loads(base64.b64decode(token, validate=True))
    require(str(decoded["databaseSystemIdentifier"]) == source_state["system"],
            "demotion token has another system ID")
    require(int(decoded["latestCheckpointTimelineID"]) == source_state["timeline"],
            "demotion token does not match the source timeline")
    require(lsn_number(decoded["latestCheckpointREDOLocation"]) >= committed,
            "demotion token predates the drained writer")
    live = standby.owner("postgres")
    require(live["metadata"]["uid"] == b["metadata"]["uid"] and live["spec"]["replica"]["primary"] == aid,
            "target changed after preflight")
    standby.publish_role("postgres", dict(live["spec"]["replica"], primary=bid, promotionToken=token))

    def primary_ready():
        obj, _, state = pg_role(standby)
        require(obj["metadata"]["uid"] == b["metadata"]["uid"], "target CNPG cluster was replaced")
        return (not state["recovery"] and obj["spec"]["replica"]["promotionToken"] == token
                and state["timeline"] > source_state["timeline"])

    wait_for(primary_ready, "target did not promote using the fresh demotion token")
    wait_for(lambda: pg_role(source)[2]["recovery"], "former primary did not demote")
    print("PostgreSQL switched timelines after the verified shutdown checkpoint")


def pxc_query(site, instance, sql):
    return site.kubectl(
        "exec", f"pod/{instance}", "-c", "pxc", "--", "sh", "-ec",
        'MYSQL_PWD="$MYSQL_ROOT_PASSWORD" exec mysql --connect-timeout=5 --batch --raw --skip-column-names -uroot -e "$1"',
        "mysql", sql,
    )


def pxc_members(site, obj):
    instance = obj["metadata"]["name"]
    pods = site.get("pods", None, "-l", f"app.kubernetes.io/instance={instance},app.kubernetes.io/component=pxc")
    members = sorted(pod["metadata"]["name"] for pod in pods["items"] if not pod["metadata"].get("deletionTimestamp"))
    require(len(members) == obj["spec"]["pxc"]["size"], f"{site.key} missing PXC members")
    return members


def pxc_state(site, member, *, require_super_readonly=False):
    result = pxc_query(site, member, """
      SELECT CONCAT_WS('|', @@global.read_only, @@global.super_read_only, REPLACE(@@global.gtid_executed, CHAR(10), ''));
      SHOW GLOBAL STATUS WHERE Variable_name IN ('wsrep_cluster_status','wsrep_local_state_comment');
    """).splitlines()
    readonly, super_readonly, gtid = result[0].split("|")
    status = dict(row.split("\t") for row in result[1:])
    require(status.get("wsrep_cluster_status") == "Primary" and status.get("wsrep_local_state_comment") == "Synced",
            f"{member} has not joined the primary Galera component")
    require(GTID.fullmatch(gtid), "invalid or empty executed GTID set")
    require(not require_super_readonly or super_readonly == "1",
            f"{member} lost its super-read-only fence")
    return readonly == "1" or super_readonly == "1", gtid


def channels(site, obj, primary):
    channel = site.config["pxc"]["channel"]
    require(IDENTIFIER.fullmatch(channel), "invalid replication channel name")
    channel_list = obj["spec"]["pxc"]["replicationChannels"]
    matching = [item for item in channel_list if item["name"] == channel]
    require(len(matching) == 1, "missing or duplicate cross-site replication channel")
    index = channel_list.index(matching[0])
    new = {"name": channel, "isSource": True}
    if not primary:
        replica = site.config["pxc"]["replicaChannel"]
        require(replica["name"] == channel and replica["isSource"] is False
                and replica["configuration"]["ssl"] is True
                and replica["configuration"]["sslSkipVerify"] is False and replica["sourcesList"],
                "reverse replication needs configured endpoints and verified TLS")
        new = replica
    return [new if i == index else value for i, value in enumerate(channel_list)]


def pxc_channel_shape(channels):
    """Account for false booleans omitted by the Percona API."""
    result = []
    for channel in channels:
        current = dict(channel, isSource=channel.get("isSource", False))
        if config := current.get("configuration"):
            current["configuration"] = dict(config, sslSkipVerify=config.get("sslSkipVerify", False))
        result.append(current)
    return result


def pxc_channels_match(site, intended):
    live = site.owner("pxc")["spec"]["pxc"]["replicationChannels"]
    return pxc_channel_shape(live) == pxc_channel_shape(intended)


def pxc_drain(site, instances):
    # Preserve the separately identified operator, replication and SST users.
    excluded = site.config["pxc"]["preserveUsers"]
    require(excluded and all(IDENTIFIER.fullmatch(value) for value in excluded), "invalid protected PXC users")
    system = [*excluded, "system user", "event_scheduler"]
    protected = ",".join(f"'{user}'" for user in system)
    selection = f"ID <> CONNECTION_ID() AND USER NOT IN ({protected})"
    for member in instances:
        ids = pxc_query(site, member, f"SELECT ID FROM information_schema.PROCESSLIST WHERE {selection}").splitlines()
        for session in ids:
            require(session.isdecimal(), "invalid MySQL session ID")
            try:
                pxc_query(site, member, f"KILL CONNECTION {session}")
            except CommandFailed as err:
                if "Unknown thread id" not in str(err):
                    raise
        remaining = f"""
          SELECT (SELECT COUNT(*) FROM information_schema.PROCESSLIST WHERE {selection})
            + (SELECT COUNT(*) FROM information_schema.INNODB_TRX);
        """
        wait_for(lambda: pxc_query(site, member, remaining) == "0", f"unsettled SQL work on {member}", timeout=20)
        # PXC rejects XA RECOVER when wsrep is enabled for the session.
        # Disable it on this disposable connection only to inspect local XA state.
        prepared = pxc_query(site, member, "SET SESSION wsrep_on=OFF; XA RECOVER")
        require(not prepared, f"prepared XA transactions on {member}")


def pxc_preflight(source, standby):
    a, b = source.owner("pxc"), standby.owner("pxc")
    source_members, standby_members = pxc_members(source, a), pxc_members(standby, b)
    # Sample the receiver first. While the source serves writes, a later
    # receiver sample can legitimately include transactions absent from an
    # earlier source sample.
    target_states = [pxc_state(standby, member) for member in standby_members]
    source_states = [pxc_state(source, member) for member in source_members]
    require(all(not ro for ro, _ in source_states) and all(ro for ro, _ in target_states),
            "unexpected initial MySQL write roles")
    for member, (_, target_set) in zip(standby_members, target_states, strict=True):
        for _, source_set in source_states:
            require(pxc_query(standby, member, f"SELECT GTID_SUBSET('{target_set}','{source_set}')") == "1",
                    f"unexplained standby-only GTIDs at {member}")
    return a, b, source_members, standby_members


def pxc_handoff(source, standby):
    a, b, source_members, standby_members = pxc_preflight(source, standby)
    incoming = channels(standby, b, True)
    reverse = channels(source, a, False)
    instance = a["metadata"]["name"]
    disconnect_proxy(source, f"app.kubernetes.io/instance={instance},app.kubernetes.io/component=haproxy")
    wait_for(lambda: verify_admission(source, standby, "pxc", "closed"),
             "former writer admission changed after proxy replacement")
    pxc_drain(source, source_members)

    # First persist the replica role. While the operator still considers this
    # cluster a writer, it can undo a live read-only setting. Both sites have
    # closed client gates and the destination keeps replaying during this step.
    source.publish_role("pxc", reverse)
    wait_for(lambda: pxc_channels_match(source, reverse)
             and all(pxc_state(source, pod)[0] for pod in source_members),
             "former writer did not rejoin read-only")
    for member in source_members:
        pxc_query(source, member, "SET GLOBAL super_read_only=ON")
    pxc_drain(source, source_members)
    final = [pxc_state(source, member, require_super_readonly=True)[1] for member in source_members]
    print("Former writer is a replica and the final GTID barrier is recorded")

    def all_caught_up():
        current = [pxc_state(source, member, require_super_readonly=True)[1] for member in source_members]
        require(current == final, "former writer GTIDs changed after the final fence")
        for member in standby_members:
            readonly, target_set = pxc_state(standby, member)
            require(readonly, f"{member} became writable before promotion")
            for source_set in final:
                forward, backward = pxc_query(standby, member, f"""
                  SELECT GTID_SUBSET('{source_set}','{target_set}'), GTID_SUBSET('{target_set}','{source_set}')
                """).split("\t")
                require(backward == "1", f"unexplained target-only GTIDs at {member}")
                if forward != "1":
                    return False
        current = [pxc_state(source, member, require_super_readonly=True)[1] for member in source_members]
        require(current == final, "former writer GTIDs changed during the replay check")
        return True

    wait_for(all_caught_up, "standby missed the final source GTID set")
    require(pxc_channels_match(source, reverse) and all_caught_up(), "final PXC handoff state changed")
    standby.publish_role("pxc", incoming)
    wait_for(lambda: pxc_channels_match(standby, incoming)
             and all(not pxc_state(standby, pod)[0] for pod in standby_members),
             "standby did not stop incoming replication and become writable")
    print("PXC switched after all source GTIDs were observed on all eligible target members")


def verify_reverse_replay(engine, source, target, marker):
    database = target.config[engine]["witnessDatabase"]
    require(IDENTIFIER.fullmatch(database) and database == source.config[engine]["witnessDatabase"],
            "sites disagree on the disposable witness database")
    read = "SELECT marker FROM k8sfm_handoff_witness WHERE id=1"
    if engine == "postgres":
        live, _, current = pg_role(target)
        require(not current["recovery"], "target is no longer writable")
        primary = live["status"]["currentPrimary"]
        require(pg_query(target, primary, read, database) == marker,
                "PostgreSQL writer did not commit the client witness")
        pg_query(target, primary, "CHECKPOINT")
        pg_query(target, primary, "SELECT pg_switch_wal()")

        def replayed():
            obj, _, state = pg_role(source)
            instance = obj["status"]["currentPrimary"]
            if not (state["recovery"] and state["system"] == current["system"]
                    and pg_query(source, instance, read, database) == marker):
                return False
            # CNPG can finish its internal rolling update by moving the writer
            # to a different member, which creates another timeline.
            _, _, writer = pg_role(target)
            if writer["recovery"] or writer["system"] != current["system"]:
                return False
            if state["timeline"] == writer["timeline"]:
                return True
            # PostgreSQL can replay the new timeline before updating the
            # checkpoint used by the next planned operation's preflight.
            pg_query(source, instance, "CHECKPOINT")
            return pg_role(source)[2]["timeline"] == writer["timeline"]

    else:
        writer = pxc_members(target, target.owner("pxc"))[0]
        require(not pxc_state(target, writer)[0], "target is no longer writable")
        require(pxc_query(target, writer, f"USE `{database}`; {read}") == marker, "PXC writer did not commit the client witness")

        def replayed():
            return all(pxc_state(source, member)[0] and
                       pxc_query(source, member, f"USE `{database}`; {read}") == marker
                       for member in pxc_members(source, source.owner("pxc")))

    wait_for(replayed, f"{engine} former writer did not replay a committed witness")


def save_local_kubeconfig(path):
    service_account = Path("/var/run/secrets/kubernetes.io/serviceaccount")
    host = os.environ["KUBERNETES_SERVICE_HOST"]
    port = os.environ.get("KUBERNETES_SERVICE_PORT_HTTPS", "443")
    if ":" in host:
        host = f"[{host}]"
    config = {
        "apiVersion": "v1",
        "kind": "Config",
        "clusters": [{"name": "standby", "cluster": {
            "server": f"https://{host}:{port}",
            "certificate-authority": str(service_account / "ca.crt"),
        }}],
        "users": [{"name": "job", "user": {"tokenFile": str(service_account / "token")}}],
        "contexts": [{"name": "standby", "context": {"cluster": "standby", "user": "job"}}],
        "current-context": "standby",
    }
    path.write_text(json.dumps(config))


def main():
    engine, phase = sys.argv[1:]
    require(engine in ("postgres", "pxc"), "invalid SQL profile")
    inventory = json.loads(Path("/runbook/sites.json").read_text())
    source_key, target_key = os.environ["SOURCE"], os.environ["TARGET"]
    require({source_key, target_key} == {"pri", "fo"}, "unknown site pair")
    with TemporaryDirectory(prefix="sql-handoff-") as directory:
        local_config = Path(directory) / "standby"
        save_local_kubeconfig(local_config)
        sites = {
            "pri": Site("pri", inventory["pri"], "/access/kubeconfig"),
            "fo": Site("fo", inventory["fo"], str(local_config)),
        }
        run_handoff(engine, phase, sites[source_key], sites[target_key])


def run_handoff(engine, phase, source, target):
    for site in (source, target):
        site.check_identity()
        site.values(engine)

    if phase in ("preflight", "handoff"):
        for site in (source, target):
            release = site.config[engine]["helmRelease"]
            require(site.kubectl("auth", "can-i", "patch", f"helmreleases.helm.toolkit.fluxcd.io/{release}") == "yes",
                    f"{site.key} cannot request the delegated HelmRelease reconciliation")

    preflight = pxc_preflight if engine == "pxc" else pg_preflight
    if phase == "preflight":
        preflight(source, target)
        print(f"{engine} API identity, role delegation, and initial replication checks passed")
    elif phase == "handoff":
        preflight(source, target)
        for site, peer in ((target, source), (source, target)):
            site.set_gate(engine, "closed")
            wait_for(lambda: verify_admission(site, peer, engine, "closed"), "client gate did not close")
        (pg_handoff if engine == "postgres" else pxc_handoff)(source, target)
    elif phase == "verify":
        marker = uuid4().hex
        for site in (source, target):
            site.app_writes(engine, marker, target.config[engine]["instance"])
        verify_admission(source, target, engine, "closed")
        verify_reverse_replay(engine, source, target, marker)
        # Admission may reopen only after both clients verified TLS and writes.
        target.set_gate(engine, "open")
        wait_for(lambda: verify_admission(target, source, engine, "open"), "target application gate did not reopen")
        print("Both sites verified the DNS and write path. Target client admission is open.")
    else:
        raise RuntimeError("unknown SQL phase")


if __name__ == "__main__":
    main()
