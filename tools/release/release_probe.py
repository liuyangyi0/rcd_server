#!/usr/bin/env python3
"""Read-only release evidence. Safe to run from the native inspection task.

This file is standalone for Ansible script transport. It never imports a
publisher, executes an application binary, acquires a release, or changes business state.
"""
import argparse
from contextlib import closing
import errno
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import re
import sqlite3
import stat
import subprocess
from application_profile import application_slug, validate_application_profile

ADAPTER_VERSION = '1.1.0'

# This migration has one administrator-defined target. Neither a browser nor a
# release profile may redirect its durable evidence to another machine/path.
COMMUNICATION_ROOT = Path('/var/lib/rcd/communicate/sync46')
COMMUNICATION_ENTRY = Path('/opt/rcd/bin/rcd_communicate')
COMMUNICATION_AGENT_GUARD = {'url': 'http://127.0.0.1:8092', 'instance_id': 'communicate-agent-46'}
COMMUNICATION_RECEIPT_OWNER = 0


def communication_agent_paths():
    import pwd
    home = Path(pwd.getpwnam('lenovo').pw_dir)
    return (COMMUNICATION_ENTRY.with_name('RcdCommunicateAgent'),
            COMMUNICATION_ROOT / 'agent', home / '.config/systemd/user/rcd-communicate-agent.service')


def communication_agent_absent():
    if any(p.exists() or p.is_symlink() for p in communication_agent_paths()):
        return False
    import pwd
    account = pwd.getpwnam('lenovo')
    command = ['systemctl', '--user']
    if os.geteuid() != account.pw_uid:
        if os.geteuid() != 0:
            return False
        command = ['runuser', '-u', 'lenovo', '--', 'env',
                   'XDG_RUNTIME_DIR=/run/user/' + str(account.pw_uid),
                   'DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/' + str(account.pw_uid) + '/bus'] + command
    observed = subprocess.run(command + ['show', 'rcd-communicate-agent.service',
        '--property=LoadState,MainPID,ActiveState,SubState,Job'], text=True,
        stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=10)
    state = dict(line.split('=', 1) for line in observed.stdout.splitlines() if '=' in line)
    return (state.get('LoadState') == 'not-found' and state.get('MainPID') == '0'
            and state.get('ActiveState') == 'inactive' and state.get('SubState') == 'dead'
            and state.get('Job') in ('', '0'))


def communication_migration():
    """Read the fixed root-owned receipt, including receipts from the first installer."""
    path = COMMUNICATION_ROOT / 'agent-migration.json'
    try:
        fd = os.open(path, os.O_RDONLY | getattr(os, 'O_NOFOLLOW', 0) | os.O_NONBLOCK)
    except FileNotFoundError:
        return None
    with os.fdopen(fd, 'rb') as stream:
        info = os.fstat(stream.fileno())
        if (not stat.S_ISREG(info.st_mode) or info.st_uid != COMMUNICATION_RECEIPT_OWNER
                or info.st_mode & 0o022 or info.st_nlink != 1 or info.st_size > 16384):
            raise RuntimeError('communication migration receipt is not trusted')
        raw = stream.read(16385)
    if len(raw) > 16384:
        raise RuntimeError('communication migration receipt is oversized')
    record = json.loads(raw)
    matches = lambda pattern, value: isinstance(value, str) and re.fullmatch(pattern, value) is not None
    if (not isinstance(record, dict)
            or not matches(r'[A-Za-z0-9_.-]{1,96}', record.get('operation_id'))
            or record.get('phase') not in ('prepare_intent', 'prepared', 'activate_intent', 'completed')
            or any(not matches(r'[0-9a-f]{64}', record.get(key)) for key in ('config_sha256', 'agent_sha256'))
            or record.get('backup') != str(COMMUNICATION_ROOT / ('agent-migration-backup-' + record['operation_id']))):
        raise RuntimeError('communication migration receipt identity is invalid')
    if record['phase'] == 'completed' and (type(record.get('pid')) is not int or record['pid'] <= 1
            or not matches(r'[0-9a-f]{64}', record.get('binary_sha256'))):
        raise RuntimeError('communication migration completion is invalid')
    return record


