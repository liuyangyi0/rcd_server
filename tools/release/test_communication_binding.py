"""Temporary evidence and mocked systemd only; never inspect an installed service."""
import json
import os
from pathlib import Path
import stat
import tempfile
import types
import unittest
from unittest import mock

import release_probe
from deployment import require_no_unfinished_release
from release import Release


class CommunicationBindingTests(unittest.TestCase):
    def test_ensure_owned_directory_chowns_root_owned_dropin_dir_and_rejects_unsafe(self):
        import local_network_install as installer
        account = types.SimpleNamespace(pw_uid=1000, pw_gid=1000)
        dropin = self.base / 'rcd-manager.service.d'
        dropin.mkdir(mode=0o755)
        chowns = []
        chmods = []
        with mock.patch.object(installer.os, 'fstat',
                               return_value=types.SimpleNamespace(st_uid=0, st_mode=stat.S_IFDIR | 0o755)), \
                mock.patch.object(installer.os, 'fchown', side_effect=lambda fd, u, g: chowns.append((u, g))), \
                mock.patch.object(installer.os, 'fchmod', side_effect=lambda fd, m: chmods.append(m)), \
                mock.patch.object(installer.os, 'fsync'):
            installer.ensure_owned_directory(dropin, 0o750, account)
        self.assertEqual(chowns, [(1000, 1000)])
        self.assertEqual(chmods, [0o750])
        # Symlink drop-in directory is strictly rejected.
        link = self.base / 'linked.service.d'
        link.symlink_to(dropin, target_is_directory=True)
        with self.assertRaises(OSError):
            installer.ensure_owned_directory(link, 0o750, account)
        # World-writable directory is rejected even if root-owned.
        with mock.patch.object(installer.os, 'fstat',
                               return_value=types.SimpleNamespace(st_uid=0, st_mode=stat.S_IFDIR | 0o777)):
            with self.assertRaisesRegex(RuntimeError, 'world-writable'):
                installer.ensure_owned_directory(dropin, 0o750, account)
        # Directory owned by an unrelated non-root user is rejected.
        with mock.patch.object(installer.os, 'fstat',
                               return_value=types.SimpleNamespace(st_uid=2000, st_mode=stat.S_IFDIR | 0o750)):
            with self.assertRaisesRegex(RuntimeError, 'owner mismatch'):
                installer.ensure_owned_directory(dropin, 0o750, account)

    def test_network_install_loads_and_requires_current_target(self):
        import local_network_install as installer
        with mock.patch.object(installer.os, 'geteuid', return_value=0), mock.patch.object(
                installer.subprocess, 'check_output', return_value='192.168.10.31'):
            with self.assertRaisesRegex(RuntimeError, 'paused-control'):
                installer.install(self.base / 'unused', 'unused', True, '192.168.10.46')
            with mock.patch.object(installer, 'sha', return_value='different'):
                with self.assertRaisesRegex(RuntimeError, 'candidate binary differs'):
                    installer.install(self.base / 'unused', 'unused', True, '192.168.10.31')

    def test_address_change_requires_bound_alias_and_local_identity(self):
        binding = self.base / 'local-bindings.json'
        profile = {'host':'192.168.10.46','component':'manager'}
        with mock.patch.object(release_probe, 'LOCAL_BINDINGS', binding), \
                mock.patch.object(release_probe,'registered_agent_host', return_value='192.168.10.46'), mock.patch.object(
                release_probe.subprocess, 'check_output', return_value='192.168.10.31'):
            self.assertFalse(release_probe.matches_target(profile,'192.168.10.31','manager','rcd46'))
            binding.write_text(json.dumps({'schema_version':1,'sources':{'rcd-46':'opc.tcp://127.0.0.1:4841'},
                                           'agents':{'real-lower':'http://127.0.0.1:8090'}}))
            self.assertTrue(release_probe.matches_target(profile,'192.168.10.31','manager','rcd46'))
            self.assertFalse(release_probe.matches_target(profile,'192.168.10.31','manager','rcd58'))
            self.assertFalse(release_probe.matches_target(profile,'192.168.10.32','manager','rcd46'))
            self.assertFalse(release_probe.matches_target(dict(profile,host='192.168.10.58'),'192.168.10.31','manager','rcd46'))
        profile['communicate_agent'] = dict(release_probe.COMMUNICATION_AGENT_GUARD,url='http://192.168.10.46:8092')
        self.assertEqual(release_probe.communication_guard(profile)['url'],'http://127.0.0.1:8092')
        profile['communicate_agent']['url']='http://192.168.10.58:8092'
        with self.assertRaises(ValueError):
            release_probe.communication_guard(profile)

    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.base = Path(temporary.name)
        self.runtime = self.base / 'runtime'
        self.entry = self.base / 'bin/rcd_communicate'
        self.home = self.base / 'home'
        for path in (self.runtime, self.entry.parent, self.home):
            path.mkdir()
        self.agent = self.entry.with_name('RcdCommunicateAgent')
        self.unit = self.home / 'rcd-communicate-agent.service'
        for name, value in (('COMMUNICATION_ROOT', self.runtime), ('COMMUNICATION_ENTRY', self.entry),
                            ('COMMUNICATION_RECEIPT_OWNER', os.getuid())):
            patcher = mock.patch.object(release_probe, name, value)
            patcher.start()
            self.addCleanup(patcher.stop)
        patcher = mock.patch('release_probe.communication_agent_paths',
                             return_value=(self.agent, self.runtime / 'agent', self.unit))
        patcher.start()
        self.addCleanup(patcher.stop)
        patcher = mock.patch('pwd.getpwnam', return_value=types.SimpleNamespace(pw_uid=os.geteuid()))
        patcher.start()
        self.addCleanup(patcher.stop)
        patcher = mock.patch('release_probe.subprocess.run', return_value=types.SimpleNamespace(
            returncode=1, stdout='LoadState=not-found\nMainPID=0\nActiveState=inactive\nSubState=dead\nJob=\n'))
        self.systemctl = patcher.start()
        self.addCleanup(patcher.stop)
        self.release = types.SimpleNamespace(entry=self.entry, runtime=self.runtime, p={'component': 'communicate'})

    def receipt(self, phase='prepared', **changes):
        record = {'operation_id': 'migration-1', 'phase': phase, 'config_sha256': 'a' * 64,
                  'agent_sha256': 'b' * 64, 'backup': str(self.runtime / 'agent-migration-backup-migration-1')}
        if phase == 'completed':
            record.update(pid=123, binary_sha256='c' * 64)
        record.update(changes)
        path = self.runtime / 'agent-migration.json'
        path.write_text(json.dumps(record))
        path.chmod(0o600)
        return record

    def test_legacy_without_migration_and_original_completed_receipts_remain_usable(self):
        require_no_unfinished_release(self.release)
        original = self.receipt('completed')  # No new schema fields required.
        self.assertEqual(release_probe.communication_migration(), original)
        require_no_unfinished_release(self.release)
        self.systemctl.assert_not_called()

    def test_prepared_gap_requires_no_agent_files_or_loaded_unit(self):
        self.receipt()
        require_no_unfinished_release(self.release)
        for path in (self.agent, self.unit, self.runtime / 'agent'):
            path.write_text('an activation effect')
            with self.assertRaisesRegex(RuntimeError, 'unfinished communication migration'):
                require_no_unfinished_release(self.release)
            path.unlink()
        for state in ('LoadState=loaded\nMainPID=0\nActiveState=inactive\nSubState=dead\nJob=\n',
                      'LoadState=not-found\nMainPID=123\nActiveState=active\nSubState=running\nJob=\n',
                      ''):
            self.systemctl.return_value.stdout = state
            with self.assertRaisesRegex(RuntimeError, 'unfinished communication migration'):
                require_no_unfinished_release(self.release)

    def test_other_unfinished_phases_and_missing_receipt_keep_publishers_blocked(self):
        for phase in ('prepare_intent', 'activate_intent'):
            self.receipt(phase)
            with self.assertRaisesRegex(RuntimeError, 'unfinished communication migration'):
                require_no_unfinished_release(self.release)
        (self.runtime / 'agent-migration.json').unlink()
        (self.runtime / 'agent-managed').write_text('migration-1\n')
        with self.assertRaisesRegex(RuntimeError, 'evidence is missing'):
            require_no_unfinished_release(self.release)

    def test_forged_writable_or_mismatched_receipts_are_rejected(self):
        path = self.runtime / 'agent-migration.json'
        self.receipt()
        path.chmod(0o666)
        with self.assertRaisesRegex(RuntimeError, 'not trusted'):
            release_probe.communication_migration()
        for changes in ({'phase': 'unknown'}, {'backup': '/another/migration'},
                        {'agent_sha256': 'not-a-hash'}, {'operation_id': '../escape'}):
            self.receipt(**changes)
            with self.assertRaisesRegex(RuntimeError, 'identity is invalid'):
                require_no_unfinished_release(self.release)
        self.receipt()
        with mock.patch.object(release_probe, 'COMMUNICATION_RECEIPT_OWNER', os.getuid() + 1):
            with self.assertRaisesRegex(RuntimeError, 'not trusted'):
                release_probe.communication_migration()

    def test_completed_migration_cannot_omit_or_redirect_the_real_process_guard(self):
        self.receipt('completed')
        for name in ('source', 'releases'):
            (self.base / name).mkdir()
        self.entry.write_bytes(b'communication')
        profile = {'host': '192.168.10.46', 'component': 'communicate', 'runtime_dir': str(self.runtime),
                   'source_dir': str(self.base / 'source'), 'release_dir': str(self.base / 'releases'),
                   'executable': str(self.entry), 'databases': [],
                   'control': {'kind': 'systemd-user', 'run_as': 'lenovo', 'unit': 'rcd-communicate.service'}}
        runner = Release(profile, profile['host'], 'communicate')
        runner.systemctl = mock.Mock(return_value='LoadState=loaded\nActiveState=inactive\nSubState=dead\nMainPID=0\nJob=')
        with self.assertRaisesRegex(RuntimeError, 'fixed Agent guard'):
            runner.require_stopped_communicate()
        guard = dict(release_probe.COMMUNICATION_AGENT_GUARD)
        profile['communicate_agent'] = guard
        state = {'instance_id': guard['instance_id'], 'gateway_instance_id': 'communicate-46', 'executable': str(self.entry), 'work_dir': str(self.runtime),
                 'state': 'stopped', 'desired_state': 'stopped', 'pid': 0}
        runner.json_request = mock.Mock(return_value=state)
        runner.require_stopped_communicate()
        runner.json_request.assert_called_once_with('/api/v1/process', control=guard)
        state.update(state='running', desired_state='running', pid=123)
        with self.assertRaises(RuntimeError):
            runner.require_stopped_communicate()
