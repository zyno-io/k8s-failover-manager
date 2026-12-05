"""Operate one bounded, disposable JetStream stream and a dedicated TailJet outbox."""

import asyncio
from contextlib import asynccontextmanager
import hashlib
import json
import os
import sys
from time import monotonic

import nats
from nats.errors import TimeoutError as NatsTimeoutError
from nats.js.errors import APIError
import pymysql


STREAM = "K8SFM_DRILL"
DURABLE = "receipt"
SUBJECT = "k8sfm.drill.event"
PAUSE = "2099-01-01T00:00:00Z"
MAX_SNAPSHOT = 8 * 1024 * 1024
MAX_MESSAGES = 32
RUN = os.environ["RUN_ID"]
SOURCE = os.environ["SOURCE"]
TARGET = os.environ["TARGET"]
HOSTS = {"pri": os.environ["PRI_HOST"], "fo": os.environ["FO_HOST"]}
REPLICAS = {"pri": int(os.environ["PRIMARY_REPLICAS"]), "fo": 1}


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


@asynccontextmanager
async def broker(host, identity):
    nc = await nats.connect(
        f"nats://{host}:4222", user=identity.lower(),
        password=os.environ[f"NATS_{identity}"], connect_timeout=3, allow_reconnect=False,
    )
    try:
        yield nc
    finally:
        await nc.close()


async def api(nc, endpoint, data=None):
    payload = json.dumps(data).encode() if data is not None else b""
    reply = await nc.request(f"$JS.API.{endpoint}", payload, timeout=6)
    response = json.loads(reply.data)
    if "error" in response:
        APIError.from_error(response["error"])
    return response


async def stream_info(nc, site, missing_ok=False):
    try:
        info = await api(nc, f"STREAM.INFO.{STREAM}")
    except APIError as err:
        if missing_ok and err.err_code == 10059:
            return None
        raise
    config = info["config"]
    require(config.get("metadata", {}).get("k8sfm_run") == RUN, "stream belongs to another run")
    require(config["subjects"] == [SUBJECT], "unexpected fixture stream subject")
    require(config["num_replicas"] == REPLICAS[site], "unexpected replica count")
    if REPLICAS[site] > 1:
        peers = info.get("cluster", {}).get("replicas", [])
        require(len(peers) == REPLICAS[site] - 1 and all(peer.get("current") for peer in peers),
                "stream replicas have not caught up")
    return info


async def consumer_info(nc):
    return await api(nc, f"CONSUMER.INFO.{STREAM}.{DURABLE}")


def stream_position(info):
    state = info["state"]
    return tuple(state[k] for k in ("first_seq", "last_seq", "messages"))


def consumer_position(info):
    return (info["ack_floor"]["stream_seq"], info["ack_floor"]["consumer_seq"],
            info["delivered"]["stream_seq"], info["delivered"]["consumer_seq"],
            info.get("num_ack_pending", 0), info.get("num_pending", 0))


async def until(check, description, seconds=70):
    deadline = monotonic() + seconds
    while monotonic() < deadline:
        if await check():
            return
        await asyncio.sleep(1)
    raise RuntimeError(description)


def sql(query, args=()):
    with pymysql.connect(
        host=os.environ["MYSQL_HOST"], user="drill_control", password=os.environ["DB_PASSWORD"],
        database="jetstream_drill", autocommit=True, connect_timeout=4,
        read_timeout=6, write_timeout=6,
    ) as conn, conn.cursor() as cur:
        changed = cur.execute(query, args)
        return cur.fetchall() if cur.description else changed


def outbox_count():
    return sql("SELECT COUNT(*) FROM tailjet_outbox")[0][0]


def checkpoint():
    rows = sql("SELECT gtid_set FROM tailjet_state WHERE consumer_name = 'drill'")
    return rows[0][0] if rows else None


def relay_locked(site):
    rows = sql("SELECT account_locked FROM mysql.user WHERE User=%s AND Host='%%'", (f"relay_{site}",))
    require(len(rows) == 1, "relay account missing")
    return rows[0][0] == "Y"


def set_relay_locked(site, locked):
    query = "ALTER USER %s@'%%' ACCOUNT LOCK" if locked else "ALTER USER %s@'%%' ACCOUNT UNLOCK"
    sql(query, (f"relay_{site}",))
    require(relay_locked(site) == locked, "relay account state failed readback")