def require_communication_migration_ready():
    record = communication_migration()
    if record is None:
        # Missing evidence must not turn an already adopted Agent into a legacy
        # stopped service. Ordinary legacy hosts have none of these effects.
        marker = COMMUNICATION_ROOT / 'agent-managed'
        if marker.exists() or marker.is_symlink():
            raise RuntimeError('communication migration evidence is missing')
        return None
    if record['phase'] == 'completed':
        return record
    # The existing workflow deliberately upgrades the stopped communication
    # binary between prepare and activate. Permit only that side-effect-free gap.
    if record['phase'] == 'prepared' and communication_agent_absent():
        return record
    raise RuntimeError('unfinished communication migration; inspect the original operation, never replay')


AGENT_REGISTRATION = Path('/etc/rcd/release-profiles/agent.json')
LOCAL_BINDINGS = Path('/etc/rcd/local-bindings.json')
# Stable inventory aliases, source IDs and existing process identities. None
# of these identifiers is derived from the target address.
NODE_IDENTITIES = {'rcd30': ('rcd-30', 'rcd93-30'), 'rcd58': ('rcd-58', 'rcd92-58'),
                   'rcd46': ('rcd-46', 'real-lower')}


def registered_agent_host(agent):
    # The loopback routing file is writable by the service account. Separately
    # pin the node to the root-owned original Agent registration, even while
    # the Agent is stopped. Its historical address is never a dial target.
    path = AGENT_REGISTRATION
    for entry in (path.parent, path):
        info = entry.lstat()
        if info.st_uid != 0 or info.st_mode & 0o022 or stat.S_ISLNK(info.st_mode):
            raise ValueError('untrusted Agent registration')
    record = read_json(path)
    if record.get('component') != 'agent' or record.get('runtime_dir') != '/var/lib/rcd/agent/' + agent:
        raise ValueError('registered Agent identity differs')
    return str(ipaddress.ip_address(record['host']))


def matches_target(profile, host, component, alias=None):
    if profile.get('component') != component or not profile.get('host') or not host:
        return False
    same = profile['host'] == host
    if alias not in NODE_IDENTITIES:
        return same
    if component == 'communicate' and alias != 'rcd46':
        return False
    # Unmigrated nodes retain the original exact-address guard. Never accept
    # a changed address on a bare alias without evidence from the actual host.
    if not LOCAL_BINDINGS.exists() and not LOCAL_BINDINGS.is_symlink():
        return same
    binding = read_json(LOCAL_BINDINGS)
    source, agent = NODE_IDENTITIES[alias]
    if (binding.get('schema_version') != 1
            or binding.get('sources', {}).get(source) != 'opc.tcp://127.0.0.1:4841'
            or binding.get('agents', {}).get(agent) != 'http://127.0.0.1:8090'):
        return False
    if component == 'lower' and profile.get('control', {}).get('instance_id') != agent:
        return False
    if component == 'communicate':
        if (binding['sources'].get('communicate-46') != 'opc.tcp://127.0.0.1:4842'
                or binding['agents'].get('communicate-agent-46') != COMMUNICATION_AGENT_GUARD['url']):
            return False
        validate_communication_profile(profile)
    if not same:
        ipaddress.ip_address(profile['host'])
        ipaddress.ip_address(host)
        return (profile['host'] == registered_agent_host(agent)
                and host in subprocess.check_output(['hostname', '-I'], text=True).split())
    return True


def communication_guard(profile):
    guard = profile.get('communicate_agent')
    if not guard:
        return None
    allowed = {COMMUNICATION_AGENT_GUARD['url'], 'http://' + profile['host'] + ':8092'}
    if guard.get('url') not in allowed and profile.get('runtime_dir') == str(COMMUNICATION_ROOT):
        allowed.add('http://' + registered_agent_host('real-lower') + ':8092')
    if (set(guard) != {'url', 'instance_id'} or guard['instance_id'] != COMMUNICATION_AGENT_GUARD['instance_id']
            or guard['url'] not in allowed):
        raise ValueError('fixed communication Agent guard required')
    # Old profiles may name their original LAN interface. Never dial it.
    return dict(COMMUNICATION_AGENT_GUARD)


