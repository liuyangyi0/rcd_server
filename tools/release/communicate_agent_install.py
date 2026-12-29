#!/usr/bin/env python3
"""One-time, fixed 46 communication ownership migration, invoked by Ansible.

Prepare stops only the disabled-serial legacy communication service. Activate
adopts its existing paths after the native package upgrade. No collector,
primary Agent, business configuration or security policy is changed.
"""
import argparse
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import pwd
import shutil
import socket
import subprocess
import time
import types
import urllib.request

from deployment import durable_json, require_no_unfinished_release, target_lock
from release import atomic_copy
from release_probe import COMMUNICATION_AGENT_GUARD, communication_migration, validate_communication_profile

ROOT = Path('/var/lib/rcd/communicate/sync46')
ENTRY = Path('/opt/rcd/bin/rcd_communicate')
AGENT = ENTRY.with_name('RcdCommunicateAgent')
PROFILE = Path('/etc/rcd/release-platform/communicate.json')
INSTANCE = 'communicate-agent-46'
UNIT = 'rcd-communicate-agent.service'
OLD = 'rcd-communicate.service'


def digest(path):
    h = hashlib.sha256()
    with Path(path).open('rb') as stream:
        for block in iter(lambda: stream.read(1024 * 1024), b''):
            h.update(block)
    return h.hexdigest()


def disabled_config(path):
    import tomllib  # Controller supplies its pinned Python with tomllib.
    value = tomllib.loads(path.read_text())
    if value['instance_id'] != 'communicate-46':
        raise RuntimeError('unexpected communication instance')
    opc = value['opc']
    if (opc['bind_ip'] != '0.0.0.0' or not opc.get('advertised_host')
            or opc['port'] != 4842 or opc.get('allow_anonymous_none') is not True):
        raise RuntimeError('fixed communication OPC maintenance binding differs')
    if not value.get('ports') or any(p.get('enabled', True)
            or p.get('synchronization', {}).get('transmit_enabled', True)
            or any(t.get('enabled', True) for t in p.get('tasks', [])) for p in value['ports']):
        raise RuntimeError('port, receive tasks and transmission must all be disabled')
    return value


def systemctl(*args):
    account = pwd.getpwnam('lenovo')
    command = ['runuser', '-u', 'lenovo', '--', 'env',
               'XDG_RUNTIME_DIR=/run/user/' + str(account.pw_uid),
               'DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/' + str(account.pw_uid) + '/bus',
               'systemctl', '--user', *args]
    return subprocess.run(command, check=True, text=True, stdout=subprocess.PIPE,
                          stderr=subprocess.PIPE, timeout=45).stdout


def show(unit):
    return dict(line.split('=', 1) for line in systemctl('show', unit,
        '--property=LoadState,ActiveState,SubState,MainPID,Job').splitlines() if '=' in line)


def stopped(unit):
    v = show(unit)
    return (v.get('LoadState') == 'loaded' and v.get('MainPID') == '0'
            and v.get('ActiveState') in ('inactive', 'failed') and v.get('Job') in ('', '0'))


def unit_text(managers):
    addresses = [str(ipaddress.IPv4Address(value)) for value in managers.split(',')]
    if len(addresses) != 3 or len(set(addresses)) != 3:
        raise ValueError('three distinct manager addresses required')
    return '''[Unit]
Description=RCD dedicated communication Agent (not the serial acquisition Agent)
After=network-online.target

[Service]
Type=simple
WorkingDirectory=/var/lib/rcd/communicate/sync46
ExecStart=/opt/rcd/bin/RcdCommunicateAgent agent run --instance-id communicate-agent-46 --executable /opt/rcd/bin/rcd_communicate --work-dir /var/lib/rcd/communicate/sync46 --data-dir /var/lib/rcd/communicate/sync46/agent --http-listen 0.0.0.0:8092 --communicate-config-file /var/lib/rcd/communicate/sync46/config/config.toml --lower-state-dir /var/lib/rcd/communicate/sync46/state --lower-pki-dir /var/lib/rcd/communicate/sync46/pki --lower-log-dir /var/log/rcd/communicate/sync46 --host-release-dir /opt/rcd/bin --maintenance-endpoint opc.tcp://127.0.0.1:4842 --gateway-instance-id communicate-46 --ready-address 127.0.0.1:4842 --remote-managers ''' + ','.join(addresses) + ''' --restart-policy on-failure
Restart=on-failure
RestartSec=5
TimeoutStopSec=40
SendSIGKILL=no
UMask=0027
NoNewPrivileges=true

[Install]
WantedBy=default.target
'''


