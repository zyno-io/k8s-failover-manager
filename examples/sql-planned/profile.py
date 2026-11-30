"""Render a coordinated PostgreSQL or PXC profile for an enrolled site pair."""

import argparse
import json


def render(args):
    postgres = args.engine == "postgres"
    profile = "postgres-writer" if postgres else args.pxc_alias
    frontends = [(profile, "postgres-pool" if postgres else "mysql")]
    if postgres:
        frontends.append(("postgres-direct-writer", "postgres-direct"))

    def address(frontend, site):
        return f"{frontend}-{site}.db.svc.clusterset.local"

    aliases = [
        {"name": name, "cluster": cluster,
         "primaryAddress": address(frontend, "pri"), "failoverAddress": address(frontend, "fo")}
        for cluster in ("Local", "Peer") for name, frontend in frontends
    ]
    if args.pxc_peer_primary_address:
        next(alias for alias in aliases if alias["cluster"] == "Peer")["primaryAddress"] = args.pxc_peer_primary_address

    def transition(source, target):
        def step(name):
            return {
                "name": name,
                "retryIntervalSeconds": 3,
                "job": {
                    "image": args.image,
                    "command": ["python3", "-u", args.action_program, args.engine, name],
                    "env": [{"name": "SOURCE", "value": source}, {"name": "TARGET", "value": target}],
                    "serviceAccountName": args.service_account,
                    "automountServiceAccountToken": True,
                    "runAsUser": 65532,
                    "activeDeadlineSeconds": 1800,
                    "podLabels": {"s24.dev/trusted-mesh-access": "true", "app": "sql-handoff"},
                    "fileMounts": [
                        {"mountPath": "/runbook", "configMap": {"name": args.runbook}},
                        {"mountPath": "/access", "secret": {"secretName": args.credentials}},
                    ],
                },
            }

        return {"preActions": [step("handoff")], "postActions": [step("verify")]}

    addresses = {
        "primaryModeAddress": aliases[0]["primaryAddress"],
        "failoverModeAddress": aliases[0]["failoverAddress"],
    }
    return {
        "apiVersion": "k8s-failover.zyno.io/v1alpha1",
        "kind": "FailoverService",
        "metadata": {"name": profile, "namespace": args.namespace},
        "spec": {
            "serviceName": profile,
            "coordinatorClusterID": args.coordinator,
            "aliases": aliases,
            "ports": [{"port": 5432 if postgres else 3306, "name": args.engine}],
            "primaryCluster": addresses,
            "failoverCluster": {
                **addresses,
                "onFailover": transition("pri", "fo"),
                "onFailback": transition("fo", "pri"),
            },
        },
    }


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--engine", choices=("postgres", "pxc"), required=True)
    parser.add_argument("--namespace", default="db", help="Namespace containing existing aliases and the action Job inputs")
    parser.add_argument("--pxc-alias", default="mysql-writer", help="Existing MySQL ExternalName Service at each site")
    parser.add_argument("--pxc-peer-primary-address", help="Primary destination for the peer alias when it uses local DNS")
    parser.add_argument("--coordinator", required=True)
    parser.add_argument("--image", required=True, help="Pinned image containing kubectl and Python 3.10 or later")
    parser.add_argument("--action-program", default="/runbook/handoff.py", help="Absolute path of the handoff program in the Job")
    parser.add_argument("--runbook", required=True, help="Immutable ConfigMap with handoff.py and sites.json")
    parser.add_argument("--credentials", required=True, help="Secret with the scoped primary kubeconfig")
    parser.add_argument("--service-account", default="sql-handoff", help="Scoped standby Job service account")
    args = parser.parse_args()
    if args.engine != "pxc" and (args.pxc_alias != "mysql-writer" or args.pxc_peer_primary_address):
        parser.error("PXC alias options require --engine pxc")
    print(json.dumps(render(args), indent=2))