def validate_communication_profile(profile):
    ipaddress.ip_address(profile.get('host', ''))
    communication_guard(profile)
    if (profile.get('component') != 'communicate'
            or profile.get('executable') != str(COMMUNICATION_ENTRY)
            or profile.get('runtime_dir') != str(COMMUNICATION_ROOT)
            or profile.get('work_dir', str(COMMUNICATION_ROOT)) != str(COMMUNICATION_ROOT)
            or profile.get('control') != {'kind': 'systemd-user', 'run_as': 'lenovo', 'unit': 'rcd-communicate.service'}):
        raise RuntimeError('communication migration profile binding differs')


class ReleaseProblem(RuntimeError):
    def __init__(self, code, message):
        super().__init__(message)
        self.code, self.public_message = code, message


def public_error(error, stage=''):
    if isinstance(error, ReleaseProblem):
        return {'code': error.code, 'message': error.public_message}
    number = getattr(error, 'errno', None)
    if number == errno.ENOSPC:
        return {'code': 'disk_full', 'message': '磁盘空间不足，请释放空间后检查原事务，勿重复发布'}
    if number in (errno.EACCES, errno.EPERM):
        return {'code': 'permission_denied', 'message': '文件或服务访问被拒绝，请检查权限和 KYSEC 策略'}
    if number == errno.EROFS:
        return {'code': 'read_only_storage', 'message': '存储为只读，无法完成备份或替换'}
    if isinstance(error, (TimeoutError, ConnectionError)):
        return {'code': 'response_unknown', 'message': '连接或响应超时；请补查原事务，不会自动重复执行'}
    labels = {'maintenance': '维护准入或事务排空', 'stopped': '停止程序',
              'backed_up': '备份', 'installed': '替换程序',
              'software_acceptance': '启动及运行映像验收',
              'maintenance_completed': '维护收尾', 'automatic_binary_recovery': '恢复原程序'}
    return {'code': 'release_check_failed',
            'message': (labels.get(stage, '发布前检查') + '未通过，请查看该阶段和原任务日志；未确认的操作不会重投')}


def read_json(path, limit=262144):
    path = Path(path)
    if path.is_symlink() or not path.is_file() or path.stat().st_size > limit:
        raise ReleaseProblem('invalid_evidence', '状态文件缺失、超限或不是普通文件')
    with path.open('rb') as stream:
        raw = stream.read(limit + 1)
    if len(raw) > limit:
        raise ReleaseProblem('invalid_evidence', '状态文件超过允许大小')
    return json.loads(raw)


def read_formats(profile):
    component = profile['component']
    if component == 'communicate':
        if profile.get('databases'):
            raise ReleaseProblem('state_inventory_invalid', '通信程序未声明数据库，拒绝不明的数据绑定')
        return {}
    if application_slug(component):
        validate_application_profile(profile)
        return {}
    if component == 'agent':
        value = read_json(Path(profile['runtime_dir']) / 'process-state.json', 4 << 20)['schema_version']
        if type(value) is not int or value < 1:
            raise ReleaseProblem('state_inventory_invalid', 'Agent 状态格式不合法')
        return {'agent_state': value}
    result = {}
    for item in profile.get('databases', []):
        path = Path(item)
        name = 'manager_db' if component == 'manager' else {
            'command-journal.sqlite': 'command_journal', 'maintenance.sqlite': 'maintenance'}.get(path.name)
        if name is None:
            continue
        if name in result or path.is_symlink() or not path.is_file():
            raise ReleaseProblem('state_inventory_invalid', '数据格式检查的文件绑定不完整或重复')
        with closing(sqlite3.connect(path.as_uri() + '?mode=ro', uri=True)) as db:
            result[name] = db.execute('PRAGMA user_version').fetchone()[0]
    expected = {'manager': {'manager_db'}, 'lower': {'command_journal', 'maintenance'}}.get(component)
    if expected is None:
        raise ReleaseProblem('state_inventory_invalid', '未登记的软件类型')
    if set(result) != expected or any(type(v) is not int or v < 0 for v in result.values()):
        raise ReleaseProblem('state_inventory_invalid', '数据格式检查缺少必要数据库')
    return result