def open_directory(path):
    path = Path(path)
    if not path.is_absolute() or '..' in path.parts:
        raise ValueError('fixed absolute directory required: ' + str(path))
    descriptor = os.open('/', os.O_RDONLY | os.O_DIRECTORY)
    try:
        for part in path.parts[1:]:
            next_fd = os.open(part, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=descriptor)
            os.close(descriptor)
            descriptor = next_fd
        return descriptor
    except BaseException:
        os.close(descriptor)
        raise


def make_owned_dir(path, mode, owner=None):
    path = Path(path)
    if not path.is_absolute() or '..' in path.parts or not path.name:
        raise ValueError('fixed absolute directory required: ' + str(path))
    parent_fd = open_directory(path.parent)
    try:
        os.mkdir(path.name, mode, dir_fd=parent_fd)
        os.fsync(parent_fd)
        fd = os.open(path.name, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=parent_fd)
        try:
            os.fchmod(fd, mode)
            if owner is not None:
                os.fchown(fd, owner.pw_uid, owner.pw_gid)
            os.fsync(fd)
        finally:
            os.close(fd)
        os.fsync(parent_fd)
    finally:
        os.close(parent_fd)


def new_file(path, content, owner=None):
    path = Path(path)
    if not path.is_absolute() or '..' in path.parts or not path.name:
        raise ValueError('fixed absolute file path required: ' + str(path))
    parent_fd = open_directory(path.parent)
    try:
        fd = os.open(path.name, os.O_CREAT | os.O_EXCL | os.O_WRONLY | os.O_NOFOLLOW, 0o600, dir_fd=parent_fd)
        try:
            os.fchmod(fd, 0o600)
            if owner is not None:
                os.fchown(fd, owner.pw_uid, owner.pw_gid)
            with os.fdopen(fd, 'wb', closefd=False) as stream:
                stream.write(content.encode('utf-8'))
                stream.flush()
                os.fsync(fd)
        finally:
            os.close(fd)
        os.fsync(parent_fd)
    finally:
        os.close(parent_fd)


def running_image_digest(pid, expected_entry):
    if type(pid) is not int or pid <= 1:
        raise RuntimeError('communication Agent reported invalid child pid')
    exe = Path('/proc') / str(pid) / 'exe'
    if exe.resolve() != Path(expected_entry).resolve():
        raise RuntimeError('running communication image does not match fixed entry')
    return digest(exe)


