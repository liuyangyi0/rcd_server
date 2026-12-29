#!/usr/bin/env python3
"""Explicit 46-only platform update. No RCD unit or device command is executed.

An idle queue and a consistent database/config/binary/package backup are required.
Automatic rollback is confined to this initial installation window, before the
platform is handed back to users; it restores the matching platform DB as well.
"""
import argparse
from contextlib import closing, contextmanager
import fcntl
import hashlib
import json
import os
from pathlib import Path
import pwd
import shutil
import sqlite3
import stat
import subprocess
import sys
import tarfile
import tempfile
import time
import urllib.request
import uuid

ADMIN_DIR = Path('/var/lib/semaphore-admin')
LEGACY_LOCK_DIR = Path('/var/lib/semaphore')
LEGACY_DEPLOYED_DIRS = frozenset({
    Path('/opt/semaphore'),
    Path('/opt/semaphore/playbooks'),
    Path('/opt/semaphore/rcd-platform'),
})

# Explicit production snapshot allowlist. Historical one-off migration playbooks
# (identity-network.yml, communication-agent.yml, local-network-46.yml,
# identity-platform.yml, identity-platform-origin.yml,
# local-network-platform-restart.yml) and one-off installer scripts are excluded.
PRODUCTION_SNAPSHOT_FILES = (
    'tools/ansible/control-platform.yml',
    'tools/ansible/deploy.yml',
    'tools/ansible/host-setup-platform.yml',
    'tools/ansible/inspect-platform.yml',
    'tools/ansible/inspect.yml',
    'tools/ansible/recover.yml',
    'tools/ansible/release-platform.yml',
    'tools/ansible/requirements.lock',
    'tools/ansible/rollback.yml',
    'tools/ansible/semaphore-release.yml',
    'tools/ansible/stage.yml',
    'tools/ansible/verify.yml',
    'tools/ansible/filter_plugins/semaphore_release.py',
    'tools/ansible/roles/release/tasks/main.yml',
    'tools/release/application_profile.py',
    'tools/release/component_deployment.py',
    'tools/release/deployment.py',
    'tools/release/host_metrics.py',
    'tools/release/host_setup.py',
    'tools/release/inspect_runtime.py',
    'tools/release/orchestration.py',
    'tools/release/platform_release.py',
    'tools/release/rcd_package.py',
    'tools/release/recovery.py',
    'tools/release/release.py',
    'tools/release/release_probe.py',
    'tools/release/resume.py',
    'tools/release/rollback_deployment.py',
    'tools/release/service_control.py',
)


def digest(path):
    h = hashlib.sha256()
    with Path(path).open('rb') as stream:
        for chunk in iter(lambda: stream.read(1 << 20), b''): h.update(chunk)
    return h.hexdigest()


def open_directory_nofollow(path):
    path = Path(path)
    if not path.is_absolute() or '..' in path.parts:
        raise ValueError('fixed absolute directory required: ' + str(path))
    fd = os.open('/', os.O_RDONLY | os.O_DIRECTORY)
    try:
        for part in path.parts[1:]:
            next_fd = os.open(part, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=fd)
            os.close(fd)
            fd = next_fd
        return fd
    except BaseException:
        os.close(fd)
        raise


def _service_account_uid(name='semaphore'):
    try:
        return pwd.getpwnam(name).pw_uid
    except KeyError:
        return None


def _require_root_directory(fd, path, mode=0o755, legacy_paths=()):
    info = os.fstat(fd)
    if not stat.S_ISDIR(info.st_mode):
        raise RuntimeError('root-only non-group/world-writable directory required: ' + str(path))
    if (info.st_mode & 0o002) != 0:
        raise RuntimeError('world-writable directory refused: ' + str(path))
    if info.st_uid == 0 and (info.st_mode & 0o022) == 0:
        return
    if path in legacy_paths:
        allowed_uids = {0}
        service_uid = _service_account_uid('semaphore')
        if service_uid is not None:
            allowed_uids.add(service_uid)
        if info.st_uid in allowed_uids:
            print(
                f'warning: existing deployed directory {path} has legacy uid={info.st_uid} '
                f'mode={oct(stat.S_IMODE(info.st_mode))}; repairing ownership/permissions',
                file=sys.stderr,
            )
            if os.geteuid() == 0:
                if info.st_uid != 0:
                    os.fchown(fd, 0, 0)
                os.fchmod(fd, mode)
                os.fsync(fd)
                repaired = os.fstat(fd)
                if repaired.st_uid != 0 or (repaired.st_mode & 0o022) != 0:
                    raise RuntimeError('failed to repair legacy directory ownership/mode: ' + str(path))
            return
    raise RuntimeError('root-only non-group/world-writable directory required: ' + str(path))