def read_fence(site):
    require(relay_locked(site), f"{site} relay login is open")
    sessions = sql("SELECT ID FROM information_schema.PROCESSLIST WHERE USER=%s", (f"relay_{site}",))
    require(not sessions, f"{site} relay still has a MySQL session")


async def fence_relay(site):
    set_relay_locked(site, True)
    for (session,) in sql("SELECT ID FROM information_schema.PROCESSLIST WHERE USER=%s", (f"relay_{site}",)):
        try:
            sql("KILL CONNECTION %s", (session,))
        except pymysql.MySQLError as err:
            if err.args[0] != 1094:  # The connection exited between list and kill.
                raise
    async def stopped():
        return not sql("SELECT ID FROM information_schema.PROCESSLIST WHERE USER=%s", (f"relay_{site}",))

    await until(stopped, "old relay sessions did not exit", seconds=10)
    read_fence(site)


async def snapshot(nc, info):
    subject = nc.new_inbox()
    sub = await nc.subscribe(subject, pending_bytes_limit=MAX_SNAPSHOT)
    await nc.flush()
    try:
        response = await api(nc, f"STREAM.SNAPSHOT.{STREAM}", {
            "deliver_subject": subject, "chunk_size": 65536, "window_size": 65536,
            "no_consumers": False, "jsck": True,
        })
        require(stream_position(response) == stream_position(info), "stream moved before snapshot")
        chunks = bytearray()
        while True:
            chunk = await sub.next_msg(timeout=8)
            status = (chunk.headers or {}).get("Status")
            require(status in (None, "204"), f"snapshot transport failed with status {status}")
            if not chunk.data:
                break
            require(len(chunks) + len(chunk.data) <= MAX_SNAPSHOT, "oversized fixture snapshot")
            chunks.extend(chunk.data)
            if chunk.reply:
                await nc.publish(chunk.reply)
        require(chunks, "snapshot was empty")
        return bytes(chunks), response
    finally:
        await sub.unsubscribe()


async def restore_snapshot(nc, contents, response, site):
    config = dict(response["config"], num_replicas=REPLICAS[site], max_msgs=MAX_MESSAGES)
    config.pop("placement", None)
    begin = await api(nc, f"STREAM.RESTORE.{STREAM}", {"state": response["state"], "config": config})
    subject = begin["deliver_subject"]
    for offset in range(0, len(contents), 65536):
        piece = await nc.request(subject, contents[offset:offset + 65536], timeout=8)
        require(not piece.data, "unexpected restore chunk response")
    done = await nc.request(subject, b"", timeout=25)
    result = json.loads(done.data)
    if "error" in result:
        APIError.from_error(result["error"])


async def pause(nc, value):
    res = await api(nc, f"CONSUMER.PAUSE.{STREAM}.{DURABLE}", {"pause_until": value})
    require(res.get("paused", False) == (value == PAUSE), "consumer pause state failed readback")


async def assert_fenced_publisher(site):
    async with broker(HOSTS[site], "PUBLISH") as nc:
        try:
            await nc.jetstream(timeout=5).publish(
                SUBJECT, b"fence probe", headers={"Nats-Expected-Stream": STREAM},
            )
        except APIError as err:
            require(err.err_code == 10077, "publisher fence returned an unexpected rejection")
            return
        raise RuntimeError("old broker accepted a new message")


