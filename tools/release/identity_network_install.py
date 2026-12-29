#!/usr/bin/env python3
"""Install identity-based local transports without changing public identities.

Invoked by the native Semaphore/Ansible task. Existing business config and
maintenance records are preserved. An incomplete receipt is never replayed.
"""
import argparse
import json
import os
from pathlib import Path
import pwd
import shutil
import time
import types
import urllib.request

import local_network_install as legacy
from deployment import durable_json, require_no_unfinished_release, target_lock
from release import atomic_copy, sha

OPERATION = 'identity-local-20261110-1'


def install(source_id, agent_id, commands_paused, binary=None, expected=None, resume_preparation=False):
    if not commands_paused or os.geteuid() != 0:
        raise RuntimeError('current paused-control authorization and root required')
    if (source_id, agent_id) not in (('rcd-46', 'real-lower'), ('rcd-58', 'rcd92-58')):
        raise RuntimeError('unreviewed physical identity')
    account = pwd.getpwnam('lenovo')
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    req = urllib.request.Request('http://127.0.0.1:8090/api/v1/process', headers={'X-RCD-Instance-ID': agent_id})
    with opener.open(req, timeout=8) as response:
        status = json.loads(response.read(1048576))
    if status.get('instance_id') != agent_id or not status.get('gateway_instance_id'):
        raise RuntimeError('local Agent identity differs')
    is46 = source_id == 'rcd-46'
    if is46 and (not binary or not expected or binary.is_symlink() or sha(binary) != expected):
        raise RuntimeError('communication Agent candidate differs')
    receipt = Path('/var/lib/rcd/manager/main') / (OPERATION + '.json')
    if receipt.exists() or receipt.is_symlink():
        if receipt.is_symlink():
            raise RuntimeError('receipt must not be a symlink')
        saved = json.loads(receipt.read_text())
        if not (resume_preparation and not is46 and saved.get('phase') == 'prepare'
                and not (receipt.parent / (OPERATION + '-backup')).exists()
                and not (receipt.parent / (OPERATION + '-backup')).is_symlink()
                and not Path('/etc/rcd/local-bindings.json').exists()
                and not Path('/etc/rcd/local-bindings.json').is_symlink()):
            raise RuntimeError('original operation exists; reconcile it rather than replay')
    bindings = {'schema_version': 1, 'sources': {source_id: 'opc.tcp://127.0.0.1:4841'},
                'agents': {agent_id: 'http://127.0.0.1:8090'}}
    was_running = False
    if is46:
        bindings['sources']['communicate-46'] = 'opc.tcp://127.0.0.1:4842'
        bindings['agents']['communicate-agent-46'] = 'http://127.0.0.1:8092'
        bindings['platform_url'] = 'http://127.0.0.1:3000'
        legacy.OPERATION = OPERATION
        initial = legacy.rpc('process')
        if initial.get('instance_id') != legacy.INSTANCE or initial.get('gateway_instance_id') != 'communicate-46' or initial.get('state') not in ('running', 'stopped') or initial.get('pending_request_id'):
            raise RuntimeError('communication identity or state unconfirmed')
        was_running = initial['state'] == 'running'
    durable_json(receipt, {'operation': OPERATION, 'phase': 'prepare', 'was_running': was_running})
    if was_running:
        legacy.lifecycle('stop')
    entry = legacy.AGENT if is46 else Path('/opt/rcd/bin/RcdManager')
    lock = types.SimpleNamespace(entry=entry, runtime=receipt.parent, p={'component': 'agent' if is46 else 'manager'})
    with target_lock(lock):
        require_no_unfinished_release(lock)
        units = Path(account.pw_dir) / '.config/systemd/user'
        config = Path('/etc/rcd/local-bindings.json')
        manager_drop = units / 'rcd-manager.service.d/96-local-network.conf'
        agent_drop = units / 'rcd-communicate-agent.service.d/96-local-network.conf'
        backup = receipt.parent / (OPERATION + '-backup')
        backup.mkdir(mode=0o700)
        for name, path in [('local-bindings.json', config), ('manager-drop.conf', manager_drop)]:
            if path.exists(): shutil.copy2(path, backup / name)
        if is46:
            stopped = legacy.rpc('process')
            if stopped.get('state') != 'stopped' or stopped.get('desired_state') != 'stopped' or stopped.get('pid') or stopped.get('pending_request_id'):
                raise RuntimeError('communication child has not exited')
            shutil.copy2(legacy.AGENT, backup / 'RcdCommunicateAgent')
            shutil.copy2(legacy.ROOT / 'agent/process-state.json', backup / 'process-state.json')
            if agent_drop.exists(): shutil.copy2(agent_drop, backup / 'agent-drop.conf')
            legacy.ctl('stop', legacy.UNIT)
            if legacy.ctl('show', legacy.UNIT, '-p', 'MainPID', '--value').strip() != '0':
                raise RuntimeError('communication Agent has not exited')
            atomic_copy(binary, legacy.AGENT, executable=True)
            legacy.ensure_owned_directory(agent_drop.parent, 0o750, account)
            legacy.replace_text(agent_drop, '[Service]\nEnvironment=RCD_AGENT_LOCAL_HOST_IP=\nEnvironment=RCD_AGENT_MAINTENANCE_LOOPBACK=true\n', account)
        legacy.ensure_owned_directory(config.parent, 0o755)
        legacy.replace_text(config, json.dumps(bindings, indent=2) + '\n', account, mode=0o640)
        legacy.ensure_owned_directory(manager_drop.parent, 0o750, account)
        legacy.replace_text(manager_drop, '[Service]\nEnvironment=RCD_MANAGER_LOCAL_HOST_IP=\nEnvironment=RCD_MANAGER_LOCAL_BINDINGS=/etc/rcd/local-bindings.json\n', account)
        legacy.ctl('daemon-reload')
        if is46: legacy.ctl('start', legacy.UNIT)
    if is46:
        end = time.monotonic() + 30
        while True:
            try:
                if legacy.rpc('process').get('state') == 'stopped': break
            except OSError: pass
            if time.monotonic() > end: raise RuntimeError('new Agent result unknown; preserve receipt')
            time.sleep(.5)
        if was_running: legacy.lifecycle('start')
    durable_json(receipt, {'operation': OPERATION, 'phase': 'completed', 'source_id': source_id,
        'was_running': was_running, 'manager_upgrade_pending': True, 'agent_sha256': expected if is46 else None})
    print(json.dumps({'phase': 'completed', 'source_id': source_id, 'manager_upgrade_pending': True}))


if __name__ == '__main__':
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('--source-id', required=True)
    p.add_argument('--agent-id', required=True)
    p.add_argument('--commands-paused', action='store_true')
    p.add_argument('--binary', type=Path)
    p.add_argument('--sha256')
    p.add_argument('--resume-preparation', action='store_true')
    a = p.parse_args()
    install(a.source_id, a.agent_id, a.commands_paused, a.binary, a.sha256, a.resume_preparation)
