#!/usr/bin/env python3
"""Fixed 46 offline-local integration, run by the native Ansible task.

Preserve serial settings, source identities and durable maintenance fences.
An incomplete receipt blocks replay. No database or process state is rewritten.
"""
import argparse
from contextlib import closing
import json
import os
from pathlib import Path
import pwd
import re
import shutil
import sqlite3
import stat
import subprocess
import time
import types
import urllib.request
import uuid

from deployment import durable_json, require_no_unfinished_release, target_lock
from release import atomic_copy, sha

ROOT = Path('/var/lib/rcd/communicate/sync46')
AGENT = Path('/opt/rcd/bin/RcdCommunicateAgent')
INSTANCE = 'communicate-agent-46'
UNIT = 'rcd-communicate-agent.service'
OPERATION = 'offline-local-20261110-1'


def ctl(*args):
    account = pwd.getpwnam('lenovo')
    return subprocess.check_output(['runuser', '-u', 'lenovo', '--', 'env',
        'XDG_RUNTIME_DIR=/run/user/' + str(account.pw_uid),
        'DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/' + str(account.pw_uid) + '/bus',
        'systemctl', '--user', *args], text=True, timeout=45)


def rpc(path, payload=None):
    headers = {'X-RCD-Instance-ID': INSTANCE, 'Content-Type': 'application/json'}
    if payload:
        headers['If-Match'] = '"' + payload['expected_revision'] + '"'
    req = urllib.request.Request('http://127.0.0.1:8092/api/v1/' + path,
        data=None if payload is None else json.dumps(payload).encode(), headers=headers)
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    with opener.open(req, timeout=15) as response:
        return json.loads(response.read(1048576))


def lifecycle(action):
    status = rpc('process')
    request = {'request_id': OPERATION + '-' + action, 'instance_id': INSTANCE,
        'action': action, 'expected_revision': status['revision'], 'lifecycle': True,
        'manager_instance_id': 'semaphore-offline-local', 'actor': 'Semaphore authorized maintenance',
        'gateway_instance_id': 'communicate-46'}
    # Submit only once. Any uncertain result is reconciled by this exact ID.
    try:
        rpc('lifecycle/actions', request)
    except OSError:
        pass
    end = time.monotonic() + 120
    while time.monotonic() < end:
        result = rpc('lifecycle/operations/' + request['request_id'])
        if result['state'] == 'succeeded':
            return result
        if result['state'] in ('failed', 'unknown'):
            raise RuntimeError('lifecycle not successful: ' + json.dumps(result))
        time.sleep(.5)
    raise RuntimeError('lifecycle result unknown; inspect original operation, do not replay')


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


def ensure_owned_directory(path, mode, owner=None):
    path = Path(path)
    if not path.is_absolute() or '..' in path.parts:
        raise ValueError('fixed absolute directory required: ' + str(path))
    fd = os.open('/', os.O_RDONLY | os.O_DIRECTORY)
    try:
        for part in path.parts[1:]:
            created = False
            try:
                next_fd = os.open(part, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=fd)
            except FileNotFoundError:
                os.mkdir(part, mode, dir_fd=fd)
                os.fsync(fd)
                next_fd = os.open(part, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=fd)
                created = True
            os.close(fd)
            fd = next_fd
            if created:
                os.fchmod(fd, mode)
                if owner is not None:
                    os.fchown(fd, owner.pw_uid, owner.pw_gid)
        if owner is not None:
            info = os.fstat(fd)
            if not stat.S_ISDIR(info.st_mode):
                raise RuntimeError('target must be a real directory: ' + str(path))
            if (info.st_mode & 0o002) != 0:
                raise RuntimeError('refusing world-writable directory: ' + str(path))
            if info.st_uid == 0 and owner.pw_uid != 0:
                os.fchown(fd, owner.pw_uid, owner.pw_gid)
                os.fchmod(fd, mode)
                os.fsync(fd)
            elif info.st_uid != owner.pw_uid:
                raise RuntimeError('existing directory owner mismatch: ' + str(path))
    finally:
        os.close(fd)