async def fence_and_restore():
    require(not relay_locked(SOURCE), "source relay is already fenced")
    read_fence(TARGET)
    require(outbox_count() == 0, "outbox has unfinished publishes")
    await fence_relay(SOURCE)
    require(outbox_count() == 0, "outbox changed during publisher fence")
    gtid = checkpoint()
    require(gtid, "no durable GTID checkpoint")

    async with broker(HOSTS[SOURCE], "MANAGE") as source, broker(HOSTS[TARGET], "MANAGE") as target:
        await pause(source, PAUSE)
        before = await stream_info(source, SOURCE)
        config = dict(before["config"], discard="new", max_msgs=before["state"]["messages"])
        first, last, count = stream_position(before)
        require(first == 1 and count == last, "source does not contain the expected consecutive fixture events")
        await api(source, f"STREAM.UPDATE.{STREAM}", config)
        frozen = await stream_info(source, SOURCE)
        await assert_fenced_publisher(SOURCE)
        require(stream_position(frozen) == stream_position(before), "source advanced during fence")
        consumer = await consumer_info(source)
        require(consumer.get("paused") and not consumer.get("num_waiting"), "old consumer is open")
        boundary = consumer_position(consumer)
        contents, response = await snapshot(source, frozen)

        archived = await stream_info(target, TARGET, missing_ok=True)
        if archived is not None:
            saved = sql("SELECT last_seq, ack_floor FROM parked WHERE site=%s", (TARGET,))
            prior = await consumer_info(target)
            first, last, count = stream_position(archived)
            require(first == 1 and count == last, "parked stream has missing fixture events")
            require(saved == ((last, prior["ack_floor"]["stream_seq"]),),
                    "return stream differs from the saved parked state")
            require(prior.get("paused") and archived["config"]["discard"] == "new"
                    and archived["config"]["max_msgs"] == archived["state"]["messages"],
                    "return stream is no longer fenced")
            deleted = await api(target, f"STREAM.DELETE.{STREAM}")
            require(deleted.get("success"), "failed to delete the parked fixture stream")

        digest = hashlib.sha256(contents).hexdigest()
        await restore_snapshot(target, contents, response, TARGET)
        async def restored_state_ready():
            try:
                stream = await stream_info(target, TARGET)
            except RuntimeError as err:
                if str(err) != "stream replicas have not caught up":
                    raise
                return False
            require(stream_position(stream) == stream_position(frozen), "restore changed stream position")
            try:
                restored_consumer = await consumer_info(target)
            except NatsTimeoutError:
                return False
            except APIError as err:
                if err.err_code not in (10014, 10119):  # Consumer not found or offline.
                    raise
                return False
            if REPLICAS[TARGET] > 1:
                peers = restored_consumer.get("cluster", {}).get("replicas", [])
                if len(peers) != REPLICAS[TARGET] - 1 or not all(peer.get("current") for peer in peers):
                    return False
            return restored_consumer.get("paused", False) and consumer_position(restored_consumer) == boundary

        await until(restored_state_ready, "restored stream and consumer did not converge to the fenced state")
        require(stream_position(await stream_info(source, SOURCE)) == stream_position(frozen),
                "old publisher moved the fenced stream")
        require(checkpoint() == gtid, "TailJet checkpoint advanced while both relays were fenced")
        sql("REPLACE INTO parked(site,last_seq,ack_floor,gtid,sha256) VALUES (%s,%s,%s,%s,%s)",
            (SOURCE, frozen["state"]["last_seq"], boundary[0], gtid, digest))
        print(f"restored through sequence {frozen['state']['last_seq']}, ack floor {boundary[0]}, sha256 {digest}")


def enqueue(event):
    payload = json.dumps({"id": event}, separators=(",", ":"))
    sql("INSERT INTO tailjet_outbox (subject,payload,message_id) VALUES (%s,%s,%s)",
        (SUBJECT, payload, f"{RUN}:{event}"))


async def wait_publish(manager, seq):
    async def reached():
        info = await api(manager, f"STREAM.INFO.{STREAM}")
        last = info["state"]["last_seq"]
        require(last <= seq, f"stream advanced beyond expected sequence {seq}")
        return last == seq and outbox_count() == 0

    await until(reached, f"TailJet did not acknowledge sequence {seq} and clear its outbox")


async def receive(host, event, seq, *, ack=True, duplicate=False):
    async with broker(host, "CONSUME") as nc:
        sub = await nc.jetstream(timeout=5).pull_subscribe_bind(DURABLE, stream=STREAM)
        msg, = await sub.fetch(1, timeout=12)
        require(msg.subject == SUBJECT and json.loads(msg.data) == {"id": event}, "wrong event delivered")
        require(msg.metadata.sequence.stream == seq, "wrong stream sequence delivered")
        require((msg.metadata.num_delivered > 1) == duplicate, "unexpected delivery count")
        inserted = sql("INSERT IGNORE INTO receipts(event_id, first_site) VALUES (%s,%s)", (event, host))
        require(inserted == (0 if duplicate else 1), "receipt did not deduplicate the event")
        if ack:
            await msg.ack_sync(timeout=5)
        print(f"event {event} at sequence {seq}, deliveries {msg.metadata.num_delivered}, receipt inserts {inserted}, ack {ack}")