def probe(profiles, host, operation=None, applications=None, project_id=None, host_alias=None):
    applications = [] if applications is None else applications
    if not isinstance(applications, list) or len(applications)>32:
        raise ValueError('bounded registered applications required')
    apps = {a['component']: a for a in applications if application_slug(a.get('component'))}
    if len(apps)!=len(applications):
        raise ValueError('unique registered applications required')
    profiles = dict(profiles)
    profiles.setdefault('communicate', '/etc/rcd/release-platform/communicate.json')
    for component in apps:
        profiles[component]='/etc/rcd/release-platform/'+component+'.json'
    compatibility = {}
    for component in ('lower', 'manager', 'agent', 'communicate', *sorted(apps)):
        try:
            profile = read_json(profiles[component])
            if not matches_target(profile, host, component, host_alias):
                raise ReleaseProblem('profile_binding_mismatch', '发布配置与目标机器或组件不一致')
            if component in apps and profile.get('application',{}).get('definition_sha256')!=apps[component].get('definition_sha256'):
                raise ReleaseProblem('profile_binding_mismatch', '软件定义与本机配置不一致')
            if component in apps and (type(project_id) is not int or project_id<1 or profile.get('application',{}).get('project_id')!=project_id):
                raise ReleaseProblem('profile_binding_mismatch', '该软件归属于另一个项目，不能升级或启停')
            compatibility[component] = {'state_formats': read_formats(profile),
                                        'adapter_version': ADAPTER_VERSION, 'error': ''}
            # Fixed, administrator-owned paths only; neither request arguments
            # nor browser claims can supply a replacement machine identity.
            try:
                if component == 'manager':
                    databases = profile.get('databases', [])
                    if len(databases) != 1:
                        raise ValueError('identity database binding is not unique')
                    path = Path(databases[0])
                    if path.is_symlink():
                        raise ValueError('identity database must not be a symlink')
                    with closing(sqlite3.connect(path.as_uri() + '?mode=ro', uri=True)) as db:
                        found = db.execute('SELECT instance_id FROM manager_identity WHERE id=1').fetchone()
                    if found and re.fullmatch('[A-Za-z0-9:_.-]{1,128}', found[0]):
                        compatibility[component]['instance_id'] = found[0]
                elif component == 'agent':
                    state = read_json(Path(profile['runtime_dir']) / 'process-state.json', 4 << 20)
                    lower = read_json(profile['lower_profile'])
                    if state['instance_id'] == lower['control']['instance_id']:
                        compatibility[component]['instance_id'] = state['instance_id']
                        compatibility[component]['gateway_instance_id'] = lower['gateway_instance_id']
            except Exception:
                # Legacy versions still have usable software/compatibility
                # evidence, but cannot establish a new physical binding.
                compatibility[component]['identity_error'] = '未取得可信实例身份，不能建立新台账绑定'
        except Exception as error:
            compatibility[component] = {'state_formats': {}, 'adapter_version': ADAPTER_VERSION,
                                        'error': public_error(error)['message']}
    report = None
    if operation:
        # Fixed profile resolves the only permitted report directory. A browser
        # never supplies a path or shell expression.
        try:
            if not re.fullmatch('[a-f0-9]{64}', operation['operation_id']):
                raise ValueError('invalid operation identity')
            profile = read_json(profiles[operation['component']])
            if not matches_target(profile, host, operation['component'], host_alias):
                raise ValueError('profile mismatch')
            path = Path(profile['release_dir']) / 'platform-reports' / (operation['operation_id'] + '.json')
            try:
                report = read_json(path)
            except (FileNotFoundError, ReleaseProblem):
                report = completed_journal_report(profile, operation)
            for key in ('operation_id', 'task_id', 'device_id', 'host_alias'):
                if report.get(key) != operation[key]:
                    raise ValueError('report identity mismatch')
            if report.get('schema_version') != 1:
                raise ValueError('report schema mismatch')
        except Exception:
            # Absent final evidence is unknown, never proof that nothing ran.
            report = None
    return {'schema_version': 1, 'compatibility': compatibility, 'release_report': report}


