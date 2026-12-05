"""Render disposable Redis and Sentinel fixtures for the planned handoff example."""

import argparse
import json

REDIS_START = r'''
set -eu
if [ ! -s /data/users.acl ]; then
  {
    printf 'user default on >%s ~* &* +@all\n' "$ADMIN"
    printf 'user app %s >%s ~drill:* +@connection +get +set +eval +pexpire\n' "$APP_STATE" "$APP_PASSWORD"
    printf 'user sentinel-observer on >%s &__sentinel__:hello +ping +info +role +client|setname +subscribe +publish\n' "$OBSERVER_PASSWORD"
  } > /data/users.acl
fi
if [ ! -s /data/redis.conf ]; then
  printf 'dir /data\nport 6379\nappendonly yes\nappendfsync everysec\naclfile /data/users.acl\nmasterauth %s\nreplica-read-only yes\n' \
    "$ADMIN" > /data/redis.conf
  if [ -n "$UPSTREAM" ]; then
    printf 'replicaof %s 6379\n' "$UPSTREAM" >> /data/redis.conf
  fi
fi
exec redis-server /data/redis.conf
'''

SENTINEL_START = r'''
set -eu
# The observer ACL also fences topology corrections by either Sentinel.
printf 'port 26379\nrequirepass %s\nsentinel resolve-hostnames yes\nsentinel announce-hostnames yes\nsentinel monitor drill %s 6379 2\nsentinel auth-user drill sentinel-observer\nsentinel auth-pass drill %s\n' \
  "$SENTINEL_PASSWORD" "$TARGET" "$OBSERVER_PASSWORD" > /data/sentinel.conf
exec redis-server /data/sentinel.conf --sentinel
'''


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--namespace", required=True)
    parser.add_argument("--site", choices=["pri", "fo"], required=True)
    parser.add_argument("--image", required=True)
    parser.add_argument("--storage-class", required=True)
    parser.add_argument("--local-cluster", help="Cilium identity of this cluster for the MCS fixture")
    parser.add_argument("--peer-cluster", help="Cilium identity of the peer cluster")
    args = parser.parse_args()
    if bool(args.local_cluster) != bool(args.peer_cluster):
        parser.error("specify both cluster identities for an MCS fixture")

    dns_suffix = "svc.clusterset.local" if args.peer_cluster else "svc.cluster.local"

    def dns(name):
        return f"{name}.{args.namespace}.{dns_suffix}"

    redis_name = f"redis-{args.site}"
    sentinel_name = f"sentinel-{args.site}"
    labels = {"app": "redis-drill", "s24.dev/trusted-mesh-access": "true"}
    items = []

    def add(version, kind, name, spec):
        items.append({
            "apiVersion": version, "kind": kind,
            "metadata": {"name": name, "namespace": args.namespace}, "spec": spec,
        })

    def workload(name, port, script, env, auth_key, persistent=False):
        selector = {**labels, "component": name}
        add("v1", "Service", name, {
            "selector": selector,
            "ports": [{"name": name, "port": port}],
        })
        if args.peer_cluster:
            add("multicluster.x-k8s.io/v1beta1", "ServiceExport", name, {})
        container = {
            "name": "redis", "image": args.image, "command": ["/bin/sh", "-ec", script],
            "ports": [{"containerPort": port}],
            "env": [
                {"name": "REDISCLI_AUTH", "valueFrom": {"secretKeyRef": {
                    "name": "redis-drill-auth", "key": auth_key,
                }}},
                *env,
            ],
            "readinessProbe": {"exec": {
                "command": ["redis-cli", "-e", "-p", str(port), "PING"],
            }},
            "volumeMounts": [{"name": "data", "mountPath": "/data"}],
            "resources": {"requests": {"cpu": "20m", "memory": "32Mi"}},
        }
        template = {
            "metadata": {"labels": selector},
            "spec": {"automountServiceAccountToken": False, "containers": [container]},
        }
        spec = {"selector": {"matchLabels": selector}, "replicas": 1, "template": template}
        if persistent:
            spec.update({
                "serviceName": name,
                "volumeClaimTemplates": [{
                    "metadata": {"name": "data"},
                    "spec": {
                        "accessModes": ["ReadWriteOnce"], "storageClassName": args.storage_class,
                        "resources": {"requests": {"storage": "1Gi"}},
                    },
                }],
            })
            add("apps/v1", "StatefulSet", name, spec)
        else:
            template["spec"]["volumes"] = [{"name": "data", "emptyDir": {}}]
            add("apps/v1", "Deployment", name, spec)

    def secret(name, key):
        return {"name": name, "valueFrom": {"secretKeyRef": {
            "name": "redis-drill-auth", "key": key,
        }}}

    observer = secret("OBSERVER_PASSWORD", "observer")
    workload(redis_name, 6379, REDIS_START, [
        secret("ADMIN", "admin"), secret("APP_PASSWORD", "app"), observer,
        {"name": "APP_STATE", "value": "on" if args.site == "pri" else "off"},
        {"name": "UPSTREAM", "value": "" if args.site == "pri" else dns("redis-pri")},
    ], "admin", persistent=True)
    workload(sentinel_name, 26379, SENTINEL_START, [
        observer, secret("SENTINEL_PASSWORD", "sentinel"),
        {"name": "TARGET", "value": dns(redis_name)},
    ], "sentinel")

    if args.peer_cluster:
        def endpoint(cluster, app, namespace=args.namespace):
            return {"matchLabels": {
                "k8s:io.cilium.k8s.policy.cluster": cluster,
                "k8s:io.kubernetes.pod.namespace": namespace,
                "k8s:app": app,
            }}

        data = [endpoint(cluster, "redis-drill")
                for cluster in (args.local_cluster, args.peer_cluster)]
        readers = [endpoint(cluster, app)
                   for cluster in (args.local_cluster, args.peer_cluster)
                   for app in ("redis-drill-action", "redis-drill-client")]
        ports = [{"port": str(port), "protocol": "TCP"} for port in (6379, 26379)]
        add("cilium.io/v2", "CiliumNetworkPolicy", "redis-drill-access", {
            "endpointSelector": {"matchExpressions": [{
                "key": "app", "operator": "In",
                "values": ["redis-drill", "redis-drill-action", "redis-drill-client"],
            }]},
            "ingress": [{"fromEndpoints": data + readers, "toPorts": [{"ports": ports}]}],
            "egress": [
                {"toEndpoints": data, "toPorts": [{"ports": ports}]},
                {"toEndpoints": [{"matchLabels": {
                    "k8s:io.kubernetes.pod.namespace": "kube-system",
                    "k8s:k8s-app": "kube-dns",
                }}], "toPorts": [{"ports": [
                    {"port": "53", "protocol": protocol} for protocol in ("TCP", "UDP")
                ]}]},
            ],
        })
    print(json.dumps({"apiVersion": "v1", "kind": "List", "items": items}, indent=2))


if __name__ == "__main__":
    main()
