"""Isolated unit tests for Semaphore fresh installer compatibility."""
import contextlib
import io
import inspect
from pathlib import Path
import subprocess
import sys
import unittest
from unittest.mock import patch

_SEM_DIR = str(Path(__file__).resolve().parent)
if _SEM_DIR not in sys.path:
    sys.path.insert(0, _SEM_DIR)

import install


class SemaphoreInstallTests(unittest.TestCase):
    def test_admin_user_prefers_password_stdin_then_stdin(self):
        for flag in ('--password-stdin', '--stdin'):
            with self.subTest(flag=flag):
                help_res = subprocess.CompletedProcess([], 0, stdout=f'Usage:\n  {flag}\n', stderr='')
                with patch.object(install.subprocess, 'run', return_value=help_res), \
                        patch.object(install, 'run') as run_mock:
                    install.create_admin_user_without_argv_password(Path('/etc/semaphore/config.json'), 'secret-pw')
                run_mock.assert_called_once()
                args, kwargs = run_mock.call_args
                self.assertIn(flag, args)
                self.assertNotIn('--password', args)
                self.assertEqual(kwargs.get('input'), 'secret-pw\n')
                self.assertTrue(kwargs.get('text'))

    def test_admin_user_falls_back_with_warning_on_pinned_2_19_12(self):
        help_res = subprocess.CompletedProcess(
            [], 0, stdout='Flags:\n  --password string\n  --admin\n', stderr=''
        )
        stderr = io.StringIO()
        stdout = io.StringIO()
        with patch.object(install.subprocess, 'run', return_value=help_res), \
                patch.object(install, 'run') as run_mock, \
                contextlib.redirect_stderr(stderr), \
                contextlib.redirect_stdout(stdout):
            install.create_admin_user_without_argv_password(Path('/etc/semaphore/config.json'), 'secret-pw')
        run_mock.assert_called_once()
        args, kwargs = run_mock.call_args
        self.assertEqual(args[-2:], ('--password', 'secret-pw'))
        self.assertEqual(kwargs, {})
        self.assertIn('warning:', stderr.getvalue())
        self.assertEqual(stdout.getvalue(), '')

    def test_omitting_trusted_hosts_parses_cleanly_and_finish_install_has_default(self):
        self.assertEqual(install.parse_trusted_hosts(''), [])
        self.assertEqual(install.parse_trusted_hosts(' , '), [])
        self.assertEqual(install.parse_trusted_hosts('192.168.10.30, 192.168.10.58'), ['192.168.10.30', '192.168.10.58'])
        with self.assertRaises(ValueError):
            install.parse_trusted_hosts('not-an-ip')
        sig = inspect.signature(install.finish_install)
        self.assertEqual(sig.parameters['trusted_hosts'].default, ())


if __name__ == '__main__':
    unittest.main()