def open_root_directory(path, create_missing=False, leaf_mode=0o700, private_leaf=False, legacy_paths=LEGACY_DEPLOYED_DIRS):
    path = Path(path)
    if not path.is_absolute() or '..' in path.parts:
        raise ValueError('fixed absolute directory required: ' + str(path))
    parts = path.parts[1:]
    fd = os.open('/', os.O_RDONLY | os.O_DIRECTORY)
    try:
        _require_root_directory(fd, Path('/'), mode=0o755, legacy_paths=legacy_paths)
        for idx, part in enumerate(parts):
            is_leaf = idx == len(parts) - 1
            mode = leaf_mode if is_leaf else 0o755
            try:
                next_fd = os.open(part, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=fd)
            except FileNotFoundError:
                if not create_missing:
                    raise
                os.mkdir(part, mode, dir_fd=fd)
                os.fsync(fd)
                next_fd = os.open(part, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=fd)
                os.fchmod(next_fd, mode)
            os.close(fd)
            fd = next_fd
            _require_root_directory(fd, Path('/', *parts[:idx + 1]), mode=mode, legacy_paths=legacy_paths)
        if private_leaf and (os.fstat(fd).st_mode & 0o077) != 0:
            raise RuntimeError('private root directory must not be group/world accessible: ' + str(path))
        return fd
    except BaseException:
        os.close(fd)
        raise


def _open_and_lock_regular_file(dir_fd, name, label):
    # Open existing file first without O_CREAT to avoid fs.protected_regular
    # failures when coordinating with a legacy lock file in /var/lib/semaphore.
    flags = os.O_RDWR | os.O_NOFOLLOW | os.O_NONBLOCK
    for _ in range(2):
        try:
            fd = os.open(name, flags, dir_fd=dir_fd)
            break
        except FileNotFoundError:
            try:
                fd = os.open(name, os.O_CREAT | os.O_EXCL | flags, 0o600, dir_fd=dir_fd)
                break
            except FileExistsError:
                continue
    else:
        raise RuntimeError(label + ' disappeared during acquisition')
    try:
        info = os.fstat(fd)
        if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1:
            raise RuntimeError(label + ' must be a regular non-linked file')
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        return fd
    except BaseException:
        os.close(fd)
        raise


@contextmanager
def acquire_platform_update_lock(admin_dir=ADMIN_DIR, legacy_lock_dir=LEGACY_LOCK_DIR):
    admin_dir = Path(admin_dir)
    if admin_dir == ADMIN_DIR:
        admin_fd = open_root_directory(admin_dir, create_missing=True, leaf_mode=0o700, private_leaf=True)
    else:
        admin_dir.mkdir(parents=True, mode=0o700, exist_ok=True)
        admin_fd = open_directory_nofollow(admin_dir)
    descriptors = [admin_fd]
    try:
        lock_fd = _open_and_lock_regular_file(admin_fd, '.platform-update.lock', 'platform update lock')
        descriptors.append(lock_fd)
        if legacy_lock_dir is not None:
            legacy_path = Path(legacy_lock_dir)
            try:
                legacy_fd = open_directory_nofollow(legacy_path)
            except FileNotFoundError:
                legacy_fd = None
            if legacy_fd is not None:
                descriptors.append(legacy_fd)
                legacy_info = os.fstat(legacy_fd)
                if (legacy_info.st_mode & 0o002) != 0:
                    raise RuntimeError('legacy lock directory must not be world-writable: ' + str(legacy_path))
                legacy_lock_fd = _open_and_lock_regular_file(
                    legacy_fd, '.platform-update.lock', 'legacy platform update lock'
                )
                descriptors.append(legacy_lock_fd)
        yield
    finally:
        for fd in reversed(descriptors):
            os.close(fd)


