from contextlib import nullcontext
import json
import os
import tempfile
from pathlib import Path
import types
import unittest
from unittest import mock

import communicate_agent_install as installer
import release_probe
from communicate_agent_install import disabled_config, unit_text
from deployment import durable_json, require_no_unfinished_release


class CommunicationAgentInstallTests(unittest.TestCase):
    def test_fixed_agent_cannot_control_acquisition(self):
        unit = unit_text('192.168.10.30,192.168.10.58,192.168.10.31')
        self.assertIn('--remote-managers 192.168.10.30,192.168.10.58,192.168.10.31 ', unit)
        with self.assertRaises(ValueError):
            unit_text('192.168.10.30,192.168.10.58,not-an-ip')
        self.assertIn('--communicate-config-file /var/lib/rcd/communicate/sync46/config/config.toml', unit)
        self.assertIn('--executable /opt/rcd/bin/rcd_communicate ', unit)
        self.assertNotIn('--lower-config-dir', unit)
        self.assertIn('--host-release-dir /opt/rcd/bin', unit)
        self.assertIn('SendSIGKILL=no', unit)
        self.assertIn('--maintenance-endpoint opc.tcp://127.0.0.1:4842', unit)
        self.assertIn('--ready-address 127.0.0.1:4842', unit)

    def test_live_serial_flags_and_wrong_instance_block_adoption(self):
        text = '''instance_id="communicate-46"
[opc]
bind_ip="0.0.0.0"
advertised_host="192.168.10.46"
port=4842
allow_anonymous_none=true
[[ports]]
enabled=false
[ports.synchronization]
transmit_enabled=false
[[ports.tasks]]
enabled=false
'''
        with tempfile.TemporaryDirectory() as root:
            path = Path(root) / 'config.toml'
            path.write_text(text)
            self.assertEqual(disabled_config(path)['instance_id'], 'communicate-46')
            for changed in (text.replace('enabled=false', 'enabled=true', 1),
                            text.replace('transmit_enabled=false', 'transmit_enabled=true'),
                            text.replace('communicate-46', 'acquisition-46')):
                path.write_text(changed)
                with self.assertRaises(RuntimeError):
                    disabled_config(path)


class CommunicationAgentActivationTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.base = Path(temporary.name)
        self.root = self.base / 'runtime'
        self.entry = self.base / 'bin/rcd_communicate'
        self.agent = self.entry.with_name('RcdCommunicateAgent')
        self.profile_path = self.base / 'communicate.json'
        self.home = self.base / 'home'
        self.unit = self.home / '.config/systemd/user' / installer.UNIT
        for path in (self.root / 'config', self.entry.parent, self.unit.parent):
            path.mkdir(parents=True)
        self.config = self.root / 'config/config.toml'
        self.config.write_text('disabled communication fixture')
        self.entry.write_bytes(b'communication')
        self.binary = self.base / 'verified-agent'
        self.binary.write_bytes(b'agent')
        self.expected = installer.digest(self.binary)
        self.profile = {'host': '192.168.10.46', 'component': 'communicate',
            'executable': str(self.entry), 'runtime_dir': str(self.root),
            'control': {'kind': 'systemd-user', 'run_as': 'lenovo', 'unit': installer.OLD}}
        durable_json(self.profile_path, self.profile)
        self.record = {'operation_id': 'activation-1', 'phase': 'prepared',
            'config_sha256': installer.digest(self.config), 'agent_sha256': self.expected,
            'backup': str(self.root / 'agent-migration-backup-activation-1')}
        durable_json(self.root / 'agent-migration.json', self.record)
        account = types.SimpleNamespace(pw_uid=os.getuid(), pw_gid=os.getgid(), pw_dir=str(self.home))
        patches = [
            mock.patch.multiple(installer, ROOT=self.root, ENTRY=self.entry, AGENT=self.agent, PROFILE=self.profile_path),
            mock.patch.multiple(release_probe, COMMUNICATION_ROOT=self.root, COMMUNICATION_ENTRY=self.entry,
                                COMMUNICATION_RECEIPT_OWNER=os.getuid()),
            mock.patch('release_probe.communication_agent_paths', return_value=(self.agent, self.root / 'agent', self.unit)),
            mock.patch('release_probe.communication_agent_absent', return_value=True),
            mock.patch.object(installer, 'target_lock', side_effect=lambda _: nullcontext()),
            mock.patch.object(installer, 'disabled_config'),
            mock.patch.object(installer, 'stopped', return_value=True),
            mock.patch('pwd.getpwnam', return_value=account),
            mock.patch('os.geteuid', return_value=0),
            mock.patch('os.chown'),
            mock.patch('os.fchown'),
            mock.patch.object(installer, 'running_image_digest', side_effect=lambda pid, entry: installer.digest(entry)),
            mock.patch.object(installer.subprocess, 'check_output', return_value='192.168.10.46\n'),
        ]
        for patcher in patches:
            patcher.start()
            self.addCleanup(patcher.stop)
        patcher = mock.patch.object(installer, 'systemctl')
        self.systemctl = patcher.start()
        self.addCleanup(patcher.stop)
        response = mock.MagicMock()
        response.__enter__.return_value.read.return_value = json.dumps({
            'instance_id': installer.INSTANCE, 'state': 'running', 'executable': str(self.entry), 'pid': 123}).encode()
        opener = mock.Mock()
        opener.open.return_value = response
        patcher = mock.patch.object(installer.urllib.request, 'build_opener', return_value=opener)
        patcher.start()
        self.addCleanup(patcher.stop)
        self.release = types.SimpleNamespace(entry=self.entry, runtime=self.root, p={'component': 'communicate'})

    def activate(self):
        return installer.migrate('activate', self.binary, self.expected, 'activation-1', '192.168.10.46', '192.168.10.30,192.168.10.58,192.168.10.46')

    def assert_guard_before_start(self, *args):
        if args == ('enable', '--now', installer.UNIT):
            saved = json.loads(self.profile_path.read_text())
            self.assertEqual(saved['communicate_agent'], release_probe.COMMUNICATION_AGENT_GUARD)
            self.assertEqual(release_probe.communication_migration()['phase'], 'activate_intent')

    def test_guard_is_durable_before_start_and_original_completion_stays_usable(self):
        self.systemctl.side_effect = self.assert_guard_before_start
        result = self.activate()
        self.assertEqual(result['phase'], 'completed')
        require_no_unfinished_release(self.release)
        calls = list(self.systemctl.call_args_list)
        with self.assertRaises(RuntimeError):
            self.activate()
        self.assertEqual(self.systemctl.call_args_list, calls)  # No blind activation replay.

    def test_interruption_after_start_blocks_the_next_serial_publisher_and_replay(self):
        def interrupted(*args):
            self.assert_guard_before_start(*args)
            if args == ('enable', '--now', installer.UNIT):
                raise KeyboardInterrupt('simulated cancellation after the service started')
        self.systemctl.side_effect = interrupted
        with self.assertRaises(KeyboardInterrupt):
            self.activate()
        self.assertTrue(self.agent.is_file())
        with self.assertRaisesRegex(RuntimeError, 'unfinished communication migration'):
            require_no_unfinished_release(self.release)
        calls = list(self.systemctl.call_args_list)
        with self.assertRaises(RuntimeError):
            self.activate()
        self.assertEqual(self.systemctl.call_args_list, calls)

    def test_profile_write_failure_cannot_start_the_agent_or_lose_the_intent(self):
        def fail_profile(path, value):
            if path == self.profile_path:
                raise OSError('injected profile persistence failure')
            return durable_json(path, value)
        with mock.patch.object(installer, 'durable_json', side_effect=fail_profile):
            with self.assertRaises(OSError):
                self.activate()
        self.systemctl.assert_not_called()
        self.assertFalse(self.agent.exists())
        self.assertFalse(self.unit.exists())
        self.assertNotIn('communicate_agent', json.loads(self.profile_path.read_text()))
        with self.assertRaisesRegex(RuntimeError, 'unfinished communication migration'):
            require_no_unfinished_release(self.release)

    def test_completion_write_failure_retains_protection_for_the_running_child(self):
        def fail_completion(path, value):
            if path.name == 'agent-migration.json' and value['phase'] == 'completed':
                raise OSError('injected completion persistence failure')
            return durable_json(path, value)
        with mock.patch.object(installer, 'durable_json', side_effect=fail_completion):
            with self.assertRaises(OSError):
                self.activate()
        self.systemctl.assert_any_call('enable', '--now', installer.UNIT)
        self.assertEqual(json.loads(self.profile_path.read_text())['communicate_agent'], release_probe.COMMUNICATION_AGENT_GUARD)
        with self.assertRaisesRegex(RuntimeError, 'unfinished communication migration'):
            require_no_unfinished_release(self.release)

    def test_running_exe_digest_mismatch_fails_activation_completion(self):
        with mock.patch.object(installer, 'running_image_digest', return_value='f' * 64):
            with self.assertRaisesRegex(RuntimeError, 'running communication image digest differs'):
                self.activate()
        self.assertEqual(release_probe.communication_migration()['phase'], 'activate_intent')
