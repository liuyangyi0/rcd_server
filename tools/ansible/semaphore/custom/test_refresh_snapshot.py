import fcntl
from pathlib import Path
import sqlite3
import tempfile
import unittest
from unittest.mock import patch

from install_platform import PRODUCTION_SNAPSHOT_FILES
import refresh_snapshot


class API:
    def __init__(self, second_state):
        self.second_state = second_state
        self.calls = []

    def request(self, path, data=None, method=None):
        self.calls.append((path, data, method))
        if '/rcd/operations?' in path:
            return {'items': [{'state': self.second_state if path.endswith('page=2') else 'succeeded'}], 'total_pages': 2}
        if path.endswith('/rcd/host-setups'):
            return {'items': []}
        if data is None:
            return {'git_url': '/previous/snapshot'}
        return data


def make_idle_db(path):
    with sqlite3.connect(path) as db:
        db.execute('create table task(status text)')


class SnapshotTests(unittest.TestCase):
    def test_active_host_setup_blocks_tools_update(self):
        api = API('succeeded')
        original = api.request

        def request(path, *args, **kwargs):
            if path.endswith('/rcd/host-setups'):
                return {'items': [{'state': 'unknown'}]}
            return original(path, *args, **kwargs)

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            db = root / 'semaphore.sqlite'
            make_idle_db(db)
            with patch.object(api, 'request', side_effect=request), \
                    patch.object(refresh_snapshot.os, 'geteuid', return_value=0), \
                    patch.object(refresh_snapshot, 'require_platform_node'):
                with self.assertRaisesRegex(RuntimeError, 'active host setup'):
                    refresh_snapshot.publish(Path('/unused/source'), 1, 2, api,
                                             snapshot_root=root, db_path=db, admin_dir=root / 'admin')

    def test_unresolved_operation_on_second_page_blocks_update(self):
        api = API('unknown')
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            db = root / 'semaphore.sqlite'
            make_idle_db(db)
            with patch.object(refresh_snapshot.os, 'geteuid', return_value=0), \
                    patch.object(refresh_snapshot, 'require_platform_node'):
                with self.assertRaisesRegex(RuntimeError, 'active publication'):
                    refresh_snapshot.publish(Path('/unused/source'), 1, 2, api,
                                             snapshot_root=root, db_path=db, admin_dir=root / 'admin')
        self.assertEqual(len(api.calls), 2)

    def test_active_native_task_in_db_blocks_snapshot(self):
        api = API('succeeded')
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            db = root / 'semaphore.sqlite'
            with sqlite3.connect(db) as conn:
                conn.execute('create table task(status text)')
                conn.execute("insert into task values('stopping')")
            with patch.object(refresh_snapshot.os, 'geteuid', return_value=0), \
                    patch.object(refresh_snapshot, 'require_platform_node'):
                with self.assertRaisesRegex(RuntimeError, 'native tasks are active'):
                    refresh_snapshot.publish(Path('/unused/source'), 1, 2, api,
                                             snapshot_root=root, db_path=db, admin_dir=root / 'admin')

    def test_verified_snapshot_uses_all_pages_and_keeps_old_tree(self):
        for terminal in ('succeeded', 'failed_before_execution', 'partial_failed'):
            with self.subTest(state=terminal):
                self.assert_terminal_allows_snapshot(terminal)

    def assert_terminal_allows_snapshot(self, terminal):
        api = API(terminal)
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            source = root / 'source'
            destination = root / 'snapshots'
            destination.mkdir()
            db = root / 'semaphore.sqlite'
            make_idle_db(db)
            for rel in PRODUCTION_SNAPSHOT_FILES:
                p = source / rel
                p.parent.mkdir(parents=True, exist_ok=True)
                p.write_text('public tool source: ' + rel)
            # One-off migration playbooks must never be copied into snapshots.
            for excluded in ('tools/ansible/identity-network.yml', 'tools/ansible/local-network-46.yml'):
                p = source / excluded
                p.parent.mkdir(parents=True, exist_ok=True)
                p.write_text('one-off migration')
            with patch.object(refresh_snapshot.os, 'geteuid', return_value=0), \
                    patch.object(refresh_snapshot, 'require_platform_node'):
                refresh_snapshot.publish(source, 1, 2, api,
                                         snapshot_root=destination, db_path=db, admin_dir=root / 'admin')
            manifests = list(destination.glob('tools-*/manifest.json'))
            self.assertEqual(len(manifests), 1)
            snap_dir = manifests[0].parent
            self.assertFalse((snap_dir / 'tools/ansible/identity-network.yml').exists())
            self.assertFalse((snap_dir / 'tools/ansible/local-network-46.yml').exists())
            self.assertEqual(api.calls[-1][2], 'PUT')

    def test_legacy_lock_contention_blocks_snapshot_publish(self):
        api = API('succeeded')
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            db = root / 'semaphore.sqlite'
            make_idle_db(db)
            legacy_dir = root / 'legacy'
            legacy_dir.mkdir(mode=0o700)
            with (legacy_dir / '.platform-update.lock').open('a') as held:
                fcntl.flock(held, fcntl.LOCK_EX | fcntl.LOCK_NB)
                with patch.object(refresh_snapshot.os, 'geteuid', return_value=0), \
                        patch.object(refresh_snapshot, 'require_platform_node'):
                    with self.assertRaises(BlockingIOError):
                        refresh_snapshot.publish(
                            Path('/unused/source'), 1, 2, api,
                            snapshot_root=root, db_path=db,
                            admin_dir=root / 'admin', legacy_lock_dir=legacy_dir,
                        )


if __name__ == '__main__':
    unittest.main()
