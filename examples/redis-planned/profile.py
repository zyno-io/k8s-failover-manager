"""Render the FailoverService for a dedicated, disposable two-site Redis pair."""

import argparse
import json


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--namespace", required=True)
    parser.add_argument("--coordinator", required=True)
    parser.add_argument("--dns-suffix", default="svc.clusterset.local")
    parser.add_argument("--image", required=True, help="Redis >= 7.2 with redis-cli")
    args = parser.parse_args()

    def hostname(service):
        return f"{service}.{args.namespace}.{args.dns_suffix}"

    def action(step, source, target):
        env = [
            {"name": "SOURCE", "value": hostname(f"redis-{source}")},
            {"name": "TARGET", "value": hostname(f"redis-{target}")},
            {"name": "ALIAS", "value": f"sentinel-active.{args.namespace}.svc.cluster.local"},
            {"name": "REDISCLI_AUTH", "valueFrom": {
                "secretKeyRef": {"name": "redis-drill-auth", "key": "admin"},
            }},
            {"name": "SENTINEL_PASSWORD", "valueFrom": {
                "secretKeyRef": {"name": "redis-drill-auth", "key": "sentinel"},
            }},
            {"name": "APP_PASSWORD", "valueFrom": {
                "secretKeyRef": {"name": "redis-drill-auth", "key": "app"},
            }},
        ]
        return {
            "name": step,
            "retryIntervalSeconds": 2,
            "job": {
                "image": args.image,
                "command": ["/bin/sh", "/runbook/handoff.sh", step],
                "env": env,
                "automountServiceAccountToken": False,
                "activeDeadlineSeconds": 90,
                "podLabels": {
                    "s24.dev/trusted-mesh-access": "true",
                    "app": "redis-drill-action",
                },
                "fileMounts": [{
                    "mountPath": "/runbook",
                    "configMap": {"name": "redis-drill-actions"},
                }],
            },
        }

    def transition(source, target):
        return {
            "preActions": [
                action(step, source, target)
                for step in ("fence-and-drain", "promote", "rejoin-and-admit")
            ],
            "postActions": [action("verify", source, target)],
        }

    addresses = {
        "primaryModeAddress": hostname("sentinel-pri"),
        "failoverModeAddress": hostname("sentinel-fo"),
    }
    print(json.dumps({
        "apiVersion": "k8s-failover.zyno.io/v1alpha1",
        "kind": "FailoverService",
        "metadata": {"name": "sentinel-active", "namespace": args.namespace},
        "spec": {
            "serviceName": "sentinel-active",
            "coordinatorClusterID": args.coordinator,
            "ports": [{"name": "sentinel", "port": 26379}],
            "primaryCluster": {
                **addresses,
                "onFailover": transition("pri", "fo"),
                "onFailback": transition("fo", "pri"),
            },
            "failoverCluster": addresses,
        },
    }, indent=2))


if __name__ == "__main__":
    main()
