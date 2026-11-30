"""Render the dedicated NATS, MySQL, and TailJet rehearsal workloads."""

import argparse
import json

NATS_START = r'''
set -eu
cat > /tmp/nats.conf <<CONF
server_name: ${HOSTNAME}
port: 4222
jetstream { domain: k8sfm_${SITE}, store_dir: "/data", max_file_store: 256MB }
accounts {
  DRILL {
    jetstream: enabled
    users: [
      { user: manage, password: "${MANAGE}" }
      { user: publish, password: "${PUBLISH}", permissions: {
        publish: ["k8sfm.drill.event"], subscribe: ["_INBOX.>"]
      }}
      { user: consume, password: "${CONSUME}", permissions: {
        publish: ["\$JS.API.CONSUMER.MSG.NEXT.K8SFM_DRILL.receipt",
                  "\$JS.API.CONSUMER.INFO.K8SFM_DRILL.receipt", "\$JS.ACK.>"],
        subscribe: ["_INBOX.>"]
      }}
    ]
  }
}
CONF
if [ -n "$ROUTES" ]; then
  printf 'cluster { name: k8sfm-%s, listen: "0.0.0.0:6222", no_advertise: true, routes: [%s] }\n' "$SITE" "$ROUTES" >> /tmp/nats.conf
fi
exec nats-server -c /tmp/nats.conf
'''

MYSQL_INIT = r'''
(
set -eu
# The fixture generator uses only random hex values for these secrets.
MYSQL_PWD="$MYSQL_ROOT_PASSWORD" mysql --protocol=socket -uroot <<SQL
CREATE DATABASE jetstream_drill;
CREATE TABLE jetstream_drill.receipts (
  event_id varchar(64) PRIMARY KEY, first_site varchar(255) NOT NULL
);
CREATE TABLE jetstream_drill.parked (
  site varchar(3) PRIMARY KEY, last_seq bigint unsigned NOT NULL,
  ack_floor bigint unsigned NOT NULL, gtid longtext NOT NULL, sha256 char(64) NOT NULL
);
CREATE USER 'drill_control'@'%' IDENTIFIED WITH mysql_native_password BY '$CONTROL_DB';
GRANT ALL ON jetstream_drill.* TO 'drill_control'@'%';
GRANT CREATE USER, PROCESS, CONNECTION_ADMIN ON *.* TO 'drill_control'@'%';
GRANT SELECT (User, Host, account_locked) ON mysql.user TO 'drill_control'@'%';
CREATE USER 'relay_pri'@'%' IDENTIFIED BY '$RELAY_PRI';
CREATE USER 'relay_fo'@'%' IDENTIFIED BY '$RELAY_FO' ACCOUNT LOCK;
GRANT SELECT, UPDATE, INSERT, DELETE, CREATE, ALTER ON jetstream_drill.* TO 'relay_pri'@'%', 'relay_fo'@'%';
GRANT REPLICATION SLAVE, REPLICATION CLIENT ON *.* TO 'relay_pri'@'%', 'relay_fo'@'%';
SQL
)
'''


def secret(name, key):
    return {"name": name, "valueFrom": {"secretKeyRef": {"name": "jetstream-drill-auth", "key": key}}}


def env(values):
    return [{"name": name, "value": value} for name, value in values.items()]