def completed_journal_report(profile, operation):
    """Only reconstruct a terminal result with all original immutable bindings.

    Missing/partial intent never becomes success or 'not started'. No journal or
    host marker is edited, including when the final report write was interrupted.
    """
    record = read_json(Path(profile['release_dir'])/'deployments'/operation['operation_id']/'deployment.json')
    if application_slug(profile.get('component')):
        validate_application_profile(profile)
        marker_dir=Path(profile['host_lock_dir'])
    else:
        marker_dir=Path(profile['executable']).parent
    marker = read_json(marker_dir/'.rcd-host-release-active.json')
    if marker.get('deployment_id') != operation['operation_id'] or marker.get('state') != record.get('state'):
        raise ValueError('host completion was not committed')
    identity = hashlib.sha256(json.dumps(profile,sort_keys=True,separators=(',', ':')).encode()).hexdigest()
    if (record.get('schema_version') != 1 or record.get('profile_sha256') != identity
            or record.get('deployment_id') != operation['operation_id']
            or record.get('component') != operation['component'] or record.get('host') != profile['host']):
        raise ValueError('journal identity mismatch')
    binding = record.get('report_binding') or {}
    for key in ('operation_id','task_id','device_id','host_alias'):
        if binding.get(key) != operation[key]: raise ValueError('journal task mismatch')
    stages = record.get('stages', [])
    if not stages or stages[-1].get('state') != 'confirmed': raise ValueError('incomplete journal')
    if record.get('kind') == 'service_control' and record.get('state') == 'succeeded':
        if application_slug(profile.get('component')):
            expected_stage = {'start':'application_start', 'stop':'application_stop', 'restart':'application_start'}.get(record.get('action'))
        else:
            expected_stage = {'start':'service_start', 'stop':'service_stop', 'restart':'service_start', 'recover':'agent_recovery'}.get(record.get('action'))
        acceptance = record.get('acceptance', {})
        wanted = 'stopped' if record.get('action') == 'stop' else 'running'
        if (stages[-1].get('stage') != expected_stage or acceptance.get('state') != wanted
                or acceptance.get('binary_sha256') != record['binary_sha256']):
            raise ValueError('incomplete service acceptance')
    elif record.get('state') == 'succeeded' and stages[-1].get('stage') == 'maintenance_completed':
        accepted = [s['result'] for s in stages if s.get('stage') == 'software_acceptance' and s.get('state') == 'confirmed']
        if len(accepted) != 1: raise ValueError('missing acceptance')
        acceptance = accepted[0]
        if acceptance.get('binary_sha256') != record['binary_sha256']: raise ValueError('wrong image')
    elif record.get('state') == 'recovered' and stages[-1].get('stage') == 'automatic_binary_recovery':
        acceptance = stages[-1]['result']['acceptance']
        if acceptance.get('binary_sha256') != record['previous_binary_sha256']: raise ValueError('wrong recovered image')
    else:
        raise ValueError('not safely completed')
    public_fields = ('stage','state','started_at','ended_at','error_type','error')
    return dict(binding,schema_version=1,state=record['state'],error='',binary_sha256=acceptance['binary_sha256'],
                acceptance=acceptance,stages=[{k:v for k,v in s.items() if k in public_fields} for s in stages])


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--profiles', required=True)
    parser.add_argument('--host', required=True)
    parser.add_argument('--host-alias')
    parser.add_argument('--operation', default='null')
    parser.add_argument('--applications', default='[]')
    parser.add_argument('--project-id', type=int)
    args = parser.parse_args()
    print(json.dumps(probe(json.loads(args.profiles), args.host, json.loads(args.operation), json.loads(args.applications), args.project_id, args.host_alias), ensure_ascii=False))


if __name__ == '__main__':
    main()