def ensure_service_subdir_nofollow(parent_dir, name, mode, uid, gid):
    parent_fd = open_directory_nofollow(parent_dir)
    try:
        try:
            os.mkdir(name, mode, dir_fd=parent_fd)
            os.fsync(parent_fd)
        except FileExistsError:
            pass
        fd = os.open(name, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=parent_fd)
        try:
            info = os.fstat(fd)
            if not stat.S_ISDIR(info.st_mode):
                raise RuntimeError('target must be a real directory: ' + str(Path(parent_dir) / name))
            os.fchmod(fd, mode)
            os.fchown(fd, uid, gid)
            os.fsync(fd)
        finally:
            os.close(fd)
        os.fsync(parent_fd)
    finally:
        os.close(parent_fd)


def collect_snapshot_files(source):
    source = Path(source)
    files = {}
    for rel in PRODUCTION_SNAPSHOT_FILES:
        rel_path = Path(rel)
        current = source
        for part in rel_path.parts:
            current = current / part
            if current.is_symlink():
                raise RuntimeError('tool snapshot refuses links: ' + str(current))
        if not current.is_file():
            raise RuntimeError('missing required production snapshot file: ' + rel)
        files[rel] = digest(current)
    return files


def copy_snapshot_allowlist(source, destination_parent, destination_name):
    files = collect_snapshot_files(source)
    destination_parent = Path(destination_parent)
    destination = destination_parent / destination_name
    if destination.exists() or destination.is_symlink():
        raise RuntimeError('snapshot exists; inspect the original update, do not overwrite')
    stage = Path(tempfile.mkdtemp(prefix='.snapshot-staging-', dir=str(destination_parent)))
    try:
        os.chmod(stage, 0o755)
        for rel, expected in files.items():
            target = stage / rel
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(Path(source) / rel, target)
            target.chmod(0o644)
            if digest(target) != expected:
                raise RuntimeError('source changed while creating immutable snapshot: ' + rel)
        manifest_path = stage / 'manifest.json'
        manifest_fd = os.open(manifest_path, os.O_CREAT | os.O_EXCL | os.O_WRONLY | os.O_NOFOLLOW, 0o644)
        try:
            os.fchmod(manifest_fd, 0o644)
            with os.fdopen(manifest_fd, 'w', encoding='utf-8', closefd=False) as out:
                json.dump(files, out, indent=2)
                out.flush()
                os.fsync(manifest_fd)
        finally:
            os.close(manifest_fd)
        os.rename(stage, destination)
        parent_fd = open_directory_nofollow(destination_parent)
        try:
            os.fsync(parent_fd)
        finally:
            os.close(parent_fd)
    finally:
        if stage.exists():
            shutil.rmtree(stage)
    return destination, files


def atomic_copy(src, dst, mode):
    dst = Path(dst)
    if not dst.is_absolute() or '..' in dst.parts or not dst.name:
        raise ValueError('fixed absolute destination required: ' + str(dst))
    parent_fd = open_directory_nofollow(dst.parent)
    temp_name = '.' + dst.name + '.rcd-new.' + uuid.uuid4().hex
    created = False
    try:
        try:
            existing = os.lstat(dst.name, dir_fd=parent_fd)
        except FileNotFoundError:
            existing = None
        if existing is not None and (stat.S_ISLNK(existing.st_mode) or not stat.S_ISREG(existing.st_mode)):
            raise RuntimeError('refusing to replace symlink or non-regular file: ' + str(dst))
        fd = os.open(temp_name, os.O_CREAT | os.O_EXCL | os.O_WRONLY | os.O_NOFOLLOW, mode, dir_fd=parent_fd)
        created = True
        try:
            os.fchmod(fd, mode)
            with Path(src).open('rb') as inp, os.fdopen(fd, 'wb', closefd=False) as out:
                shutil.copyfileobj(inp, out, 1 << 20)
                out.flush()
                os.fsync(fd)
        finally:
            os.close(fd)
        os.replace(temp_name, dst.name, src_dir_fd=parent_fd, dst_dir_fd=parent_fd)
        created = False
        os.fsync(parent_fd)
    finally:
        if created:
            try:
                os.unlink(temp_name, dir_fd=parent_fd)
            except FileNotFoundError:
                pass
        os.close(parent_fd)


