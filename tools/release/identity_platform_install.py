#!/usr/bin/env python3
"""Finish the reviewed 2026-11-10 platform update after its native task exits."""
import importlib.util
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import time


def main():
    root = Path('/home/lenovo/code/rcd_identity_20261110')
    script = root / 'publish-source/tools/ansible/semaphore/custom/install_platform.py'
    spec = importlib.util.spec_from_file_location('reviewed_platform_install', script)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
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
    if sys.argv[1:] == ['--same-origin']:
        config = Path('/etc/semaphore/config.json')
        settings = json.loads(config.read_text())
        local = subprocess.check_output(['hostname', '-I'], text=True).split()
        if settings.get('web_host') not in {'http://' + ip + ':3000' for ip in local} or settings.get('oidc_providers'):
            raise RuntimeError('unexpected public URL or external identity provider; inspect first')
        backup = root / 'platform-origin-config.json.backup'
        if backup.exists():
            raise RuntimeError('origin change already started; reconcile original result')
        shutil.copy2(config, backup)
        backup.chmod(0o600)
        settings['web_host'] = ''
        stage = config.with_name('config.json.origin-new')
        with stage.open('x') as f:
            json.dump(settings, f, indent=2)
            f.flush(); os.fsync(f.fileno())
        stat = config.stat()
        stage.chmod(stat.st_mode & 0o777)
        os.chown(stage, stat.st_uid, stat.st_gid)
        os.replace(stage, config)
        subprocess.run(['systemctl', 'restart', 'semaphore.service'], check=True, timeout=60)
        print('native same-origin URLs enabled; no business service changed')
        return
    expected = 'a67dfe834beb86164adbb505cee967552c15018bb64c930ef8127ca7632021db'
    result_file = root / 'platform-installed.json'
    if result_file.exists():
        raise RuntimeError('installation receipt exists; inspect the original result')
    module.install(root / 'semaphore-identity', expected, root / 'publish-source',
                   root / 'platform-src/rcd-source-record.json')
    result_file.write_text(json.dumps({'sha256': expected, 'state': 'installed'}))


if __name__ == '__main__':
    main()
