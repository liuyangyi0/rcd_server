"""Fixture guard regression; run only in the remote isolated test environment."""
import unittest

from run_opc_checks import serial_enabled


class FixtureSafetyTests(unittest.TestCase):
    def test_input_policy_and_commented_switches_do_not_enable_serial(self):
        self.assertFalse(serial_enabled(
            "input_expiry_enabled = true\n"
            "enabled = false\ntransmit_enabled = false\n# enabled = true\n"
        ))

    def test_each_actual_switch_is_rejected_with_spacing_comments_and_crlf(self):
        for field in ("enabled", "transmit_enabled"):
            for ending in ("\n", " # fixture must reject\r\n"):
                with self.subTest(field=field, ending=ending):
                    self.assertTrue(serial_enabled("  " + field + "\t=\ttrue" + ending))


if __name__ == "__main__":
    unittest.main()
