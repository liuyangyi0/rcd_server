"""Offline unit tests for tools/opc/opc_e2e_serial_test.py."""
from pathlib import Path
import sys
import unittest

_OPC_DIR = str(Path(__file__).resolve().parent)
if _OPC_DIR not in sys.path:
    sys.path.insert(0, _OPC_DIR)

import opc_e2e_serial_test as e2e


class OpcE2ESerialTestUnits(unittest.TestCase):
    def test_extract_and_normalize_endpoint_with_explicit_port(self):
        self.assertEqual(e2e.extract_endpoint_port("opc.tcp://127.0.0.1:14841/"), 14841)
        self.assertEqual(e2e.extract_endpoint_port("opc.tcp://127.0.0.1:4841/"), 4841)
        self.assertEqual(
            e2e.normalize_endpoint("opc.tcp://127.0.0.1:4841/"),
            ("opc.tcp://127.0.0.1:4841/", 4841),
        )

    def test_portless_endpoint_defaults_to_4841(self):
        self.assertEqual(e2e.extract_endpoint_port("opc.tcp://127.0.0.1/"), 4841)
        self.assertEqual(e2e.extract_endpoint_port("opc.tcp://localhost"), 4841)
        self.assertEqual(
            e2e.normalize_endpoint("opc.tcp://127.0.0.1/"),
            ("opc.tcp://127.0.0.1:4841/", 4841),
        )
        self.assertEqual(
            e2e.normalize_endpoint("opc.tcp://[::1]/"),
            ("opc.tcp://[::1]:4841/", 4841),
        )

    def test_invalid_endpoints_rejected(self):
        for bad in (
            "http://127.0.0.1:4841/",
            "opc.tcp://",
            "opc.tcp://127.0.0.1:0/",
            "opc.tcp://127.0.0.1:70000/",
            "opc.tcp://127.0.0.1:notaport/",
        ):
            with self.subTest(endpoint=bad), self.assertRaises(ValueError):
                e2e.extract_endpoint_port(bad)

    def test_parse_args_preserves_defaults_and_overrides(self):
        args = e2e.parse_args(["--server-serial", "/dev/ttyS0"])
        self.assertEqual(args.endpoint, "opc.tcp://127.0.0.1:14841/")
        self.assertEqual(e2e.extract_endpoint_port(args.endpoint), 14841)
        explicit = e2e.parse_args(["--server-serial", "/dev/ttyS0", "--endpoint", "opc.tcp://127.0.0.1/"])
        self.assertEqual(e2e.normalize_endpoint(explicit.endpoint), ("opc.tcp://127.0.0.1:4841/", 4841))


if __name__ == "__main__":
    unittest.main()
