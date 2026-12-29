#!/usr/bin/env python3
"""Finish the reviewed 2026-11-10 platform update after its native task exits."""
import argparse
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import re
import stat
import subprocess
import time
import types
import uuid

HASH_RE = re.compile(r'[a-f0-9]{64}\Z')
DEFAULT_ADMIN_DIR = Path('/var/lib/semaphore-admin')


def _require_root_owned_stat(info, path, expect_dir=False):
    if info.st_uid != 0 or (info.st_mode & 0o022) != 0:
        raise RuntimeError('controlled root path must be root-owned and not group/world writable: ' + str(path))
    if expect_dir:
        if not stat.S_ISDIR(info.st_mode):
            raise RuntimeError('expected root-owned directory: ' + str(path))
    else:
        if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1:
            raise RuntimeError('expected regular non-linked root-owned file: ' + str(path))


def open_root_directory(path, create_leaf=False, leaf_mode=0o700):
    path = Path(path)
    if not path.is_absolute() or '..' in path.parts:
        raise ValueError('fixed absolute path required: ' + str(path))
    parts = path.parts[1:]
    fd = os.open('/', os.O_RDONLY | os.O_DIRECTORY)
    try:
        _require_root_owned_stat(os.fstat(fd), Path('/'), expect_dir=True)
        for index, part in enumerate(parts):
            is_leaf = index == len(parts) - 1
            created_now = False
            try:
                next_fd = os.open(part, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=fd)
            except FileNotFoundError:
                if not (create_leaf and is_leaf):
                    raise
                os.mkdir(part, leaf_mode, dir_fd=fd)
                os.fsync(fd)
                next_fd = os.open(part, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=fd)
                created_now = True
            os.close(fd)
            fd = next_fd
            if created_now:
                os.fchmod(fd, leaf_mode)
            _require_root_owned_stat(os.fstat(fd), Path('/', *parts[:index + 1]), expect_dir=True)
        if create_leaf and (os.fstat(fd).st_mode & 0o077) != 0:
            raise RuntimeError('admin directory must not be group/world accessible: ' + str(path))
        return fd
    except BaseException:
        os.close(fd)
        raise


def load_verified_install_platform(script_path, expected_sha256):
    if not HASH_RE.fullmatch(expected_sha256):
        raise ValueError('explicit 64-hex SHA-256 required for --install-platform-sha256')
    script_path = Path(script_path)
    if not script_path.is_absolute() or '..' in script_path.parts or not script_path.name:
        raise ValueError('explicit absolute root-owned --install-platform path required')
    parent_fd = open_root_directory(script_path.parent)
    try:
        fd = os.open(script_path.name, os.O_RDONLY | os.O_NOFOLLOW, dir_fd=parent_fd)
        try:
            _require_root_owned_stat(os.fstat(fd), script_path, expect_dir=False)
            with os.fdopen(fd, 'rb', closefd=False) as stream:
                source = stream.read(2 * 1024 * 1024 + 1)
            if len(source) > 2 * 1024 * 1024:
                raise RuntimeError('install_platform script exceeds size bound')
        finally:
            os.close(fd)
    finally:
        os.close(parent_fd)
    if hashlib.sha256(source).hexdigest() != expected_sha256:
        raise RuntimeError('install_platform script SHA-256 mismatch')
    module = types.ModuleType('reviewed_platform_install')
    module.__file__ = str(script_path)
    exec(compile(source, str(script_path), 'exec'), module.__dict__)
    return module


def write_exclusive_file(dir_fd, name, raw, mode=0o600):
    fd = os.open(name, os.O_CREAT | os.O_EXCL | os.O_WRONLY | os.O_NOFOLLOW, mode, dir_fd=dir_fd)
    try:
        os.fchmod(fd, mode)
        with os.fdopen(fd, 'wb', closefd=False) as stream:
            stream.write(raw)
            stream.flush()
            os.fsync(fd)
    finally:
        os.close(fd)
    os.fsync(dir_fd)