def atomic_write_bytes(dst, data, mode):
    dst = Path(dst)
    parent_fd = open_directory_nofollow(dst.parent)
    temp_name = '.' + dst.name + '.rcd-new.' + uuid.uuid4().hex
    created = False
    try:
        try:
            existing = os.lstat(dst.name, dir_fd=parent_fd)
        except FileNotFoundError:
            existing = None
        if existing is not None and (stat.S_ISLNK(existing.st_mode) or not stat.S_ISREG(existing.st_mode)):
            raise RuntimeError('refusing to replace symlink or non-regular file: ' + str(dst))
        fd = os.open(temp_name, os.O_CREAT | os.O_EXCL | os.O_WRONLY | os.O_NOFOLLOW, mode, dir_fd=parent_fd)
        created = True
        try:
            os.fchmod(fd, mode)
            with os.fdopen(fd, 'wb', closefd=False) as out:
                out.write(data)
                out.flush()
                os.fsync(fd)
        finally:
            os.close(fd)
        os.replace(temp_name, dst.name, src_dir_fd=parent_fd, dst_dir_fd=parent_fd)
        created = False
        os.fsync(parent_fd)
    finally:
        if created:
            try:
                os.unlink(temp_name, dir_fd=parent_fd)
            except FileNotFoundError:
                pass
        os.close(parent_fd)


def idle(db):
    with closing(sqlite3.connect(db.as_uri() + '?mode=ro', uri=True)) as conn:
        if conn.execute("select count(*) from task where status in ('waiting','starting','running','stopping')").fetchone()[0]:
            raise RuntimeError('native tasks are active; no platform restart performed')
        if conn.execute("select count(*) from sqlite_master where name='rcd_operation_lock'").fetchone()[0]:
            if conn.execute('select count(*) from rcd_operation_lock').fetchone()[0]:
                raise RuntimeError('unresolved release operation; inspect it before platform update')
        if conn.execute("select count(*) from sqlite_master where name='rcd_host_setup_active'").fetchone()[0]:
            if conn.execute('select count(*) from rcd_host_setup_active').fetchone()[0]:
                raise RuntimeError('unresolved host setup; inspect or safely cancel it before platform update')


def restore_database(db, backup, migrated, uid, gid):
    # Backup failure before first start must not discard the sole live copy.
    if not migrated:
        return
    db = Path(db)
    backup = Path(backup)
    saved = backup / 'semaphore.sqlite'
    if saved.is_symlink() or not saved.is_file():
        raise RuntimeError('matching platform database backup must be a regular file')
    with closing(sqlite3.connect(saved.as_uri() + '?mode=ro', uri=True)) as check:
        if check.execute('pragma quick_check').fetchall() != [('ok',)]:
            raise RuntimeError('matching platform database backup is invalid')
    db_dir_fd = open_directory_nofollow(db.parent)
    backup_dir_fd = open_directory_nofollow(backup)
    temp_name = '.' + db.name + '.restore-' + uuid.uuid4().hex
    temp_created = False
    try:
        for suffix in ('', '-wal', '-shm'):
            name = db.name + suffix
            try:
                info = os.lstat(name, dir_fd=db_dir_fd)
            except FileNotFoundError:
                continue
            if stat.S_ISLNK(info.st_mode) or not stat.S_ISREG(info.st_mode):
                raise RuntimeError('refusing to touch symlink or non-regular database file: ' + str(db.parent / name))
        # Stage the restored database first using O_NOFOLLOW + fchmod/fchown/fsync.
        dst_fd = os.open(temp_name, os.O_CREAT | os.O_EXCL | os.O_WRONLY | os.O_NOFOLLOW, 0o600, dir_fd=db_dir_fd)
        temp_created = True
        try:
            os.fchmod(dst_fd, 0o600)
            os.fchown(dst_fd, uid, gid)
            with saved.open('rb') as inp, os.fdopen(dst_fd, 'wb', closefd=False) as out:
                shutil.copyfileobj(inp, out, 1 << 20)
                out.flush()
                os.fsync(dst_fd)
        finally:
            os.close(dst_fd)
        # Preserve the failed database and its sidecars into the root backup dir via O_NOFOLLOW.
        for suffix in ('', '-wal', '-shm'):
            name = db.name + suffix
            try:
                src_fd = os.open(name, os.O_RDONLY | os.O_NOFOLLOW, dir_fd=db_dir_fd)
            except FileNotFoundError:
                continue
            try:
                info = os.fstat(src_fd)
                if not stat.S_ISREG(info.st_mode):
                    raise RuntimeError('non-regular database file encountered during backup: ' + name)
                ev_fd = os.open('failed-database' + suffix, os.O_CREAT | os.O_EXCL | os.O_WRONLY | os.O_NOFOLLOW, 0o600, dir_fd=backup_dir_fd)
                try:
                    os.fchmod(ev_fd, 0o600)
                    with os.fdopen(src_fd, 'rb', closefd=False) as inp, os.fdopen(ev_fd, 'wb', closefd=False) as out:
                        shutil.copyfileobj(inp, out, 1 << 20)
                        out.flush()
                        os.fsync(ev_fd)
                finally:
                    os.close(ev_fd)
            finally:
                os.close(src_fd)
            if suffix:
                os.unlink(name, dir_fd=db_dir_fd)
        os.fsync(backup_dir_fd)
        os.replace(temp_name, db.name, src_dir_fd=db_dir_fd, dst_dir_fd=db_dir_fd)
        temp_created = False
        os.fsync(db_dir_fd)
    finally:
        if temp_created:
            try:
                os.unlink(temp_name, dir_fd=db_dir_fd)
            except FileNotFoundError:
                pass
        os.close(backup_dir_fd)
        os.close(db_dir_fd)


