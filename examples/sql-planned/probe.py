"""Verify SQL admission and writer DNS using one site-local client identity."""

import json
import os
from pathlib import Path
import re
import socket
import subprocess
import sys


def targets(settings):
    for target in settings:
        host, port = target["host"], target["port"]
        if not re.fullmatch(r"[a-z0-9.-]+", host) or not isinstance(port, int) or not 0 < port < 65536:
            raise RuntimeError("invalid probe target")
        yield host, port


def reachable(host, port):
    addresses = socket.getaddrinfo(host, port, type=socket.SOCK_STREAM)
    for family, kind, protocol, _, address in addresses:
        try:
            with socket.socket(family, kind, protocol) as client:
                client.settimeout(2)
                client.connect(address)
                return True
        except (TimeoutError, ConnectionRefusedError):
            continue
    return False


def check_gates(config, expected):
    if expected not in ("open", "closed"):
        raise RuntimeError("invalid expected admission state")
    probes = list(targets(config["gates"]))
    if not probes or not reachable(*next(targets([config["control"]]))):
        raise RuntimeError("admission probe cannot reach its independent control endpoint")
    for host, port in probes:
        if reachable(host, port) != (expected == "open"):
            raise RuntimeError(f"{host}:{port} does not match {expected} admission")
    print(expected)


def check_writer(engine, config, marker):
    if not re.fullmatch(r"[a-f0-9]{32}", marker):
        raise RuntimeError("invalid witness marker")
    database = config["database"]
    if not re.fullmatch(r"[a-z][a-z0-9_]*", database):
        raise RuntimeError("invalid witness database")

    username = os.environ["SQL_PROBE_USER"]
    password = os.environ["SQL_PROBE_PASSWORD"]
    ca_file = "/db-trust/ca.crt"
    statement = f"UPDATE k8sfm_handoff_witness SET marker='{marker}' WHERE id=1;"
    statement += "SELECT marker FROM k8sfm_handoff_witness WHERE id=1;"
    aliases = list(targets(config["writers"]))
    if len(aliases) != (2 if engine == "postgres" else 1):
        raise RuntimeError("incomplete writer alias inventory")
    for host, port in aliases:
        env = dict(os.environ)
        if engine == "postgres":
            env.update(PGPASSWORD=password, PGSSLMODE="verify-full", PGSSLROOTCERT=ca_file,
                       PGCONNECT_TIMEOUT="5", PGOPTIONS="-c statement_timeout=10000")
            args = ["psql", "-XAtq", "-v", "ON_ERROR_STOP=1", "-h", host, "-p", str(port),
                    "-U", username, "-d", database, "-c", statement]
        else:
            env["MYSQL_PWD"] = password
            args = ["mysql", "--no-defaults", "--batch", "--skip-column-names", "--connect-timeout=5",
                    "--ssl-mode=VERIFY_IDENTITY", f"--ssl-ca={ca_file}", "-h", host, "-P", str(port),
                    "-u", username, database, "-e", statement]
        result = subprocess.run(args, text=True, capture_output=True, env=env, check=False, timeout=14)
        if result.returncode or result.stdout.strip() != marker:
            raise RuntimeError(f"{host}:{port} failed its TLS identity or write check")
    print(marker)


def main():
    engine, action, value = sys.argv[1:]
    if engine not in ("postgres", "pxc"):
        raise RuntimeError("invalid SQL engine")
    config = json.loads(Path("/probes/endpoints.json").read_text())[engine]
    if action == "gates":
        check_gates(config, value)
    elif action == "writer":
        check_writer(engine, config, value)
    else:
        raise RuntimeError("invalid SQL check")


if __name__ == "__main__":
    main()
