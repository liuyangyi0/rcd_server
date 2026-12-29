"""Offline safety tests for serial parity/observe tools; no serial or network I/O."""
import csv
import json
import os
from pathlib import Path
import signal
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import MagicMock, patch

_SERIAL_DIR = Path(__file__).resolve().parent
_OPC_DIR = _SERIAL_DIR.parent / "opc"
for _module_dir in (str(_SERIAL_DIR), str(_OPC_DIR)):
    if _module_dir not in sys.path:
        sys.path.insert(0, _module_dir)

import serial_opc_observe as observe
import serial_parity_matrix as matrix
import serial_parity_run as parity_run


class MatrixTests(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.root = Path(self.directory.name)

    def fixture(self, name="rcd_one.csv", device="13", baud="28800"):
        with (self.root / name).open("w", newline="", encoding="utf-8-sig") as stream:
            csv.writer(stream).writerows([
                ["COM", "/dev/ttyWCH4"], ["BaudRate", baud], ["IsSpecial", "FALSE"],
                ["ComIndex", "1"], ["DeviceID", device], ["DataLen", "29"], ["Pre", "test_"],
                ["KKS", "Type"], ["READY", "bool"],
            ])

    def test_reads_configuration_without_mutating_it(self):
        self.fixture()
        before = matrix.config_digest(self.root)
        self.assertEqual(matrix.load_ports(self.root), {"/dev/ttyWCH4": [(13, 29, 28800)]})
        self.assertEqual(matrix.config_digest(self.root), before)

    def test_duplicate_addresses_are_rejected(self):
        self.fixture()
        self.fixture("rcd_duplicate.csv")
        with self.assertRaises(ValueError):
            matrix.load_ports(self.root)

    def test_inconsistent_baud_is_rejected(self):
        self.fixture()
        self.fixture("rcd_second.csv", "14", "9600")
        with self.assertRaises(ValueError):
            matrix.load_ports(self.root)

    def test_out_of_range_address_is_rejected(self):
        self.fixture(device="256")
        with self.assertRaises(ValueError):
            matrix.load_ports(self.root)

    def test_config_change_changes_fingerprint(self):
        self.fixture()
        before = matrix.config_digest(self.root)
        self.fixture(device="14")
        self.assertNotEqual(matrix.config_digest(self.root), before)

    def test_new_config_file_changes_fingerprint(self):
        self.fixture()
        before = matrix.config_digest(self.root)
        self.fixture("rcd_second.csv", "14")
        self.assertNotEqual(matrix.config_digest(self.root), before)

    def test_ignores_non_rcd_csv_files_and_directories(self):
        self.fixture("rcd_valid.csv", device="13", baud="28800")
        before = matrix.config_digest(self.root)
        # 非 rcd*.csv 文件（即使内容冲突/非法）与同名目录都应被忽略，与 file_scanner.rs 保持一致
        (self.root / "other.csv").write_text("not,a,valid,rcd,file\n", encoding="utf-8")
        self.fixture("backup.csv", device="13", baud="9600")
        (self.root / "rcd_dir.csv").mkdir()

        self.assertEqual(matrix.load_ports(self.root), {"/dev/ttyWCH4": [(13, 29, 28800)]})
        self.assertEqual(matrix.config_digest(self.root), before)

        manifest_path = self.root / "manifest.json"
        observe.export_manifest(self.root, manifest_path)
        manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
        self.assertEqual(len(manifest), 1)
        self.assertEqual(manifest[0]["kks"], "test_READY")
        self.assertEqual(manifest[0]["device_id"], 13)

    def test_opc_observe_default_url_is_localhost_and_overridable(self):
        with patch.dict(os.environ, {}, clear=False):
            os.environ.pop("RCD_OPC_URL", None)
            args = observe.build_parser().parse_args(["--manifest", "m.json"])
            self.assertEqual(args.url, "opc.tcp://127.0.0.1:4840")

        with patch.dict(os.environ, {"RCD_OPC_URL": "opc.tcp://10.0.0.5:4840"}, clear=False):
            args = observe.build_parser().parse_args(["--manifest", "m.json"])
            self.assertEqual(args.url, "opc.tcp://10.0.0.5:4840")
            explicit = observe.build_parser().parse_args(
                ["--manifest", "m.json", "--url", "opc.tcp://10.0.0.9:4840"]
            )
            self.assertEqual(explicit.url, "opc.tcp://10.0.0.9:4840")

    def test_parity_run_progress_handles_non_utf8_and_malformed_lines(self):
        log = self.root / "run.jsonl"
        log.write_bytes(
            b'{"type":"query","result":"valid","error_marks":0}\n'
            b'\xff\xfe broken\n'
            b'{"type":"query"}\n'
            b'{"type":"query","result":"timeout","error_marks":2}\n'
        )
        counts, marked = parity_run.progress(log)
        self.assertEqual(counts, {"valid": 1, "timeout": 1})
        self.assertEqual(marked, 1)

    def test_parity_run_terminate_process_group_handles_posix_and_fallback(self):
        proc = MagicMock()
        proc.poll.return_value = None
        proc.pid = 4321

        # 模拟 POSIX：使用 os.killpg 且优雅吞掉 ProcessLookupError
        killpg_mock = MagicMock(side_effect=[None, ProcessLookupError()])
        with patch.object(parity_run.os, "killpg", killpg_mock, create=True):
            parity_run.terminate_process_group(proc, force=False)
            sig_kill = getattr(signal, "SIGKILL", signal.SIGTERM)
            with patch.object(parity_run.signal, "SIGKILL", sig_kill, create=True):
                parity_run.terminate_process_group(proc, force=True)
        self.assertEqual(killpg_mock.call_count, 2)
        self.assertEqual(killpg_mock.call_args_list[0].args, (4321, signal.SIGTERM))

        # 模拟无 killpg 平台（如 Windows）：回退到 terminate / kill
        with patch.object(parity_run, "hasattr", return_value=False, create=True):
            parity_run.terminate_process_group(proc, force=False)
            parity_run.terminate_process_group(proc, force=True)
        proc.terminate.assert_called_once()
        proc.kill.assert_called_once()

    def test_gateway_detection_fails_closed(self):
        for code in (0, 1, 2):
            with self.subTest(code=code), patch.object(
                matrix.subprocess, "run", return_value=subprocess.CompletedProcess([], code)
            ):
                if code == 2:
                    with self.assertRaises(RuntimeError):
                        matrix.gateway_running()
                else:
                    self.assertEqual(matrix.gateway_running(), code == 0)

    def test_each_timing_phase_changes_only_one_option(self):
        for name in ("noclear", "gap100", "gap220", "address2", "earlyread", "pre0", "timeout600"):
            mode, rx, overrides = matrix.PHASES[name]
            self.assertEqual((mode, rx), ("delay", "raw"))
            self.assertEqual(len(overrides), 1)

    def test_progress_handles_non_utf8_bytes_without_crashing(self):
        log = self.root / "probe.jsonl"
        log.write_bytes(
            b'{"type":"query","result":"valid","error_marks":0}\n'
            b'\xff\xfe bad line\n'
            b'[1, 2, 3]\n'
            b'"plain-string"\n'
            b'{"type":"query"}\n'
            b'{"type":"query","result":"timeout","error_marks":1}\n'
        )
        counts, marks = matrix.progress(log)
        self.assertEqual(counts, {"valid": 1, "timeout": 1})
        self.assertEqual(marks, 1)

    def test_export_manifest_exports_all_rows_and_honors_optional_limit(self):
        with (self.root / "rcd_many.csv").open("w", newline="", encoding="utf-8-sig") as stream:
            csv.writer(stream).writerows([
                ["COM", "/dev/ttyWCH4"], ["BaudRate", "28800"], ["IsSpecial", "FALSE"],
                ["ComIndex", "1"], ["DeviceID", "13"], ["DataLen", "29"], ["Pre", "test_"],
                ["KKS", "Type"],
                ["P1", "bool"], ["P2", "bool"], ["P3", "bool"], ["P4", "uint"], ["P5", "float"],
            ])
        full_path = self.root / "manifest_all.json"
        observe.export_manifest(self.root, full_path)
        full = json.loads(full_path.read_text(encoding="utf-8"))
        self.assertEqual([item["kks"] for item in full], ["test_P1", "test_P2", "test_P3", "test_P4", "test_P5"])

        capped_path = self.root / "manifest_capped.json"
        observe.export_manifest(self.root, capped_path, max_points_per_csv=2)
        capped = json.loads(capped_path.read_text(encoding="utf-8"))
        self.assertEqual([item["kks"] for item in capped], ["test_P1", "test_P2"])

    def test_parity_run_gateway_detection_fails_closed(self):
        for code in (0, 1, 2):
            with self.subTest(code=code), patch.object(
                parity_run.subprocess, "run", return_value=subprocess.CompletedProcess([], code)
            ):
                if code == 2:
                    with self.assertRaises(RuntimeError):
                        parity_run.gateway_running()
                else:
                    self.assertEqual(parity_run.gateway_running(), code == 0)


if __name__ == "__main__":
    unittest.main()