def replace_text(path, text, owner=None, mode=None):
    path = Path(path)
    if not path.is_absolute() or '..' in path.parts or not path.name:
        raise ValueError('fixed absolute target path required: ' + str(path))
    dir_fd = open_directory_nofollow(path.parent)
    stage_name = '.' + path.name + '.offline-new.' + uuid.uuid4().hex
    stage_created = False
    try:
        legacy_stage = path.name + '.offline-new'
        try:
            os.lstat(legacy_stage, dir_fd=dir_fd)
        except FileNotFoundError:
            pass
        else:
            raise RuntimeError('unresolved staging file: ' + str(path.with_name(legacy_stage)))
        orig_stat = None
        try:
            orig_stat = os.lstat(path.name, dir_fd=dir_fd)
        except FileNotFoundError:
            orig_stat = None
        if orig_stat is not None and (stat.S_ISLNK(orig_stat.st_mode) or not stat.S_ISREG(orig_stat.st_mode)):
            raise RuntimeError('refusing to replace symlink or non-regular file: ' + str(path))
        fd = os.open(stage_name, os.O_CREAT | os.O_EXCL | os.O_WRONLY | os.O_NOFOLLOW, 0o600, dir_fd=dir_fd)
        stage_created = True
        try:
            target_mode = mode if mode is not None else (stat.S_IMODE(orig_stat.st_mode) if orig_stat is not None else 0o600)
            os.fchmod(fd, target_mode)
            if orig_stat is not None and owner is None:
                os.fchown(fd, orig_stat.st_uid, orig_stat.st_gid)
            elif owner is not None:
                os.fchown(fd, owner.pw_uid, owner.pw_gid)
            with os.fdopen(fd, 'wb', closefd=False) as stream:
                stream.write(text.encode('utf-8'))
                stream.flush()
                os.fsync(fd)
        finally:
            os.close(fd)
        os.replace(stage_name, path.name, src_dir_fd=dir_fd, dst_dir_fd=dir_fd)
        stage_created = False
        os.fsync(dir_fd)
    finally:
        if stage_created:
            try:
                os.unlink(stage_name, dir_fd=dir_fd)
            except FileNotFoundError:
                pass
        os.close(dir_fd)


