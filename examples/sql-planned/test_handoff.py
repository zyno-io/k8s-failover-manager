import base64
import json
import unittest
from unittest.mock import MagicMock, call, patch

import handoff


class DatabaseHandoffTests(unittest.TestCase):
    def test_postgres_preflight_rejects_a_replica_on_another_timeline(self):
        primary = MagicMock()
        standby = MagicMock()
        a = {"spec": {"replica": {"primary": "pri", "source": "fo"}}}
        b = {"spec": {"replica": {"primary": "pri", "source": "pri"}}}
        writer = {"recovery": False, "system": "123", "position": "0/FF", "timeline": 2}
        replica = dict(writer, recovery=True, timeline=1)
        with patch.object(handoff, "pg_role", side_effect=[(b, "fo", replica), (a, "pri", writer)]):
            with self.assertRaisesRegex(RuntimeError, "outside the current writer timeline"):
                handoff.pg_preflight(primary, standby)

    def test_native_writer_probe_receives_the_expected_instance(self):
        mod = handoff.Site("fo", {"pxc": {"writerProbe": "my-probe",
                          "writerProbeCommand": ["/bin/bash", "/probes/mysql-witness"]}})
        marker = "a" * 32
        with patch.object(handoff.Site, "kubectl", return_value=marker) as cli:
            mod.app_writes("pxc", marker, "my-pxc")
        cli.assert_called_once_with("exec", "pod/my-probe", "--", "/bin/bash", "/probes/mysql-witness",
                                    "write", marker, "my-pxc", timeout=75)

    def test_postgres_waits_for_the_pooler_and_reuses_the_witness_marker(self):
        site = handoff.Site("fo", {"postgres": {"writerProbe": "my-probe"}})
        marker = "a" * 32
        with (patch.object(handoff.Site, "kubectl", side_effect=[
                  handoff.CommandFailed("pooler is reconnecting"),
                  marker,
              ]) as cli,
              patch.object(handoff.time, "sleep")):
            site.app_writes("postgres", marker, "pg-fo")
        command = call("exec", "pod/my-probe", "--", "python3", "/probes/probe.py",
                       "postgres", "writer", marker, "pg-fo", timeout=75)
        self.assertEqual(cli.call_args_list, [command, command])

    def test_unexpected_pg_token_does_not_promote_target(self):
        primary = MagicMock(key="pri")
        standby = MagicMock(key="fo")
        start = {"metadata": {"name": "pg-pri", "uid": "a"},
                 "spec": {"replica": {"primary": "pg-pri", "source": "pg-fo"}},
                 "status": {"demotionToken": "previous", "currentPrimary": "pg-pri-0"}}
        replica = {"metadata": {"name": "pg-fo", "uid": "b"},
                   "spec": {"replica": {"primary": "pg-pri", "source": "pg-pri"}}}
        writer_state = {"recovery": False, "system": "123", "position": "0/FF", "timeline": 1}
        replica_state = dict(writer_state, recovery=True)
        token = base64.b64encode(json.dumps({
            "latestCheckpointTimelineID": 1, "databaseSystemIdentifier": "456",
            "latestCheckpointREDOLocation": "0/110",
        }).encode()).decode()
        primary.owner.return_value = {
            "metadata": {"uid": "a"}, "spec": {"replica": {"primary": "pg-fo"}},
            "status": {"demotionToken": token},
        }

        def read(site):
            if site is primary:
                return start, "pg-pri", writer_state
            return replica, "pg-fo", replica_state

        with (patch.object(handoff, "pg_role", side_effect=read),
              patch.object(handoff, "pg_drain"),
              patch.object(handoff, "wait_for", side_effect=lambda check, *_: check())):
            with self.assertRaisesRegex(RuntimeError, "another system ID"):
                handoff.pg_handoff(primary, standby)

        primary.publish_role.assert_called_once_with("postgres", {"primary": "pg-fo", "source": "pg-fo"})
        standby.publish_role.assert_not_called()

    def test_pg_promotes_after_verifying_the_fresh_checkpoint(self):
        primary = MagicMock(key="pri")
        standby = MagicMock(key="fo")
        start = {"metadata": {"name": "pg-pri", "uid": "a"},
                 "spec": {"replica": {"primary": "pg-pri", "source": "pg-fo"}},
                 "status": {"demotionToken": "previous", "currentPrimary": "pg-pri-0"}}
        replica = {"metadata": {"name": "pg-fo", "uid": "b"},
                   "spec": {"replica": {"primary": "pg-pri", "source": "pg-pri"}}}
        writer = {"recovery": False, "system": "123", "position": "0/FF", "timeline": 1}
        follower = dict(writer, recovery=True)
        token = base64.b64encode(json.dumps({
            "latestCheckpointTimelineID": 1, "databaseSystemIdentifier": "123",
            "latestCheckpointREDOLocation": "0/110",
        }).encode()).decode()
        primary.owner.return_value = {
            "metadata": {"uid": "a"}, "spec": {"replica": {"primary": "pg-fo"}},
            "status": {"demotionToken": token},
        }
        standby.owner.return_value = replica
        promoted_role = {"primary": "pg-fo", "source": "pg-pri", "promotionToken": token}
        promoted = dict(replica, spec={"replica": promoted_role})

        def read(site):
            if site is primary:
                return start, "pg-pri", follower if primary.publish_role.called else writer
            if standby.publish_role.called:
                return promoted, "pg-fo", dict(writer, timeline=2)
            return replica, "pg-fo", follower

        with (patch.object(handoff, "pg_role", side_effect=read),
              patch.object(handoff, "pg_drain"),
              patch.object(handoff, "wait_for", side_effect=lambda check, *_: check()),
              patch.object(handoff, "pg_query") as query):
            handoff.pg_handoff(primary, standby)

        query.assert_called_once_with(primary, "pg-pri-0", "SELECT pg_switch_wal()")
        primary.publish_role.assert_called_once_with("postgres", {"primary": "pg-fo", "source": "pg-fo"})
        standby.publish_role.assert_called_once_with("postgres", promoted_role)

    def test_pg_reverse_replay_refreshes_the_replica_checkpoint(self):
        source = MagicMock(config={"postgres": {"witnessDatabase": "pg_handoff_probe"}})
        target = MagicMock(config=source.config)
        old = {"status": {"currentPrimary": "pg-pri-0"}}
        new = {"status": {"currentPrimary": "pg-fo-0"}}
        writer = {"recovery": False, "system": "123", "timeline": 2}
        replica = dict(writer, recovery=True, timeline=1)
        marker = "a" * 32
        read = "SELECT marker FROM k8sfm_handoff_witness WHERE id=1"

        with (patch.object(handoff, "pg_role", side_effect=[
            (new, "pg-fo", writer),
            (old, "pg-pri", replica),
            (new, "pg-fo", dict(writer, timeline=3)),
            (old, "pg-pri", dict(replica, timeline=3)),
        ]),
              patch.object(handoff, "pg_query", side_effect=[marker, "", "", marker, ""]) as query,
              patch.object(handoff, "wait_for", side_effect=lambda check, *_: self.assertTrue(check()))):
            handoff.verify_reverse_replay("postgres", source, target, marker)

        self.assertEqual(query.call_args_list, [
            call(target, "pg-fo-0", read, "pg_handoff_probe"),
            call(target, "pg-fo-0", "CHECKPOINT"),
            call(target, "pg-fo-0", "SELECT pg_switch_wal()"),
            call(source, "pg-pri-0", read, "pg_handoff_probe"),
            call(source, "pg-pri-0", "CHECKPOINT"),
        ])

    def test_target_only_gtids_fail_pxc_preflight(self):
        primary = MagicMock(key="pri")
        standby = MagicMock(key="fo")
        with (patch.object(handoff, "pxc_members", side_effect=[["pri-0"], ["fo-0"]]),
              patch.object(handoff, "pxc_state", side_effect=[(True, "server:1-5"), (False, "server:1-4")]) as state,
              patch.object(handoff, "pxc_query", return_value="0")):
            with self.assertRaisesRegex(RuntimeError, "standby-only GTIDs"):
                handoff.pxc_preflight(primary, standby)
        self.assertEqual(state.call_args_list, [call(standby, "fo-0"), call(primary, "pri-0")])
        primary.set_gate.assert_not_called()
        standby.set_gate.assert_not_called()
        primary.publish_role.assert_not_called()
        standby.publish_role.assert_not_called()

    def test_percona_omits_false_channel_fields(self):
        configured = [{"name": "s24_staging_src", "isSource": False,
                       "configuration": {"ssl": True, "sslSkipVerify": False}}]
        live = [{"name": "s24_staging_src", "configuration": {"ssl": True}}]
        self.assertEqual(handoff.pxc_channel_shape(configured), handoff.pxc_channel_shape(live))
        live[0]["configuration"]["sslSkipVerify"] = True
        self.assertNotEqual(handoff.pxc_channel_shape(configured), handoff.pxc_channel_shape(live))

    def test_pxc_drain_checks_local_xa_state_with_wsrep_off(self):
        site = MagicMock(config={"pxc": {"preserveUsers": ["operator"]}})
        with patch.object(handoff, "pxc_query", side_effect=["", "0", "prepared-xid"]) as query:
            with self.assertRaisesRegex(RuntimeError, "prepared XA transactions"):
                handoff.pxc_drain(site, ["pxc-0"])
        self.assertEqual(query.call_args, call(site, "pxc-0", "SET SESSION wsrep_on=OFF; XA RECOVER"))

    def test_pxc_persists_source_fence_before_promoting(self):
        source = MagicMock(key="pri", config={"pxc": {"meshGateHost": "mysql-pri.db.svc.clusterset.local"}})
        standby = MagicMock(key="fo")
        operations = MagicMock()
        operations.attach_mock(source, "source")
        operations.attach_mock(standby, "standby")
        primary = {"metadata": {"name": "mysql-pri"}}
        replica = {"metadata": {"name": "mysql-fo"}}

        def state(site, _member, *, require_super_readonly=False):
            if require_super_readonly:
                self.assertIs(site, source)
                self.assertTrue(source.publish_role.called)
            writable = site is standby and standby.publish_role.called
            return not writable, "server:1-5"

        with (patch.object(handoff, "pxc_preflight", return_value=(primary, replica, ["pri-0"], ["fo-0"])),
              patch.object(handoff, "channels", side_effect=[["write"], ["follow"]]),
              patch.object(handoff, "pxc_state", side_effect=state),
              patch.object(handoff, "pxc_query", side_effect=lambda *args: "1\t1"),
              patch.object(handoff, "pxc_channels_match", return_value=True),
              patch.object(handoff, "disconnect_proxy"),
              patch.object(handoff, "pxc_drain"),
              patch.object(handoff, "wait_for", side_effect=lambda check, *_: self.assertTrue(check()))):
            handoff.pxc_handoff(source, standby)

        self.assertEqual(operations.mock_calls, [
            call.source.guard_gates("pxc", "closed"),
            call.standby.guard_gates("pxc", "closed", host="mysql-pri.db.svc.clusterset.local"),
            call.source.publish_role("pxc", ["follow"]),
            call.standby.publish_role("pxc", ["write"]),
        ])

    def test_delegated_values_are_patched_with_object_preconditions(self):
        site = handoff.Site("fo", {})
        configmap = {"metadata": {"name": "cnpg-role", "uid": "uid-a", "resourceVersion": "18"}}
        with patch.object(handoff.Site, "kubectl") as mock:
            site.change("configmap", configmap, "/data/values.yaml", "role")
        args = mock.call_args.args
        self.assertEqual(args[:5], ("patch", "configmap", "cnpg-role", "--type=json", "-p"))
        self.assertEqual(json.loads(args[-1]), [
            {"op": "test", "path": "/metadata/uid", "value": "uid-a"},
            {"op": "test", "path": "/metadata/resourceVersion", "value": "18"},
            {"op": "add", "path": "/data/values.yaml", "value": "role"},
        ])


if __name__ == "__main__":
    unittest.main()