def registered_platform_agent():
    path = Path('/etc/rcd/release-profiles/agent.json')
    for entry in (path.parent, path):
        info = entry.lstat()
        if info.st_uid != 0 or info.st_mode & 0o022 or entry.is_symlink():
            raise RuntimeError('untrusted platform registration')
    record = json.loads(path.read_text())
    return (record.get('component') == 'agent'
            and record.get('runtime_dir') == '/var/lib/rcd/agent/real-lower'
            and record.get('control', {}).get('unit') == 'rcd-process-agent@real-lower.service')


def local_ping():
    class NoRedirect(urllib.request.HTTPRedirectHandler):
        def redirect_request(self, *args):
            raise RuntimeError('refusing redirected platform ping')
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())
    with opener.open('http://127.0.0.1:3000/api/ping', timeout=3) as response:
        if response.read(5) != b'pong':
            raise RuntimeError('platform ping failed')


def require_platform_node(path=Path('/etc/rcd/local-bindings.json')):
    if os.geteuid() != 0 or path.is_symlink() or not path.is_file():
        raise RuntimeError('root on the registered platform host required')
    binding = json.loads(path.read_text())
    if (not registered_platform_agent() or binding.get('schema_version') != 1 or binding.get('platform_url') != 'http://127.0.0.1:3000'
            or binding.get('sources', {}).get('rcd-46') != 'opc.tcp://127.0.0.1:4841'
            or binding.get('agents', {}).get('real-lower') != 'http://127.0.0.1:8090'):
        raise RuntimeError('platform host identity differs')


