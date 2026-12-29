#!/usr/bin/env python3
"""Explicit fresh Semaphore install on the approved Linux controller, not an updater.

No OPC process control. Refuses existing platform paths. Run with root only after
checking the official pinned archive checksum. Secrets are generated on target.
"""
import argparse
import base64
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import pwd
import secrets
import shutil
import socket
import stat
import subprocess
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent / 'custom'))
from install_platform import PRODUCTION_SNAPSHOT_FILES, collect_snapshot_files, open_directory_nofollow


def run(*args, **kwargs):
    subprocess.run(args, check=True, **kwargs)


def write_exclusive_secret(path, content, mode, uid=0, gid=0):
    path = Path(path)
    parent_fd = open_directory_nofollow(path.parent)
    try:
        fd = os.open(path.name, os.O_CREAT | os.O_EXCL | os.O_WRONLY | os.O_NOFOLLOW, mode, dir_fd=parent_fd)
        try:
            os.fchmod(fd, mode)
            os.fchown(fd, uid, gid)
            with os.fdopen(fd, 'wb', closefd=False) as stream:
                stream.write(content.encode('utf-8'))
                stream.flush()
                os.fsync(fd)
        finally:
            os.close(fd)
        os.fsync(parent_fd)
    finally:
        os.close(parent_fd)


def create_admin_user_without_argv_password(config_path, password):
    # Prefer stdin password input so plaintext credentials stay out of /proc/<pid>/cmdline.
    probe = subprocess.run(
        ['runuser', '-u', 'semaphore', '--', '/opt/semaphore/bin/semaphore', 'user', 'add', '--help'],
        text=True, capture_output=True, check=False, timeout=15,
    )
    help_text = (probe.stdout or '') + '\n' + (probe.stderr or '')
    base_cmd = [
        'runuser', '-u', 'semaphore', '--', '/opt/semaphore/bin/semaphore', 'user', 'add',
        '--config', str(config_path), '--login', 'admin', '--name', 'RCD Administrator',
        '--email', 'admin@localhost', '--admin',
    ]
    if '--password-stdin' in help_text:
        run(*base_cmd, '--password-stdin', input=password + '\n', text=True)
        return
    if '--stdin' in help_text:
        run(*base_cmd, '--stdin', input=password + '\n', text=True)
        return
    print(
        'warning: installed semaphore binary does not support --password-stdin/--stdin '
        'for user add; falling back to --password (rotate initial admin password after install)',
        file=sys.stderr,
    )
    run(*base_cmd, '--password', password)


def copy_production_playbooks(source_root, destination_root):
    files = collect_snapshot_files(source_root)
    destination_root = Path(destination_root)
    for rel, expected in files.items():
        # Preserve /opt/semaphore/playbooks/tools/... layout.
        target = destination_root / rel
        target.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(Path(source_root) / rel, target)
        target.chmod(0o644)
        if hashlib.sha256(target.read_bytes()).hexdigest() != expected:
            raise RuntimeError('source changed while copying playbook snapshot: ' + rel)