def install(binary, expected, paused, host):
    import ipaddress
    host = str(ipaddress.IPv4Address(host))
    old_binding = r'^bind_ip\s*=\s*"' + re.escape(host) + r'"[ \t]*$'
    if not paused or os.geteuid() != 0 or host not in subprocess.check_output(['hostname', '-I'], text=True).split():
        raise RuntimeError('explicit paused-control authorization on 46 is required')
    if binary.is_symlink() or sha(binary) != expected:
        raise RuntimeError('candidate binary differs')
    account = pwd.getpwnam('lenovo')
    units = Path(account.pw_dir) / '.config/systemd/user'
    config = ROOT / 'config/config.toml'
    platform = Path('/etc/semaphore/config.json')
    old = config.read_text()
    # Restrict the edit to the OPC section; no serial/task/default values change.
    pattern = r'(?ms)(^\[opc\]\s*\n)(.*?)(?=^\[|\Z)'
    section = re.search(pattern, old)
    if section is None or not re.search(old_binding, section[2], re.M):
        raise RuntimeError('unexpected old communication listener; inspect before migration')
    newsection = re.sub(old_binding, 'bind_ip = "0.0.0.0"', section[2], count=1, flags=re.M)
    new = old[:section.start(2)] + newsection + old[section.end(2):]
    platform_settings = json.loads(platform.read_text())
    if platform_settings.get('interface') not in (host, '0.0.0.0'):
        raise RuntimeError('unexpected platform listener')
    platform_settings['interface'] = '0.0.0.0'
    receipt = ROOT / (OPERATION + '.json')
    if receipt.exists() or receipt.is_symlink():
        raise RuntimeError('existing operation receipt; inspect, do not replay')
    initial = rpc('process')
    if initial.get('state') not in ('running', 'stopped') or initial.get('pending_request_id'):
        raise RuntimeError('communication state is not settled')
    running = initial['state'] == 'running'
    durable_json(receipt, {'operation': OPERATION, 'phase': 'stop_intent', 'was_running': running})
    if running:
        lifecycle('stop')
    lock = types.SimpleNamespace(entry=AGENT, runtime=ROOT/'agent', p={'component':'agent'})
    with target_lock(lock):
        require_no_unfinished_release(lock)
        status = rpc('process')
        if status.get('state') != 'stopped' or status.get('desired_state') != 'stopped' or status.get('pid') or status.get('pending_request_id'):
            raise RuntimeError('Agent has not confirmed child exit')
        backup = ROOT / (OPERATION + '-backup'); backup.mkdir(mode=0o700)
        for name, source in [('config.toml', config), ('RcdCommunicateAgent', AGENT), ('process-state.json', ROOT/'agent/process-state.json'), ('semaphore-config.json', platform)]:
            shutil.copy2(source, backup/name)
        durable_json(receipt, {'operation': OPERATION, 'phase':'install_intent', 'was_running':running, 'backup':str(backup), 'agent_sha256':expected})
        ctl('stop', UNIT)
        if ctl('show', UNIT, '-p', 'MainPID', '--value').strip() != '0':
            raise RuntimeError('Agent process has not exited')
        atomic_copy(binary, AGENT, executable=True)
        replace_text(config, new)
        for unit, key in [(UNIT, 'RCD_AGENT_LOCAL_HOST_IP'), ('rcd-manager.service', 'RCD_MANAGER_LOCAL_HOST_IP')]:
            directory = units / (unit + '.d')
            ensure_owned_directory(directory, 0o750, account)
            drop = directory / '96-local-network.conf'
            if drop.exists() or drop.is_symlink():
                raise RuntimeError('existing local-network override; inspect before replacement')
            replace_text(drop, '[Service]\nEnvironment=' + key + '=' + host + '\n', account)
        replace_text(platform, json.dumps(platform_settings, indent=2) + '\n')
        ctl('daemon-reload'); ctl('start', UNIT)
    end = time.monotonic() + 30
    while True:
        try:
            status = rpc('process')
            if status.get('state') == 'stopped' and status.get('instance_id') == INSTANCE:
                break
        except OSError:
            pass
        if time.monotonic() > end:
            raise RuntimeError('new Agent readiness unknown; preserve receipt')
        time.sleep(.5)
    if running:
        lifecycle('start')
    status = rpc('process')
    durable_json(receipt, {'operation':OPERATION, 'phase':'completed', 'was_running':running,
        'agent_sha256':expected, 'child_state':status['state'], 'child_pid':status.get('pid'),
        'platform_restart_pending':True, 'manager_upgrade_pending':True})
    print(json.dumps({'phase':'completed','child_state':status['state'],'agent_sha256':expected}))


def finish_platform():
    # Invoked by a delayed native task so that its own task is recorded before
    # restarting Semaphore. Do not interrupt other queued/running work.
    if os.geteuid() != 0:
        raise RuntimeError('root required')
    record = json.loads((ROOT / (OPERATION + '.json')).read_text())
    if record['phase'] != 'completed' or sha(Path('/opt/rcd/bin/RcdManager')) != record['agent_sha256']:
        raise RuntimeError('manager installation must complete before platform restart')
    settings = json.loads(Path('/etc/semaphore/config.json').read_text())
    if settings.get('interface') != '0.0.0.0':
        raise RuntimeError('offline listener not installed')
    end = time.monotonic() + 120
    while True:
        with closing(sqlite3.connect('file:/var/lib/semaphore/semaphore.sqlite?mode=ro', uri=True)) as db:
            busy = db.execute("SELECT COUNT(*) FROM task WHERE status IN ('waiting','starting','running','stopping')").fetchone()[0]
        if not busy:
            break
        if time.monotonic() > end:
            raise RuntimeError('platform queue busy; restart not executed')
        time.sleep(2)
    subprocess.run(['systemctl', 'restart', 'semaphore.service'], check=True, timeout=60)
    record.update(platform_restart_pending=False, manager_upgrade_pending=False)
    durable_json(ROOT / (OPERATION + '.json'), record)


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--host')
    parser.add_argument('--binary', type=Path)
    parser.add_argument('--sha256')
    parser.add_argument('--commands-paused', action='store_true')
    parser.add_argument('--finish-platform', action='store_true')
    args = parser.parse_args()
    if args.finish_platform:
        finish_platform()
    else:
        if args.binary is None or not args.sha256 or not args.host:
            parser.error('--binary, --sha256 and --host are required for installation')
        install(args.binary, args.sha256, args.commands_paused, args.host)