def install(binary, expected, source, record):
    require_platform_node()
    binary, source, record = binary.resolve(strict=True), source.resolve(strict=True), record.resolve(strict=True)
    if digest(binary) != expected: raise RuntimeError('binary hash differs')
    upstream = json.loads(record.read_text())['upstream']
    if upstream['commit'] != 'f8cefe62da4d40e536323e3dd936eb2e04e82b1a': raise RuntimeError('unexpected upstream')
    config = Path('/etc/semaphore/config.json')
    settings = json.loads(config.read_text())
    db = Path(settings['sqlite']['host'])
    if db != Path('/var/lib/semaphore/semaphore.sqlite'): raise RuntimeError('review unexpected database binding')
    account = pwd.getpwnam('semaphore')
    current = Path('/opt/semaphore/bin/semaphore')
    drop = Path('/etc/systemd/system/semaphore.service.d/95-rcd-native.conf')
    with acquire_platform_update_lock():
        idle(db)
        backups_root = ADMIN_DIR / 'backups'
        os.close(open_root_directory(backups_root, create_missing=True, leaf_mode=0o700, private_leaf=True))
        backup = backups_root / ('native-platform-' + str(time.time_ns()))
        os.close(open_root_directory(backup, create_missing=True, leaf_mode=0o700, private_leaf=True))
        shutil.copy2(current, backup / 'semaphore')
        atomic_copy(config, backup / 'config.json', 0o600)
        if drop.exists() and not drop.is_symlink():
            shutil.copy2(drop, backup / 'drop-in.conf')
        snapshot_root = Path('/opt/semaphore/rcd-platform')
        os.close(open_root_directory(snapshot_root, create_missing=True, leaf_mode=0o755))
        snapshot, files = copy_snapshot_allowlist(source, snapshot_root, expected[:16] + '-' + backup.name)
        atomic_copy(record, snapshot / 'rcd-source-record.json', 0o644)
        subprocess.run(['systemctl', 'stop', 'semaphore.service'], check=True)
        migrated = False
        try:
            idle(db)
            if db.is_symlink() or not db.is_file():
                raise RuntimeError('platform database must be a regular non-symlink file')
            with closing(sqlite3.connect(db.as_uri() + '?mode=ro', uri=True)) as src, closing(sqlite3.connect(backup / 'semaphore.sqlite')) as dst:
                src.backup(dst)
                if dst.execute('pragma quick_check').fetchall() != [('ok',)]:
                    raise RuntimeError('backup integrity failed')
            with tarfile.open(backup / 'platform-files.tar.gz', 'w:gz') as tar:
                for path in ('/opt/semaphore/playbooks', '/etc/semaphore', '/var/lib/semaphore/rcd-packages'):
                    p = Path(path)
                    if p.exists() and not p.is_symlink():
                        tar.add(path, arcname=path.lstrip('/'))
            ensure_service_subdir_nofollow('/var/lib/semaphore', 'rcd-packages', 0o700, account.pw_uid, account.pw_gid)
            os.close(open_root_directory(drop.parent, create_missing=True, leaf_mode=0o755))
            atomic_write_bytes(drop, b'[Service]\nEnvironment=SEMAPHORE_RCD_PACKAGES_PATH=/var/lib/semaphore/rcd-packages\n', 0o644)
            atomic_copy(binary, current, 0o755)
            subprocess.run(['systemctl', 'daemon-reload'], check=True)
            migrated = True
            subprocess.run(['systemctl', 'start', 'semaphore.service'], check=True)
            for attempt in range(45):
                try:
                    local_ping()
                    with closing(sqlite3.connect(db.as_uri() + '?mode=ro', uri=True)) as check:
                        if check.execute("select count(*) from sqlite_master where name in ('rcd_package','rcd_device','rcd_operation')").fetchone()[0] != 3:
                            raise RuntimeError('RCD migrations not ready')
                    break
                except Exception:
                    if attempt == 44: raise
                    time.sleep(1)
            if digest(config) != digest(backup / 'config.json'):
                raise RuntimeError('configuration unexpectedly changed')
        except BaseException:
            subprocess.run(['systemctl', 'stop', 'semaphore.service'], check=True)
            # Retain the failed migrated DB and sidecars as evidence, never mix
            # them with the old schema. No live business database is touched.
            restore_database(db, backup, migrated, account.pw_uid, account.pw_gid)
            if digest(current) != digest(backup / 'semaphore'):
                atomic_copy(backup / 'semaphore', current, 0o755)
            if (backup / 'drop-in.conf').exists():
                atomic_copy(backup / 'drop-in.conf', drop, 0o644)
            elif drop.exists():
                drop.unlink()
            subprocess.run(['systemctl', 'daemon-reload'], check=True)
            subprocess.run(['systemctl', 'start', 'semaphore.service'], check=True)
            raise
        result = {'backup': str(backup), 'binary_sha256': expected, 'repository': str(snapshot),
                  'upstream': upstream, 'config_sha256': digest(config), 'business_services_changed': False}
        atomic_write_bytes(backup / 'result.json', json.dumps(result, indent=2).encode('utf-8'), 0o600)
        print(json.dumps(result))


if __name__ == '__main__':
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('--binary', type=Path, required=True)
    p.add_argument('--sha256', required=True)
    p.add_argument('--source', type=Path, required=True)
    p.add_argument('--source-record', type=Path, required=True)
    a = p.parse_args()
    install(a.binary, a.sha256, a.source, a.source_record)