def parse_trusted_hosts(raw):
    if not raw:
        return []
    hosts = []
    for item in raw.split(','):
        text = item.strip()
        if not text:
            continue
        hosts.append(str(ipaddress.ip_address(text)))
    return hosts


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--download-dir', type=Path, required=True)
    parser.add_argument('--ansible-tools', type=Path, required=True)
    parser.add_argument('--playbooks', type=Path, required=True)
    parser.add_argument('--host', required=True)
    parser.add_argument('--trusted-hosts', default='',
                        help='optional comma-separated peer host IPs to copy from --known-hosts-source')
    parser.add_argument('--known-hosts-source', type=Path, default=None,
                        help='explicit verified known_hosts source file (required when --trusted-hosts is set)')
    parser.add_argument('--finish-existing', action='store_true', help='finish this fresh install after pre-start failure; never upgrade an existing service')
    args = parser.parse_args()
    args.host = str(ipaddress.ip_address(args.host))
    trusted_hosts = parse_trusted_hosts(args.trusted_hosts)
    if trusted_hosts:
        if args.known_hosts_source is None:
            parser.error('--known-hosts-source is required when --trusted-hosts is specified')
        if (not args.known_hosts_source.is_absolute() or args.known_hosts_source.is_symlink()
                or not args.known_hosts_source.is_file()):
            raise RuntimeError('explicit regular non-symlink --known-hosts-source file required')
    if os.geteuid() != 0 or args.host not in subprocess.check_output(['hostname', '-I'], text=True).split():
        raise RuntimeError('root and explicit local host required')
    version = '2.19.12'
    archive = args.download_dir / ('semaphore_community_' + version + '_linux_amd64.tar.gz')
    digest = hashlib.sha256(archive.read_bytes()).hexdigest()
    checks = (args.download_dir / 'checksums.txt').read_text().splitlines()
    if not any(line.split() == [digest, archive.name] for line in checks):
        raise RuntimeError('official archive checksum mismatch')
    reported = subprocess.check_output([str(args.download_dir / 'semaphore'), 'version'], text=True)
    if version not in reported:
        raise RuntimeError('unexpected Semaphore version')
    if args.finish_existing:
        if Path('/opt/semaphore/install-record.json').exists() or Path('/etc/systemd/system/semaphore.service').exists():
            raise RuntimeError('already installed; finish-existing is not an updater')
        if hashlib.sha256(Path('/opt/semaphore/bin/semaphore').read_bytes()).digest() != hashlib.sha256((args.download_dir / 'semaphore').read_bytes()).digest():
            raise RuntimeError('partial install binary differs from verified download')
        os.chmod('/opt/semaphore/bin', 0o755)
        finish_install(args, version, digest, trusted_hosts)
        return
    for path in ('/opt/semaphore', '/etc/semaphore', '/var/lib/semaphore', '/var/cache/semaphore',
                 '/etc/systemd/system/semaphore.service'):
        p = Path(path)
        if p.exists() or p.is_symlink():
            raise RuntimeError('fresh install refuses existing path: ' + path)
    with socket.socket() as probe:
        probe.bind(('0.0.0.0', 3000))
    try:
        pwd.getpwnam('semaphore')
    except KeyError:
        run('useradd', '--system', '--home-dir', '/var/lib/semaphore', '--shell', '/usr/sbin/nologin', 'semaphore')
    else:
        raise RuntimeError('existing semaphore user needs manual review')
    account = pwd.getpwnam('semaphore')
    for path in ('/opt/semaphore/bin', '/etc/semaphore', '/var/lib/semaphore', '/var/cache/semaphore'):
        Path(path).mkdir(parents=True, mode=0o750)
    for path in ('/var/lib/semaphore', '/var/cache/semaphore'):
        fd = open_directory_nofollow(path)
        try:
            os.fchown(fd, account.pw_uid, account.pw_gid)
            os.fchmod(fd, 0o700)
        finally:
            os.close(fd)
    shutil.copy2(args.download_dir / 'semaphore', '/opt/semaphore/bin/semaphore')
    os.chmod('/opt/semaphore/bin', 0o755)
    os.chmod('/opt/semaphore/bin/semaphore', 0o755)
    python = args.ansible_tools / 'python/cpython-3.13.15-linux-x86_64-gnu'
    shutil.copytree(python, '/opt/semaphore/python', symlinks=True)
    # Create a fresh venv at its final path; don't copy absolute shebangs from the
    # earlier isolated test environment or depend on a user's private home.
    run(str(args.ansible_tools / 'uv'), 'venv', '/opt/semaphore/venv',
        '--python', '/opt/semaphore/python/bin/python3.13')
    shutil.copy2(args.playbooks / 'tools/ansible/requirements.lock', '/opt/semaphore/requirements.lock')
    run(str(args.ansible_tools / 'uv'), 'pip', 'sync', '--python', '/opt/semaphore/venv/bin/python',
        '--cache-dir', str(args.ansible_tools / 'cache'), '/opt/semaphore/requirements.lock')
    copy_production_playbooks(args.playbooks, Path('/opt/semaphore/playbooks'))
    config = {'dialect': 'sqlite', 'sqlite': {'host': '/var/lib/semaphore/semaphore.sqlite', 'name': 'semaphore'},
              'interface': '0.0.0.0', 'port': ':3000', 'web_host': 'http://' + args.host + ':3000',
              'tmp_path': '/var/cache/semaphore', 'max_parallel_tasks': 1,
              'cookie_hash': base64.b64encode(secrets.token_bytes(32)).decode(),
              'cookie_encryption': base64.b64encode(secrets.token_bytes(32)).decode(),
              'access_key_encryption': base64.b64encode(secrets.token_bytes(32)).decode(),
              'env_vars': {'ANSIBLE_HOST_KEY_CHECKING': 'True', 'ANSIBLE_SSH_HOST_KEY_CHECKING': 'True'}}
    etc_fd = open_directory_nofollow('/etc/semaphore')
    try:
        os.fchown(etc_fd, 0, account.pw_gid)
        os.fchmod(etc_fd, 0o750)
    finally:
        os.close(etc_fd)
    write_exclusive_secret('/etc/semaphore/config.json', json.dumps(config, indent=2) + '\n',
                           0o640, uid=0, gid=account.pw_gid)
    password = secrets.token_urlsafe(20)
    write_exclusive_secret('/etc/semaphore/initial-admin-password', password + '\n',
                           0o600, uid=0, gid=0)
    finish_install(args, version, digest, trusted_hosts)