def render(args):
    items = []
    ns, site = args.namespace, args.site
    suffix = "svc.clusterset.local" if args.peer_cluster else "svc.cluster.local"
    mesh_label = {"s24.dev/trusted-mesh-access": "true"}

    def add(version, kind, name, spec=None, **fields):
        item = {"apiVersion": version, "kind": kind, "metadata": {"name": name, "namespace": ns}, **fields}
        if spec is not None:
            item["spec"] = spec
        items.append(item)

    def service(name, selector, ports, headless=False):
        spec = {"selector": selector, "ports": [{"name": n, "port": p} for n, p in ports]}
        if headless:
            spec.update(clusterIP="None", publishNotReadyAddresses=True)
        add("v1", "Service", name, spec)
        if args.peer_cluster and not headless:
            add("multicluster.x-k8s.io/v1beta1", "ServiceExport", name)

    def stateful(name, selector, container, volume_path, claim_size, replicas=1, peer_service=None, extra=None):
        container.setdefault("volumeMounts", []).append({"name": "data", "mountPath": volume_path})
        container["resources"] = {"requests": {"cpu": "50m", "memory": "96Mi"}}
        template = {
            "metadata": {"labels": {**selector, **mesh_label}},
            "spec": {"containers": [container], "automountServiceAccountToken": False},
        }
        if extra:
            template["spec"]["volumes"] = extra
        add("apps/v1", "StatefulSet", name, {
            "serviceName": peer_service or name,
            "podManagementPolicy": "Parallel",
            "replicas": replicas,
            "selector": {"matchLabels": selector},
            "template": template,
            "volumeClaimTemplates": [{
                "metadata": {"name": "data"},
                "spec": {"accessModes": ["ReadWriteOnce"], "storageClassName": args.storage_class,
                         "resources": {"requests": {"storage": claim_size}}},
            }],
        })

    nats_name = f"nats-{site}"
    broker_sel = {"app": "jetstream-drill-nats", "site": site}
    replicas = args.primary_replicas if site == "pri" else 1
    peers = f"{nats_name}-peers"
    routes = ", ".join(f'nats://{nats_name}-{i}.{peers}.{ns}.svc.cluster.local:6222' for i in range(replicas))
    service(nats_name, broker_sel, [("nats", 4222)])
    service(peers, broker_sel, [("route", 6222)], headless=True)
    stateful(nats_name, broker_sel, {
        "name": "nats", "image": args.nats_image, "command": ["/bin/sh", "-ec", NATS_START],
        "env": env({"SITE": site, "ROUTES": routes if replicas > 1 else ""}) + [
            secret("MANAGE", "nats-manage"), secret("PUBLISH", "nats-publish"), secret("CONSUME", "nats-consume"),
        ],
        "readinessProbe": {"tcpSocket": {"port": 4222}},
    }, "/data", "512Mi", replicas, peers)

    if site == "pri":
        mysql_sel = {"app": "jetstream-drill-mysql"}
        service("mysql-pri", mysql_sel, [("mysql", 3306)])
        add("v1", "ConfigMap", "jetstream-drill-mysql", data={"init.sh": MYSQL_INIT})
        stateful("mysql-pri", mysql_sel, {
            "name": "mysql", "image": args.mysql_image,
            "args": ["--server-id=1", "--log-bin=mysql-bin", "--gtid-mode=ON",
                     "--enforce-gtid-consistency=ON", "--mysql-native-password=ON"],
            "env": [secret("MYSQL_ROOT_PASSWORD", "mysql-root"), secret("CONTROL_DB", "control-db"),
                    secret("RELAY_PRI", "relay-pri"), secret("RELAY_FO", "relay-fo")],
            "readinessProbe": {"tcpSocket": {"port": 3306}},
            "volumeMounts": [{"name": "init", "mountPath": "/docker-entrypoint-initdb.d", "readOnly": True}],
        }, "/var/lib/mysql", "1Gi", extra=[{"name": "init", "configMap": {"name": "jetstream-drill-mysql"}}])

    relay_sel = {"app": "jetstream-drill-relay", "site": site}
    add("apps/v1", "Deployment", f"tailjet-{site}", {
        "replicas": 1, "strategy": {"type": "Recreate"}, "selector": {"matchLabels": relay_sel},
        "template": {
            "metadata": {"labels": {**relay_sel, **mesh_label}},
            "spec": {
                "automountServiceAccountToken": False,
                "containers": [{
                    "name": "tailjet", "image": args.tailjet_image,
                    "env": env({
                        "TAILJET_MYSQL_HOST": f"mysql-pri.{ns}.{suffix}",
                        "TAILJET_MYSQL_USER": f"relay_{site}",
                        "TAILJET_MYSQL_DATABASE": "jetstream_drill",
                        "TAILJET_MYSQL_SERVER_ID": "240101" if site == "pri" else "240102",
                        "TAILJET_CONSUMER_NAME": "drill",
                        "TAILJET_LEADER_ELECTION_MODE": "disabled",
                        "TAILJET_NATS_URL": f"nats://{nats_name}.{ns}.{suffix}:4222",
                        "TAILJET_NATS_USER": "publish",
                        "TAILJET_NATS_EXPECTED_STREAM": "K8SFM_DRILL",
                    }) + [
                        secret("TAILJET_MYSQL_PASSWORD", f"relay-{site}"),
                        secret("TAILJET_NATS_PASSWORD", "nats-publish"),
                    ],
                    "readinessProbe": {"httpGet": {"path": "/readyz", "port": 8080}},
                    "resources": {"requests": {"cpu": "30m", "memory": "48Mi"}},
                }],
            },
        },
    })

    if args.peer_cluster:
        clusters = (args.local_cluster, args.peer_cluster)
        apps = ["jetstream-drill-nats", "jetstream-drill-mysql", "jetstream-drill-relay", "jetstream-drill-action"]

        def endpoints(names, sites=clusters):
            return [{"matchLabels": {"k8s:app": name, "k8s:io.kubernetes.pod.namespace": ns,
                                     "k8s:io.cilium.k8s.policy.cluster": cluster}}
                    for cluster in sites for name in names]

        def ports(*values):
            return [{"ports": [{"port": str(val), "protocol": "TCP"} for val in values]}]

        route = endpoints([apps[0]], (args.local_cluster,))
        add("cilium.io/v2", "CiliumNetworkPolicy", "jetstream-drill-access", {
            "endpointSelector": {"matchExpressions": [{"key": "app", "operator": "In", "values": apps}]},
            "ingress": [
                {"fromEndpoints": endpoints(apps[2:]), "toPorts": ports(4222, 3306)},
                {"fromEndpoints": route, "toPorts": ports(6222)},
            ],
            "egress": [
                {"toEndpoints": endpoints(apps[:2]), "toPorts": ports(4222, 3306)},
                {"toEndpoints": route, "toPorts": ports(6222)},
                {"toEndpoints": [{"matchLabels": {
                    "k8s:io.kubernetes.pod.namespace": "kube-system", "k8s:k8s-app": "kube-dns",
                }}], "toPorts": [{"ports": [{"port": "53", "protocol": p} for p in ("UDP", "TCP")]}]},
            ],
        })
    return {"apiVersion": "v1", "kind": "List", "items": items}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--namespace", required=True)
    parser.add_argument("--site", choices=("pri", "fo"), required=True)
    parser.add_argument("--storage-class", required=True)
    parser.add_argument("--primary-replicas", type=int, choices=(1, 3), default=3)
    parser.add_argument("--local-cluster")
    parser.add_argument("--peer-cluster")
    parser.add_argument("--nats-image", required=True)
    parser.add_argument("--mysql-image", required=True)
    parser.add_argument("--tailjet-image", required=True)
    args = parser.parse_args()
    if bool(args.local_cluster) != bool(args.peer_cluster):
        parser.error("specify both Cilium cluster names or neither")
    print(json.dumps(render(args), indent=2))