def main():
    if os.geteuid() != 0:
        raise RuntimeError('root privileges required')
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--install-platform', type=Path, required=True,
                        help='root-owned path to install_platform.py with root-only ancestors')
    parser.add_argument('--install-platform-sha256', required=True,
                        help='expected SHA-256 of --install-platform')
    parser.add_argument('--admin-dir', type=Path, default=DEFAULT_ADMIN_DIR,
                        help='root-only 0700 directory for secret backups and receipts')
    parser.add_argument('--host', help='optional explicit local IPv4/IPv6 guard')
    parser.add_argument('--same-origin', action='store_true')
    parser.add_argument('--binary', type=Path)
    parser.add_argument('--binary-sha256', default='a67dfe834beb86164adbb505cee967552c15018bb64c930ef8127ca7632021db')
    parser.add_argument('--source', type=Path)
    parser.add_argument('--source-record', type=Path)
    args = parser.parse_args()

    local_ips = subprocess.check_output(['hostname', '-I'], text=True).split()
    if args.host is not None:
        host = str(ipaddress.ip_address(args.host))
        if host not in local_ips:
            raise RuntimeError('must run on the explicitly named local host')

    module = load_verified_install_platform(args.install_platform, args.install_platform_sha256)
    admin_fd = open_root_directory(args.admin_dir, create_leaf=True, leaf_mode=0o700)
    try:
        # Do not stop Semaphore while this initiating task or another task runs.
        deadline = time.monotonic() + 180
        while True:
            try:
                module.idle(Path('/var/lib/semaphore/semaphore.sqlite'))
                break
            except RuntimeError:
                if time.monotonic() >= deadline:
                    raise
                time.sleep(2)

        if args.same_origin:
            etc_fd = open_root_directory(Path('/etc/semaphore'))
            try:
                cfg_fd = os.open('config.json', os.O_RDONLY | os.O_NOFOLLOW, dir_fd=etc_fd)
                try:
                    orig_stat = os.fstat(cfg_fd)
                    if not stat.S_ISREG(orig_stat.st_mode) or orig_stat.st_nlink != 1:
                        raise RuntimeError('/etc/semaphore/config.json must be a regular non-linked file')
                    with os.fdopen(cfg_fd, 'rb', closefd=False) as stream:
                        raw_config = stream.read(1024 * 1024 + 1)
                    if len(raw_config) > 1024 * 1024:
                        raise RuntimeError('/etc/semaphore/config.json exceeds size bound')
                finally:
                    os.close(cfg_fd)

                settings = json.loads(raw_config.decode('utf-8'))
                if settings.get('web_host') not in {'http://' + ip + ':3000' for ip in local_ips} or settings.get('oidc_providers'):
                    raise RuntimeError('unexpected public URL or external identity provider; inspect first')

                backup_name = 'platform-origin-config.json.backup'
                try:
                    os.lstat(backup_name, dir_fd=admin_fd)
                except FileNotFoundError:
                    pass
                else:
                    raise RuntimeError('origin change already started; reconcile original result')
                write_exclusive_file(admin_fd, backup_name, raw_config, mode=0o600)

                settings['web_host'] = ''
                stage_name = 'config.json.origin-new.' + uuid.uuid4().hex
                stage_created = False
                try:
                    fd = os.open(stage_name, os.O_CREAT | os.O_EXCL | os.O_WRONLY | os.O_NOFOLLOW, 0o600, dir_fd=etc_fd)
                    stage_created = True
                    try:
                        with os.fdopen(fd, 'wb', closefd=False) as f:
                            f.write((json.dumps(settings, indent=2) + '\n').encode('utf-8'))
                            f.flush()
                            os.fchmod(fd, stat.S_IMODE(orig_stat.st_mode))
                            os.fchown(fd, orig_stat.st_uid, orig_stat.st_gid)
                            os.fsync(fd)
                    finally:
                        os.close(fd)
                    os.replace(stage_name, 'config.json', src_dir_fd=etc_fd, dst_dir_fd=etc_fd)
                    stage_created = False
                    os.fsync(etc_fd)
                finally:
                    if stage_created:
                        try:
                            os.unlink(stage_name, dir_fd=etc_fd)
                        except FileNotFoundError:
                            pass
            finally:
                os.close(etc_fd)
            subprocess.run(['systemctl', 'restart', 'semaphore.service'], check=True, timeout=60)
            print('native same-origin URLs enabled; no business service changed')
            return

        if not HASH_RE.fullmatch(args.binary_sha256):
            raise ValueError('explicit 64-hex --binary-sha256 required')
        if args.binary is None or args.source is None or args.source_record is None:
            raise ValueError('--binary, --source, and --source-record are required when --same-origin is not set')
        for candidate, is_dir in ((args.binary, False), (args.source, True), (args.source_record, False)):
            if not candidate.is_absolute() or '..' in candidate.parts or candidate.is_symlink():
                raise ValueError('explicit absolute non-symlink path required: ' + str(candidate))
            if is_dir and not candidate.is_dir():
                raise ValueError('directory required: ' + str(candidate))
            if not is_dir and not candidate.is_file():
                raise ValueError('regular file required: ' + str(candidate))

        result_name = 'platform-installed.json'
        try:
            os.lstat(result_name, dir_fd=admin_fd)
        except FileNotFoundError:
            pass
        else:
            raise RuntimeError('installation receipt exists; inspect the original result')
        module.install(args.binary, args.binary_sha256, args.source, args.source_record)
        write_exclusive_file(admin_fd, result_name,
                             json.dumps({'sha256': args.binary_sha256, 'state': 'installed'}).encode('utf-8'),
                             mode=0o600)
    finally:
        os.close(admin_fd)


if __name__ == '__main__':
    main()