def finish_install(args, version, digest, trusted_hosts=()):
    account = pwd.getpwnam('semaphore')
    target = Path('/etc/semaphore/config.json')
    if target.is_symlink() or not target.is_file():
        raise RuntimeError('/etc/semaphore/config.json must be a regular file')
    config = json.loads(target.read_text())
    # v2.19.12's SQLite driver opens sqlite.host (not sqlite.name).
    if not config['sqlite'].get('host') and config['sqlite'].get('name') == '/var/lib/semaphore/semaphore.sqlite':
        config['sqlite'] = {'host': '/var/lib/semaphore/semaphore.sqlite', 'name': 'semaphore'}
        etc_fd = open_directory_nofollow('/etc/semaphore')
        tmp_name = '.config.json.fix.' + secrets.token_hex(8)
        try:
            fd = os.open(tmp_name, os.O_CREAT | os.O_EXCL | os.O_WRONLY | os.O_NOFOLLOW, 0o640, dir_fd=etc_fd)
            try:
                os.fchmod(fd, 0o640)
                os.fchown(fd, 0, account.pw_gid)
                with os.fdopen(fd, 'wb', closefd=False) as stream:
                    stream.write((json.dumps(config, indent=2) + '\n').encode('utf-8'))
                    stream.flush()
                    os.fsync(fd)
            finally:
                os.close(fd)
            os.replace(tmp_name, 'config.json', src_dir_fd=etc_fd, dst_dir_fd=etc_fd)
            os.fsync(etc_fd)
        finally:
            os.close(etc_fd)
    shutil.copy2(args.playbooks / 'tools/ansible/requirements.lock', '/opt/semaphore/requirements.lock')
    run(str(args.ansible_tools / 'uv'), 'pip', 'sync', '--python', '/opt/semaphore/venv/bin/python',
        '--cache-dir', str(args.ansible_tools / 'cache'), '/opt/semaphore/requirements.lock')
    password_path = Path('/etc/semaphore/initial-admin-password')
    pinfo = password_path.lstat()
    if not stat.S_ISREG(pinfo.st_mode) or pinfo.st_uid != 0 or (pinfo.st_mode & 0o077) != 0:
        raise RuntimeError('/etc/semaphore/initial-admin-password must be a root-only 0600 regular file')
    password = password_path.read_text().strip()
    # Never print the administrator password or persist it in a unit/environment/argv.
    run('runuser', '-u', 'semaphore', '--', '/opt/semaphore/bin/semaphore', 'migrate',
        '--config', str(target))
    create_admin_user_without_argv_password(target, password)
    sem_fd = open_directory_nofollow('/var/lib/semaphore')
    try:
        try:
            os.mkdir('.ssh', 0o700, dir_fd=sem_fd)
            os.fsync(sem_fd)
        except FileExistsError:
            pass
        ssh_fd = os.open('.ssh', os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=sem_fd)
        try:
            os.fchown(ssh_fd, account.pw_uid, account.pw_gid)
            os.fchmod(ssh_fd, 0o700)
        finally:
            os.close(ssh_fd)
    finally:
        os.close(sem_fd)
    known_hosts = Path('/var/lib/semaphore/.ssh/known_hosts')
    # Public host keys are copied only from an explicitly supplied verified file,
    # never accepted blindly from ssh-keyscan or hardcoded user paths.
    keys = []
    for host in trusted_hosts:
        result = subprocess.run(['ssh-keygen', '-F', host, '-f', str(args.known_hosts_source)],
                                text=True, capture_output=True, check=True)
        keys.extend(line for line in result.stdout.splitlines() if not line.startswith('#'))
    keys.append(args.host + ' ' + Path('/etc/ssh/ssh_host_ed25519_key.pub').read_text().strip())
    write_exclusive_secret(known_hosts, '\n'.join(keys) + '\n', 0o600, uid=account.pw_uid, gid=account.pw_gid)
    unit = Path(__file__).with_name('semaphore.service')
    shutil.copy2(unit, '/etc/systemd/system/semaphore.service')
    Path('/etc/systemd/system/semaphore.service').chmod(0o644)
    record = {'version': version, 'archive_sha256': digest, 'host': args.host,
              'url': config['web_host'], 'database': config['sqlite']['host'],
              'service': 'semaphore.service', 'ansible_version': '2.19.13',
              'opc_services_changed': False}
    Path('/opt/semaphore/install-record.json').write_text(json.dumps(record, indent=2))
    run('systemctl', 'daemon-reload')
    run('systemctl', 'enable', '--now', 'semaphore.service')
    print(json.dumps(record))


if __name__ == '__main__':
    main()
