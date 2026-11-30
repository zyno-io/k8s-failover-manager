"""Render the coordinated JetStream rehearsal and its initialization Job."""

import argparse
import json


def render(args):
    def address(site):
        return f"nats-{site}.{args.namespace}.{args.dns_suffix}"

    def job(step, source="pri", target="fo"):
        values = {
            "RUN_ID": args.run_id,
            "SOURCE": source,
            "TARGET": target,
            "PRI_HOST": address("pri"),
            "FO_HOST": address("fo"),
            "ACTIVE_HOST": f"nats-active.{args.namespace}.svc.cluster.local",
            "MYSQL_HOST": f"mysql-pri.{args.namespace}.{args.dns_suffix}",
            "PRIMARY_REPLICAS": str(args.primary_replicas),
            "PYTHONPATH": "/deps/packages.zip",
        }
        env = [{"name": name, "value": value} for name, value in values.items()]
        keys = {"DB_PASSWORD": "control-db", "NATS_MANAGE": "nats-manage"}
        if step == "restore":
            keys["NATS_PUBLISH"] = "nats-publish"
        if step in ("seed", "probe-target", "verify-alias"):
            keys["NATS_CONSUME"] = "nats-consume"
        env += [{
            "name": name,
            "valueFrom": {"secretKeyRef": {"name": "jetstream-drill-auth", "key": key}},
        } for name, key in keys.items()]
        return {
            "image": args.image,
            "command": ["python", "-u", "/runbook/handoff.py", step],
            "env": env,
            "automountServiceAccountToken": False,
            "activeDeadlineSeconds": 240,
            "podLabels": {"app": "jetstream-drill-action", "s24.dev/trusted-mesh-access": "true"},
            "fileMounts": [
                {"mountPath": "/runbook", "configMap": {"name": "jetstream-drill-actions"}},
                {"mountPath": "/deps", "configMap": {"name": "jetstream-drill-deps"}},
            ],
        }

    if args.seed:
        settings = job("seed")
        return {
            "apiVersion": "batch/v1",
            "kind": "Job",
            "metadata": {"name": "seed-jetstream", "namespace": args.namespace},
            "spec": {
                "activeDeadlineSeconds": settings["activeDeadlineSeconds"],
                "backoffLimit": 0,
                "template": {
                    "metadata": {"labels": settings["podLabels"]},
                    "spec": {
                        "restartPolicy": "Never",
                        "automountServiceAccountToken": False,
                        "containers": [{
                            "name": "action", "image": settings["image"],
                            "command": settings["command"], "env": settings["env"],
                            "volumeMounts": [
                                {"name": "runbook", "mountPath": "/runbook", "readOnly": True},
                                {"name": "deps", "mountPath": "/deps", "readOnly": True},
                            ],
                        }],
                        "volumes": [
                            {"name": "runbook", "configMap": {"name": "jetstream-drill-actions"}},
                            {"name": "deps", "configMap": {"name": "jetstream-drill-deps"}},
                        ],
                    },
                },
            },
        }

    def transition(source, target):
        def step(name):
            return {"name": name, "job": job(name, source, target), "retryIntervalSeconds": 2}

        return {
            "preActions": [step("restore"), step("probe-target")],
            "postActions": [step("verify-alias")],
        }

    addresses = {"primaryModeAddress": address("pri"), "failoverModeAddress": address("fo")}
    return {
        "apiVersion": "k8s-failover.zyno.io/v1alpha1",
        "kind": "FailoverService",
        "metadata": {"name": "nats-active", "namespace": args.namespace},
        "spec": {
            "serviceName": "nats-active", "coordinatorClusterID": args.coordinator,
            "ports": [{"name": "nats", "port": 4222}],
            "primaryCluster": {
                **addresses,
                "onFailover": transition("pri", "fo"),
                "onFailback": transition("fo", "pri"),
            },
            "failoverCluster": addresses,
        },
    }


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--namespace", required=True)
    parser.add_argument("--coordinator", required=True)
    parser.add_argument("--run-id", required=True, help="Unique identity for this disposable pair")
    parser.add_argument("--image", required=True)
    parser.add_argument("--dns-suffix", default="svc.clusterset.local")
    parser.add_argument("--primary-replicas", type=int, choices=(1, 3), default=3)
    parser.add_argument("--seed", action="store_true")
    print(json.dumps(render(parser.parse_args()), indent=2))
