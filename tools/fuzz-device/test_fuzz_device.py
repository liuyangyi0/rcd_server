"""Offline unit tests for fuzz_device.py protocol validation, inputs, parity, and lifecycle."""
from __future__ import annotations

import queue
import unittest
from unittest.mock import patch

import serial

import fuzz_device as fuzz


def make_status_frame(addr: int, wire_len: int, payload: bytes | None = None, cmd: int = fuzz.READ_STATUS) -> bytes:
    if payload is None:
        payload = bytes((i + 1) & 0xFF for i in range(wire_len + 1))
    body = bytes([addr, cmd, wire_len]) + payload
    return body + bytes([fuzz.compute_crc(body)])


class FakeSerial:
    def __init__(self):
        self.parity = serial.PARITY_NONE
        self.writes: list[tuple[str, bytes]] = []
        self.flushed = 0
        self.is_open = True
        self.timeout = 0.4

    def write(self, data: bytes):
        self.writes.append((self.parity, bytes(data)))
        return len(data)

    def flush(self):
        self.flushed += 1

    def reset_input_buffer(self):
        pass

    def reset_output_buffer(self):
        pass

    def read(self, _size: int) -> bytes:
        return b""

    def close(self):
        self.is_open = False


class FuzzDeviceTests(unittest.TestCase):
    def test_validate_fuzz_params_accepts_valid_boundaries(self):
        self.assertEqual(
            fuzz.validate_fuzz_params("COM3", 28800, 11, 29, 0, 1),
            ("COM3", 28800, 11, 29, 0, 1),
        )
        self.assertEqual(
            fuzz.validate_fuzz_params(" /dev/ttyWCH0 ", 9600, 0, 255, 50, 10),
            ("/dev/ttyWCH0", 9600, 0, 255, 50, 10),
        )

    def test_validate_fuzz_params_rejects_invalid_values(self):
        invalid_cases = [
            ("", 28800, 11, 29, 50, 1),
            ("   ", 28800, 11, 29, 50, 1),
            ("COM3", 0, 11, 29, 50, 1),
            ("COM3", -9600, 11, 29, 50, 1),
            ("COM3", 28800, -1, 29, 50, 1),
            ("COM3", 28800, 256, 29, 50, 1),
            ("COM3", 28800, 11, -1, 50, 1),
            ("COM3", 28800, 11, 256, 50, 1),
            ("COM3", 28800, 11, 29, -1, 1),
            ("COM3", 28800, 11, 29, 50, 0),
            ("COM3", 28800, 11, 29, 50, -5),
        ]
        for case in invalid_cases:
            with self.subTest(case=case):
                with self.assertRaises(ValueError):
                    fuzz.validate_fuzz_params(*case)

    def test_is_valid_status_response_accepts_zero_and_device_addr_and_both_len_meanings(self):
        # 响应帧 [Addr=0x00, CMD=0x08, Len=1, 0x12, 0x34, CRC=0x4F] (总长 6)
        frame_zero_addr = bytes([0x00, 0x08, 0x01, 0x12, 0x34, 0x4F])
        # 两种部署口径：data_len == wire_len (len=data_len+5) 与 data_len == wire_len+1 (len=data_len+4)
        self.assertTrue(fuzz.is_valid_status_response(frame_zero_addr, device_id=11, data_len=1))
        self.assertTrue(fuzz.is_valid_status_response(frame_zero_addr, device_id=11, data_len=2))
        self.assertFalse(fuzz.is_valid_status_response(frame_zero_addr, device_id=11, data_len=3))

        # 响应帧地址等于目标 device_id，wire_len=28 (29 状态字节，总长 33)
        frame_dev_addr = make_status_frame(addr=11, wire_len=28)
        self.assertEqual(len(frame_dev_addr), 33)
        self.assertTrue(fuzz.is_valid_status_response(frame_dev_addr, device_id=11, data_len=29))
        self.assertTrue(fuzz.is_valid_status_response(frame_dev_addr, device_id=11, data_len=28))
        self.assertFalse(fuzz.is_valid_status_response(frame_dev_addr, device_id=12, data_len=29))

    def test_is_valid_status_response_rejects_malformed_and_all_zero_frames(self):
        valid = make_status_frame(addr=0x00, wire_len=2)
        # 全零帧（即使 device_id=0, data_len=0）
        self.assertFalse(fuzz.is_valid_status_response(bytes(5), device_id=0, data_len=0))
        self.assertFalse(fuzz.is_valid_status_response(bytes(34), device_id=0, data_len=29))
        # 空 / 截断 / 尾随字节 / 错命令 / 错 CRC
        self.assertFalse(fuzz.is_valid_status_response(None, 11, 3))
        self.assertFalse(fuzz.is_valid_status_response(b"", 11, 3))
        self.assertFalse(fuzz.is_valid_status_response(valid[:-1], 11, 3))
        self.assertFalse(fuzz.is_valid_status_response(valid + b"\x00", 11, 3))
        bad_cmd = make_status_frame(addr=0x00, wire_len=2, cmd=0x09)
        self.assertFalse(fuzz.is_valid_status_response(bad_cmd, 11, 3))
        bad_crc = valid[:-1] + bytes([(valid[-1] + 1) & 0xFF])
        self.assertFalse(fuzz.is_valid_status_response(bad_crc, 11, 3))

    def test_write_serial_frame_supports_none_and_mark_space_parity(self):
        frame = fuzz.build_poll_frame(11, 29)

        # 默认 None (8N1) 一次写入完整帧，不切换校验位
        ser_none = FakeSerial()
        fuzz.write_serial_frame(ser_none, frame, 28800, mark_space_parity=False)
        self.assertEqual(ser_none.writes, [(serial.PARITY_NONE, frame)])

        # 9 位 Mark/Space：首字节 Mark，其余负载 Space
        ser_ms = FakeSerial()
        with patch.object(fuzz.time, "sleep"):
            fuzz.write_serial_frame(ser_ms, frame, 28800, mark_space_parity=True)
        self.assertEqual(
            ser_ms.writes,
            [(serial.PARITY_MARK, frame[:1]), (serial.PARITY_SPACE, frame[1:])],
        )
        self.assertEqual(ser_ms.parity, serial.PARITY_SPACE)

    def test_runner_always_pushes_done_on_open_and_worker_exceptions(self):
        # 情况 1：open_port 抛出未预期异常，仍必须推送 ('DONE', False)
        q1: queue.Queue = queue.Queue()
        runner1 = fuzz.FuzzRunner("COM99", 28800, 11, 29, 0, 1, q1)
        with patch.object(runner1, "open_port", side_effect=RuntimeError("unexpected open crash")):
            runner1.run_categories(["valid"])
        items1 = []
        while not q1.empty():
            items1.append(q1.get_nowait())
        self.assertIn(("DONE", False), items1)

        # 情况 2：测试函数与 close_port 均抛出异常，仍必须推送 ('DONE', False)
        q2: queue.Queue = queue.Queue()
        runner2 = fuzz.FuzzRunner("COM99", 28800, 11, 29, 0, 1, q2)
        with (
            patch.object(runner2, "open_port", return_value=True),
            patch.object(runner2, "flush_buffers"),
            patch.object(runner2, "test_valid", side_effect=RuntimeError("boom")),
            patch.object(runner2, "close_port", side_effect=OSError("close boom")),
        ):
            runner2.run_categories(["valid"])
        items2 = []
        while not q2.empty():
            items2.append(q2.get_nowait())
        self.assertEqual(items2[-1], ("DONE", False))

    def test_rapid_fire_records_full_blast_data_and_checks_send_ok(self):
        q_ok: queue.Queue = queue.Queue()
        runner_ok = fuzz.FuzzRunner("/dev/pts/9", 28800, 11, 29, 0, 1, q_ok)
        runner_ok.port = FakeSerial()
        runner_ok.summaries["rapid_fire"] = fuzz.CategorySummary("rapid_fire", "极速连发")
        frame = runner_ok.valid_frame()
        with (
            patch.object(fuzz.time, "sleep"),
            patch.object(runner_ok, "check_alive", return_value=True),
        ):
            runner_ok.test_rapid_fire()
        self.assertEqual(len(runner_ok.results), 1)
        self.assertEqual(runner_ok.results[0].sent, frame * 100)
        self.assertTrue(runner_ok.results[0].device_alive)
        self.assertEqual(runner_ok.summaries["rapid_fire"].total, 100)
        self.assertTrue(runner_ok.summaries["rapid_fire"].alive_after)

        q_err: queue.Queue = queue.Queue()
        runner_err = fuzz.FuzzRunner("/dev/pts/9", 28800, 11, 29, 0, 1, q_err)
        runner_err.port = FakeSerial()
        runner_err.summaries["rapid_fire"] = fuzz.CategorySummary("rapid_fire", "极速连发")
        calls = {"count": 0}

        def fail_on_fourth(*_args, **_kwargs):
            calls["count"] += 1
            if calls["count"] == 4:
                raise serial.SerialException("write timeout")

        with (
            patch.object(fuzz.time, "sleep"),
            patch.object(fuzz, "write_serial_frame", side_effect=fail_on_fourth),
            patch.object(runner_err, "check_alive", return_value=True),
        ):
            runner_err.test_rapid_fire()
        self.assertEqual(len(runner_err.results), 1)
        self.assertEqual(runner_err.results[0].sent, frame * 3)
        self.assertFalse(runner_err.results[0].device_alive)
        self.assertEqual(runner_err.summaries["rapid_fire"].total, 3)
        self.assertFalse(runner_err.summaries["rapid_fire"].alive_after)


if __name__ == "__main__":
    unittest.main()