def migrate(phase, binary, expected, operation, host, managers):
    host = str(ipaddress.IPv4Address(host))
    service = unit_text(managers)
    if os.geteuid() != 0 or host not in managers.split(',') or host not in subprocess.check_output(['hostname', '-I'], text=True).split():
        raise RuntimeError('run as root only on the explicitly authorized 46 host')
    if not operation or len(operation) > 96 or any(c not in 'abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_.-' for c in operation):
        raise ValueError('bounded operation ID required')
    if binary.is_symlink() or not binary.is_file() or digest(binary) != expected:
        raise RuntimeError('verified Agent binary required')
    cfg = ROOT / 'config/config.toml'
    disabled_config(cfg)
    lock = types.SimpleNamespace(entry=ENTRY, runtime=ROOT, p={'component': 'communicate'})
    account = pwd.getpwnam('lenovo')
    units = Path(account.pw_dir) / '.config/systemd/user'
    unit = units / UNIT
    migration = ROOT / 'agent-migration.json'
    with target_lock(lock):
        require_no_unfinished_release(lock)
        if phase == 'prepare':
            if any(p.exists() or p.is_symlink() for p in (migration, unit, AGENT, ROOT / 'agent')):
                raise RuntimeError('existing migration/Agent; inspect original receipt, never re-adopt')
            if show(OLD).get('LoadState') != 'loaded':
                raise RuntimeError('legacy communication service binding missing')
            with socket.socket() as probe:
                probe.bind(('0.0.0.0', 8092))
            backup = ROOT / ('agent-migration-backup-' + operation)
            make_owned_dir(backup, 0o700)
            for name, file in [('legacy.service', units / OLD), ('config.toml', cfg)]:
                shutil.copy2(file, backup / name)
            if PROFILE.exists():
                shutil.copy2(PROFILE, backup / 'communicate.json')
            durable_json(migration, {'operation_id': operation, 'phase': 'prepare_intent',
                                    'config_sha256': digest(cfg), 'agent_sha256': expected, 'backup': str(backup)})
            dropin = units / (OLD + '.d')
            if dropin.exists() or dropin.is_symlink():
                raise RuntimeError('legacy unit has unexpected overrides; inspect before migration')
            make_owned_dir(dropin, 0o700, account)
            new_file(dropin / 'communication-agent.conf',
                     '[Unit]\nConditionPathExists=!/var/lib/rcd/communicate/sync46/agent-managed\n[Service]\nSendSIGKILL=no\n', account)
            systemctl('daemon-reload')
            systemctl('stop', '--no-block', OLD)
            end = time.monotonic() + 35
            while not stopped(OLD):
                if time.monotonic() >= end:
                    raise RuntimeError('legacy process did not exit normally; no kill or adoption')
                time.sleep(.25)
            systemctl('disable', OLD)
            new_file(ROOT / 'agent-managed', operation + '\n', account)
            if not PROFILE.exists():
                # First registration, using fixed host paths rather than browser input.
                durable_json(PROFILE, {'host': host, 'component': 'communicate',
                    'source_dir': '/var/lib/rcd-build/source',
                    'release_dir': '/var/lib/rcd-release-platform/artifacts/communicate',
                    'executable': str(ENTRY), 'runtime_dir': str(ROOT), 'opc_port': 4842,
                    'control': {'kind': 'systemd-user', 'run_as': 'lenovo', 'unit': OLD},
                    'config_files': [], 'config_dirs': [str(ROOT / 'config'), str(ROOT / 'pki')], 'databases': []})
            record = json.loads(migration.read_text())
            record['phase'] = 'prepared'
            durable_json(migration, record)
            return record
        record = communication_migration()
        if record is None or record.get('operation_id') != operation or record.get('phase') != 'prepared' or record.get('agent_sha256') != expected:
            raise RuntimeError('migration identity/phase mismatch; inspect, never replay')
        if digest(cfg) != record['config_sha256'] or not stopped(OLD):
            raise RuntimeError('configuration or legacy stopped evidence changed')
        if any(p.exists() or p.is_symlink() for p in (unit, AGENT, ROOT / 'agent')):
            raise RuntimeError('activation effects already present; inspect original operation')
        profile = json.loads(PROFILE.read_text())
        validate_communication_profile(profile)
        # The durable intent blocks every publisher before any activation
        # effect. A failed guard write must never leave a startable new Agent.
        record['phase'] = 'activate_intent'
        durable_json(migration, record)
        profile['communicate_agent'] = dict(COMMUNICATION_AGENT_GUARD)
        durable_json(PROFILE, profile)
        atomic_copy(binary, AGENT, executable=True)
        new_file(unit, service, account)
        make_owned_dir(ROOT / 'agent', 0o750, account)
    # Never hold the publisher lock while the new Agent opens the same host lock.
    systemctl('daemon-reload')
    systemctl('enable', '--now', UNIT)
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    end = time.monotonic() + 70
    while True:
        try:
            request = urllib.request.Request('http://127.0.0.1:8092/api/v1/process',
                                             headers={'X-RCD-Instance-ID': INSTANCE})
            with opener.open(request, timeout=3) as response:
                state = json.loads(response.read(1048576))
            if state.get('instance_id') == INSTANCE and state.get('state') == 'running' and state.get('executable') == str(ENTRY) and state.get('pid'):
                break
        except OSError:
            pass
        if time.monotonic() >= end:
            raise RuntimeError('communication Agent readiness unknown; retain migration evidence')
        time.sleep(.5)
    with target_lock(lock):
        if digest(cfg) != record['config_sha256'] or not stopped(OLD):
            raise RuntimeError('migration invariant changed')
        profile = json.loads(PROFILE.read_text())
        validate_communication_profile(profile)
        if profile.get('communicate_agent') != COMMUNICATION_AGENT_GUARD:
            raise RuntimeError('communication Agent guard changed during activation')
        entry_sha = digest(ENTRY)
        running_sha = running_image_digest(state['pid'], ENTRY)
        if running_sha != entry_sha:
            raise RuntimeError('running communication image digest differs from disk entry')
        record.update(phase='completed', pid=state['pid'], binary_sha256=running_sha)
        durable_json(migration, record)
    return record


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('phase', choices=['prepare', 'activate'])
    parser.add_argument('--host', required=True)
    parser.add_argument('--managers', required=True)
    parser.add_argument('--agent-binary', type=Path, required=True)
    parser.add_argument('--agent-sha256', required=True)
    parser.add_argument('--operation-id', required=True)
    args = parser.parse_args()
    print(json.dumps(migrate(args.phase, args.agent_binary, args.agent_sha256, args.operation_id, args.host, args.managers)))
