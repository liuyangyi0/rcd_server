import contextlib
import fcntl
import io
import json
import os
from pathlib import Path
import sqlite3
import stat
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import install_platform
from install_platform import (
    PRODUCTION_SNAPSHOT_FILES,
    acquire_platform_update_lock,
    collect_snapshot_files,
    ensure_service_subdir_nofollow,
    idle,
    open_root_directory,
    require_platform_node,
    restore_database,
)


class PlatformRecoveryTests(unittest.TestCase):
    @patch('os.geteuid', return_value=0)
    @patch('install_platform.registered_platform_agent', return_value=True)
    def test_platform_node_verified_without_lan_ip(self, registered, _):
        with tempfile.TemporaryDirectory() as folder:
            path = Path(folder) / 'local-bindings.json'
            binding = {'schema_version': 1, 'sources': {'rcd-46': 'opc.tcp://127.0.0.1:4841'},
                       'agents': {'real-lower': 'http://127.0.0.1:8090'}, 'platform_url': 'http://127.0.0.1:3000'}
            path.write_text(json.dumps(binding))
            require_platform_node(path)
            registered.return_value = False
            with self.assertRaises(RuntimeError):
                require_platform_node(path)
            registered.return_value = True
            binding['sources'] = {'rcd-58': 'opc.tcp://127.0.0.1:4841'}
            path.write_text(json.dumps(binding))
            with self.assertRaises(RuntimeError):
                require_platform_node(path)

    def test_pending_first_install_blocks_platform_restart(self):
        with tempfile.TemporaryDirectory() as temp:
            path = Path(temp) / 'platform.sqlite'
            with sqlite3.connect(path) as db:
                db.execute('create table task(status text)')
                db.execute('create table rcd_host_setup_active(setup_id text)')
                db.execute("insert into rcd_host_setup_active values('unknown')")
            with self.assertRaisesRegex(RuntimeError, 'host setup'):
                idle(path)

    def test_stopping_native_task_blocks_platform_restart(self):
        with tempfile.TemporaryDirectory() as temp:
            path = Path(temp) / 'platform.sqlite'
            with sqlite3.connect(path) as db:
                db.execute('create table task(status text)')
                db.execute("insert into task values('stopping')")
            with self.assertRaisesRegex(RuntimeError, 'native tasks are active'):
                idle(path)

    def test_backup_failure_before_start_keeps_only_live_database(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp); db = root / 'live.sqlite'; backup = root / 'backup'; backup.mkdir()
            db.write_bytes(b'original untouched'); (backup / 'semaphore.sqlite').write_bytes(b'incomplete')
            restore_database(db, backup, False, os.getuid(), os.getgid())
            self.assertEqual(db.read_bytes(), b'original untouched')
            self.assertFalse((backup / 'failed-database').exists())

    def test_corrupt_restore_backup_is_checked_before_moving_current_db(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp); db = root / 'live.sqlite'; backup = root / 'backup'; backup.mkdir()
            db.write_bytes(b'current'); (backup / 'semaphore.sqlite').write_bytes(b'corrupt')
            with self.assertRaises(sqlite3.DatabaseError):
                restore_database(db, backup, True, os.getuid(), os.getgid())
            self.assertEqual(db.read_bytes(), b'current')

    def test_after_migration_restore_matching_database_and_keep_failed_copy(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp); db = root / 'live.sqlite'; backup = root / 'backup'; backup.mkdir()
            with sqlite3.connect(backup / 'semaphore.sqlite') as c: c.execute('pragma user_version=1')
            with sqlite3.connect(db) as c: c.execute('pragma user_version=2')
            restore_database(db, backup, True, os.getuid(), os.getgid())
            with sqlite3.connect(db) as c: self.assertEqual(c.execute('pragma user_version').fetchone()[0], 1)
            with sqlite3.connect(backup / 'failed-database') as c: self.assertEqual(c.execute('pragma user_version').fetchone()[0], 2)

    def test_symlink_packages_dir_and_database_are_refused(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            target = root / 'target'; target.mkdir()
            (root / 'rcd-packages').symlink_to(target, target_is_directory=True)
            with self.assertRaises(OSError):
                ensure_service_subdir_nofollow(root, 'rcd-packages', 0o700, os.getuid(), os.getgid())
            backup = root / 'backup'; backup.mkdir()
            with sqlite3.connect(backup / 'semaphore.sqlite') as c: c.execute('pragma user_version=1')
            outside = root / 'outside.sqlite'; outside.write_bytes(b'untouched')
            db_link = root / 'live.sqlite'; db_link.symlink_to(outside)
            with self.assertRaisesRegex(RuntimeError, 'symlink'):
                restore_database(db_link, backup, True, os.getuid(), os.getgid())
            self.assertEqual(outside.read_bytes(), b'untouched')

    def test_production_snapshot_allowlist_excludes_one_off_migration_playbooks(self):
        excluded = {
            'tools/ansible/identity-network.yml',
            'tools/ansible/communication-agent.yml',
            'tools/ansible/local-network-46.yml',
            'tools/ansible/identity-platform.yml',
            'tools/ansible/identity-platform-origin.yml',
            'tools/ansible/local-network-platform-restart.yml',
        }
        self.assertTrue(excluded.isdisjoint(set(PRODUCTION_SNAPSHOT_FILES)))
        with tempfile.TemporaryDirectory() as temp:
            source = Path(temp)
            for rel in PRODUCTION_SNAPSHOT_FILES:
                p = source / rel; p.parent.mkdir(parents=True, exist_ok=True); p.write_text('ok')
            for rel in excluded:
                p = source / rel; p.parent.mkdir(parents=True, exist_ok=True); p.write_text('one-off')
            files = collect_snapshot_files(source)
            self.assertEqual(set(files), set(PRODUCTION_SNAPSHOT_FILES))
            self.assertTrue(excluded.isdisjoint(files))

    def test_platform_update_lock_coordinates_with_legacy_lock_dir(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            admin_dir = root / 'admin'
            legacy_dir = root / 'legacy'
            legacy_dir.mkdir(mode=0o700)
            legacy_lock = legacy_dir / '.platform-update.lock'
            # An older script holding the legacy lock blocks the new lock helper.
            with legacy_lock.open('a') as held:
                fcntl.flock(held, fcntl.LOCK_EX | fcntl.LOCK_NB)
                with self.assertRaises(BlockingIOError):
                    with acquire_platform_update_lock(admin_dir=admin_dir, legacy_lock_dir=legacy_dir):
                        self.fail('should not acquire while legacy lock is held')
            # While the new lock helper is held, an older script cannot take the legacy lock.
            with acquire_platform_update_lock(admin_dir=admin_dir, legacy_lock_dir=legacy_dir):
                with legacy_lock.open('a') as peer:
                    with self.assertRaises(BlockingIOError):
                        fcntl.flock(peer, fcntl.LOCK_EX | fcntl.LOCK_NB)
            # Missing legacy dir does not fail acquisition.
            with acquire_platform_update_lock(admin_dir=admin_dir, legacy_lock_dir=root / 'missing'):
                self.assertTrue((admin_dir / '.platform-update.lock').is_file())
            # Symlink legacy lock file is strictly rejected.
            outside = root / 'outside'
            outside.write_text('x')
            legacy_lock.unlink()
            legacy_lock.symlink_to(outside)
            with self.assertRaises(OSError):
                with acquire_platform_update_lock(admin_dir=admin_dir, legacy_lock_dir=legacy_dir):
                    self.fail('symlink legacy lock must be rejected')

    def test_open_root_directory_repairs_legacy_service_or_group_writable_dirs(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp).resolve()
            target = root / 'opt' / 'semaphore' / 'playbooks'
            target.mkdir(parents=True)
            for uid, mode in ((999, 0o755), (0, 0o775), (999, 0o775)):
                with self.subTest(uid=uid, mode=oct(mode)):
                    state = {'uid': uid, 'mode': mode}
                    chowns = []
                    chmods = []

                    def fake_fstat(fd):
                        p = Path(os.readlink('/proc/self/fd/' + str(fd)))
                        if p == target:
                            return SimpleNamespace(st_uid=state['uid'], st_mode=stat.S_IFDIR | state['mode'])
                        return SimpleNamespace(st_uid=0, st_mode=stat.S_IFDIR | 0o755)

                    def fake_fchown(fd, new_uid, new_gid):
                        chowns.append((new_uid, new_gid))
                        state['uid'] = new_uid

                    def fake_fchmod(fd, new_mode):
                        chmods.append(new_mode)
                        state['mode'] = new_mode

                    stderr = io.StringIO()
                    with patch.object(install_platform.os, 'fstat', side_effect=fake_fstat), \
                            patch.object(install_platform.os, 'fchown', side_effect=fake_fchown), \
                            patch.object(install_platform.os, 'fchmod', side_effect=fake_fchmod), \
                            patch.object(install_platform.os, 'fsync'), \
                            patch.object(install_platform.os, 'geteuid', return_value=0), \
                            patch.object(install_platform, '_service_account_uid', return_value=999), \
                            contextlib.redirect_stderr(stderr):
                        fd = open_root_directory(target, leaf_mode=0o755, legacy_paths=frozenset({target}))
                        os.close(fd)
                    self.assertIn('warning:', stderr.getvalue())
                    self.assertEqual(state['uid'], 0)
                    self.assertEqual(state['mode'], 0o755)
                    if uid != 0:
                        self.assertEqual(chowns, [(0, 0)])
                    self.assertEqual(chmods, [0o755])

    def test_open_root_directory_still_rejects_world_writable_symlinks_and_unknown_owner(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp).resolve()
            real = root / 'real'
            real.mkdir()
            link = root / 'link'
            link.symlink_to(real, target_is_directory=True)
            with patch.object(install_platform.os, 'fstat',
                              return_value=SimpleNamespace(st_uid=0, st_mode=stat.S_IFDIR | 0o755)):
                with self.assertRaises(OSError):
                    open_root_directory(link, leaf_mode=0o755, legacy_paths=frozenset({link}))
            for uid, mode in ((0, 0o777), (999, 0o757), (1001, 0o755)):
                with self.subTest(uid=uid, mode=oct(mode)):
                    def fake_fstat(fd):
                        p = Path(os.readlink('/proc/self/fd/' + str(fd)))
                        if p == real:
                            return SimpleNamespace(st_uid=uid, st_mode=stat.S_IFDIR | mode)
                        return SimpleNamespace(st_uid=0, st_mode=stat.S_IFDIR | 0o755)

                    with patch.object(install_platform.os, 'fstat', side_effect=fake_fstat), \
                            patch.object(install_platform.os, 'geteuid', return_value=0), \
                            patch.object(install_platform, '_service_account_uid', return_value=999):
                        with self.assertRaises(RuntimeError):
                            open_root_directory(real, leaf_mode=0o755, legacy_paths=frozenset({real}))


if __name__ == '__main__': unittest.main()
