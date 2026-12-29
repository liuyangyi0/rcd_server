#!/usr/bin/env python3
"""Publish a new immutable native playbook snapshot; never mutate one in use."""
import argparse
import getpass
import hashlib
import json
import os
from pathlib import Path
import urllib.error
from onboard import Client
from install_platform import (
    ADMIN_DIR,
    LEGACY_LOCK_DIR,
    acquire_platform_update_lock,
    atomic_write_bytes,
    collect_snapshot_files,
    copy_snapshot_allowlist,
    digest,
    idle,
    open_root_directory,
    require_platform_node,
)

DEFAULT_SNAPSHOT_ROOT = Path('/opt/semaphore/rcd-platform')
DEFAULT_DB = Path('/var/lib/semaphore/semaphore.sqlite')


def publish(source, project, repository, api, *, snapshot_root=None, db_path=None, admin_dir=None, legacy_lock_dir=None):
    require_platform_node()
    snapshot_root = DEFAULT_SNAPSHOT_ROOT if snapshot_root is None else Path(snapshot_root)
    db_path = DEFAULT_DB if db_path is None else Path(db_path)
    if admin_dir is None:
        admin_dir = ADMIN_DIR
        effective_legacy_dir = LEGACY_LOCK_DIR if legacy_lock_dir is None else Path(legacy_lock_dir)
    else:
        admin_dir = Path(admin_dir)
        effective_legacy_dir = None if legacy_lock_dir is None else Path(legacy_lock_dir)
    with acquire_platform_update_lock(admin_dir, legacy_lock_dir=effective_legacy_dir):
        idle(db_path)
        prefix = '/project/' + str(project)
        page = 1
        while True:
            operations = api.request(prefix + '/rcd/operations?page_size=100&page=' + str(page))
            if any(o['state'] not in ('succeeded', 'recovered', 'partial_failed', 'failed_before_install', 'failed_before_execution', 'cancelled') for o in operations['items']):
                raise RuntimeError('finish or reconcile active publication before updating tools')
            if page >= operations['total_pages']:
                break
            page += 1
        try:
            setups = api.request(prefix + '/rcd/host-setups')
            if any(s['state'] not in ('installed_stopped', 'failed', 'host_key_conflict', 'cancelled') for s in setups['items']):
                raise RuntimeError('finish or reconcile active host setup before updating tools')
        except urllib.error.HTTPError as error:
            if error.code != 404:
                raise
        if snapshot_root == DEFAULT_SNAPSHOT_ROOT:
            os.close(open_root_directory(snapshot_root, create_missing=True, leaf_mode=0o755))
        files = collect_snapshot_files(source)
        key = hashlib.sha256(json.dumps(files, sort_keys=True).encode()).hexdigest()
        name = 'tools-' + key[:20]
        destination = snapshot_root / name
        if destination.exists() or destination.is_symlink():
            if destination.is_symlink() or not destination.is_dir():
                raise RuntimeError('existing snapshot path is unsafe')
            for rel, expected in files.items():
                candidate = destination / rel
                if candidate.is_symlink() or not candidate.is_file() or digest(candidate) != expected:
                    raise RuntimeError('existing snapshot differs')
        else:
            copy_snapshot_allowlist(source, snapshot_root, name)
        idle(db_path)
        repo = api.request(prefix + '/repositories/' + str(repository))
        old = repo['git_url']
        repo['git_url'] = str(destination)
        api.request(prefix + '/repositories/' + str(repository), repo, 'PUT')
        record = {'previous_snapshot': old, 'snapshot': str(destination), 'sha256': key, 'repository_id': repository, 'project_id': project}
        atomic_write_bytes(destination / 'registration.json', json.dumps(record, indent=2).encode('utf-8'), 0o644)
        print(json.dumps(record))


if __name__ == '__main__':
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('--source', type=Path, required=True)
    p.add_argument('--project-id', type=int, required=True)
    p.add_argument('--repository-id', type=int, required=True)
    a = p.parse_args()
    api = Client('http://127.0.0.1:3000', 'admin', getpass.getpass('Semaphore password: '))
    publish(a.source.resolve(strict=True), a.project_id, a.repository_id, api)
