"""Portable checks of the fixed qualification topology and receiver accounting."""
import importlib.util
import json
from pathlib import Path
import tempfile
import sys
import unittest
from unittest.mock import patch


def load_fixture(name, filename):
    spec = importlib.util.spec_from_file_location(name, Path(__file__).with_name(filename))
    module = importlib.util.module_from_spec(spec)
    sys.modules[name] = module
    spec.loader.exec_module(module)
    return module


bench = load_fixture("loaded_api", "verify-loaded-api.py")
workload = load_fixture("task_workloads", "verify-task-workloads.py")


class TestQualification(unittest.TestCase):
    def test_effective_cpu_limit_combines_affinity_and_parent_quotas(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            node = root / "targets" / "node"
            node.mkdir(parents=True)
            (node / "cpuset.cpus.effective").write_text("1,3-5")
            (node / "cpu.max").write_text("max 100000")
            (node.parent / "cpu.max").write_text("150000 100000")
            self.assertEqual(bench.capacity(node, root), 1.5)
            (node.parent / "cpu.max").write_text("max 100000")
            self.assertEqual(bench.capacity(node, root), 4)

    def test_only_destination_udp_receptions_count(self):
        counters = ["Ip: InReceives OutRequests", "Ip: 65536 42", "Udp: InDatagrams NoPorts InErrors OutDatagrams RcvbufErrors", "Udp: 16384 20 70 65536 8"]
        self.assertEqual(bench.udp_received(counters), 16384)

    def test_receiver_deltas_share_the_cpu_and_api_window(self):
        initial = bench.Sample(125, 500_000, tuple(range(32)), .001)
        final = bench.Sample(135, 10_450_000, tuple(value + 156_250 for value in range(32)), .001)
        elapsed, receivers, pps, busy, p99 = bench.calculate(initial, final, 100000, 100000, [1] * 98 + [15, 20])
        self.assertEqual(elapsed, 10)
        self.assertEqual(receivers, [156_250] * 32)
        self.assertEqual(pps, bench.MIN_PPS)
        self.assertEqual(busy, bench.MIN_CPU)
        self.assertEqual(p99, bench.MAX_P99)

    def test_receiver_counter_reset_fails(self):
        initial = bench.Sample(0, 10, (1, 5), 0)
        final = bench.Sample(10, 11, (100, 4), 0)
        with self.assertRaisesRegex(RuntimeError, "counters reset"):
            bench.calculate(initial, final, 100000, 100000, [1])

    def test_duplicate_receivers_are_refused_before_opening_namespaces(self):
        with self.assertRaisesRegex(ValueError, "distinct"):
            with bench.receiver_counts(["sbox-" + "0" * 20] * 32):
                self.fail("duplicate namespace entered")

    def test_private_bridge_and_endpoint_are_required(self):
        task = "1234"
        names = ["tx-00", "rx-00"]
        bridge = workload.identity(task, "network")
        endpoint = {workload.identity(task, name, "netns"): port for port, name in enumerate(names, 2)}
        bridge_links = [{"ifname": "lo"}, {"ifname": "br-lab", "linkinfo": {"info_kind": "bridge"}}]
        bridge_links.extend({"ifname": f"port{port}", "ifindex": port + 10, "master": "br-lab", "linkinfo": {"info_kind": "veth"}} for port in (2, 3))

        def namespace_data(namespace, *args):
            if args == ("-d", "link", "show"):
                return bridge_links if namespace == bridge else [{"ifname": "lo"}, {"ifname": "eth0", "link_index": endpoint[namespace] + 10}]
            if args == ("-4", "addr", "show", "dev", "eth0"):
                return [{"addr_info": [{"local": f"10.82.0.{endpoint[namespace]}", "prefixlen": 24}]}]
            self.assertIn(args, [("-4", "route", "show", "default"), ("-6", "route", "show", "default")])
            return []

        fdb = [{"mac": f"02:82:00:00:00:{port:02x}", "ifname": f"port{port}", "state": "static"}
               for port in (2, 3)]
        with patch.object(workload, "namespace_data", side_effect=namespace_data), \
             patch.object(workload.subprocess, "check_output", return_value=json.dumps(fdb)):
            with patch.object(workload.subprocess, "check_output", return_value="[]"):
                with self.assertRaisesRegex(RuntimeError, "missing static forwarding entry"):
                    workload.verify_lab(task, names)
            self.assertEqual(workload.verify_lab(task, names)["rx-00"], (workload.identity(task, "rx-00", "netns"), "10.82.0.3"))
            bridge_links.append({"ifname": "unexpected-uplink"})
            with self.assertRaisesRegex(RuntimeError, "isolated bridge"):
                workload.verify_lab(task, names)


if __name__ == "__main__":
    unittest.main()