async def seed():
    require(not relay_locked("pri"), "initial primary relay must be enabled")
    read_fence("fo")
    async with broker(HOSTS["pri"], "MANAGE") as pri, broker(HOSTS["fo"], "MANAGE") as fo:
        require(await stream_info(pri, "pri", missing_ok=True) is None, "seed stream already exists")
        require(await stream_info(fo, "fo", missing_ok=True) is None, "standby stream already exists")
        await api(pri, f"STREAM.CREATE.{STREAM}", {
            "name": STREAM, "subjects": [SUBJECT], "storage": "file", "retention": "limits",
            "discard": "new", "num_replicas": REPLICAS["pri"], "max_msgs": MAX_MESSAGES,
            "metadata": {"k8sfm_run": RUN},
        })
        await api(pri, f"CONSUMER.DURABLE.CREATE.{STREAM}.{DURABLE}", {
            "stream_name": STREAM,
            "config": {"durable_name": DURABLE, "ack_policy": "explicit",
                       "deliver_policy": "all", "filter_subject": SUBJECT, "ack_wait": 2_000_000_000},
        })

        async def bootstrapped():
            try:
                return bool(checkpoint()) and outbox_count() == 0
            except pymysql.MySQLError as err:
                if err.args[0] != 1146:
                    raise
                return False

        await until(bootstrapped, "initial relay failed to persist a checkpoint")
        enqueue("before")
        await wait_publish(pri, 1)
        await receive(HOSTS["pri"], "before", 1, ack=False)
        require((await consumer_info(pri))["ack_floor"]["stream_seq"] == 0, "the seed event advanced the ACK floor")


async def probe_target():
    read_fence(SOURCE)
    read_fence(TARGET)
    last, floor, gtid = sql("SELECT last_seq,ack_floor,gtid FROM parked WHERE site=%s", (SOURCE,))[0]
    require(checkpoint() == gtid, "restore checkpoint does not match the fenced relay")
    async with broker(HOSTS[TARGET], "MANAGE") as target:
        await pause(target, "0001-01-01T00:00:00Z")
        if last > floor:
            require(TARGET == "fo" and last == 1 and floor == 0, "unexpected unacknowledged backlog")
            await receive(HOSTS[TARGET], "before", 1, duplicate=True)
        require((await consumer_info(target))["ack_floor"]["stream_seq"] == last,
                "consumer ACK permission or acknowledgement floor is broken")
        set_relay_locked(TARGET, False)
        enqueue(f"probe-{TARGET}")
        await wait_publish(target, last + 1)
        require(sql("SELECT GTID_SUBSET(%s,%s), GTID_SUBSET(%s,%s)",
                    (gtid, checkpoint(), checkpoint(), gtid)) == ((1, 0),),
                "new relay did not extend the saved GTID checkpoint")
        await receive(HOSTS[TARGET], f"probe-{TARGET}", last + 1)
        require((await consumer_info(target))["ack_floor"]["stream_seq"] == last + 1,
                "target acknowledgement did not advance")
        read_fence(SOURCE)


async def verify_alias():
    read_fence(SOURCE)
    require(not relay_locked(TARGET), "target relay is fenced")
    expected = 2 if TARGET == "fo" else 3
    async def ready():
        async with broker(os.environ["ACTIVE_HOST"], "MANAGE") as active:
            info = await api(active, f"STREAM.INFO.{STREAM}")
            return info["state"]["last_seq"] == expected

    await until(ready, "active alias still points to the old stream")
    async with broker(os.environ["ACTIVE_HOST"], "MANAGE") as active, broker(HOSTS[SOURCE], "MANAGE") as old:
        require(stream_position(await stream_info(active, TARGET))[1] == expected, "wrong alias target")
        require((await consumer_info(active))["ack_floor"]["stream_seq"] == expected, "wrong alias ACK floor")
        require((await consumer_info(old)).get("paused"), "old consumer resumed")
        saved = sql("SELECT last_seq FROM parked WHERE site=%s", (SOURCE,))
        require(saved == ((stream_position(await stream_info(old, SOURCE))[1],),), "old stream advanced")
    async with broker(os.environ["ACTIVE_HOST"], "CONSUME") as client:
        require((await consumer_info(client))["ack_floor"]["stream_seq"] == expected,
                "consumer identity could not read through the alias")
    require(sql("SELECT COUNT(*) FROM receipts")[0][0] == expected, "wrong unique receipt count")
    print(f"active alias verified through sequence {expected} with {expected} unique receipts")


if __name__ == "__main__":
    require({SOURCE, TARGET} == {"pri", "fo"}, "choose distinct fixture sites")
    asyncio.run({"seed": seed, "restore": fence_and_restore, "probe-target": probe_target,
                 "verify-alias": verify_alias}[sys.argv[1]]())
