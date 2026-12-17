#!/usr/bin/env python3
"""Linux-only boot-network regression, run on 46 in `sudo unshare --net`.

Uses a private loopback test address and a disposable child; never starts an OPC
or serial program. Example: sudo unshare --net -- python3 this.py BUILD_BINARY
All evidence is written to a fresh temporary directory, printed on completion.
"""
import json
import os
from pathlib import Path
import signal
import subprocess
import sys
import tempfile
import time
import urllib.request


def main():
    if sys.platform != 'linux' or os.geteuid() != 0:
        raise RuntimeError('run only on Linux inside sudo unshare --net')
    if os.stat('/proc/self/ns/net').st_ino == os.stat('/proc/1/ns/net').st_ino:
        raise RuntimeError('refusing to change addresses in the host network namespace')
    binary = Path(sys.argv[1]).resolve(strict=True)
    root = Path(tempfile.mkdtemp(prefix='rcd-agent-startup-check-'))
    print('EVIDENCE=' + str(root), flush=True)
    subprocess.run(['ip', 'link', 'set', 'lo', 'up'], check=True)
    child = root / 'child.py'
    child.write_text('#!/usr/bin/python3\nimport os,signal,sys,time\n'
                     'from pathlib import Path\n'
                     "with Path('launches').open('a') as f: f.write(str(os.getpid())+'\\n')\n"
                     'signal.signal(signal.SIGTERM, lambda *_: sys.exit(0))\n'
                     'while True: time.sleep(.05)\n')
    child.chmod(0o700)
    config = root / 'config.toml'
    config.write_text('# fixture child ignores this file; no serial hardware\n')
    processes, streams, results = [], [], []
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))

    def address(add):
        subprocess.run(['ip', 'addr', 'add' if add else 'del', '198.18.0.46/32', 'dev', 'lo'], check=True)

    def launch(name, auto, extra=()):
        state = root / name
        log = (root / (name + '-' + str(len(processes)) + '.log')).open('w')
        streams.append(log)
        args = [str(binary), 'agent', 'run', '--instance-id', 'startup-test',
                '--executable', str(child), '--work-dir', str(root), '--data-dir', str(state),
                '--http-listen', '127.0.0.1:18092', '--communicate-config-file', str(config),
                '--maintenance-endpoint', 'opc.tcp://198.18.0.46:14842',
                '--gateway-instance-id', 'fixture-gateway', '--auto-start=' + str(auto).lower()]
        process = subprocess.Popen(args + list(extra), stdout=log, stderr=log)
        processes.append(process)
        return process, state

    def stop(process):
        process.send_signal(signal.SIGTERM)
        assert process.wait(timeout=10) == 0, 'Agent did not stop cleanly'

    def status(expected):
        end = time.monotonic() + 12
        last = None
        while time.monotonic() < end:
            try:
                req = urllib.request.Request('http://127.0.0.1:18092/api/v1/process',
                                             headers={'X-RCD-Instance-ID': 'startup-test'})
                with opener.open(req, timeout=.5) as response:
                    last = json.load(response)
                if last.get('state') == expected:
                    return last
            except OSError:
                pass
            time.sleep(.1)
        raise AssertionError('Agent state not ready: ' + str(last))

    try:
        process, state = launch('cancel', True)
        time.sleep(4.5)
        assert process.poll() is None and not state.exists() and not (root / 'launches').exists()
        stop(process)
        assert not state.exists()
        results.append('absent address: one living Agent, no child/state; SIGTERM cancels promptly')

        process, state = launch('running', True)
        pid = process.pid
        time.sleep(4.5)
        assert process.poll() is None and not state.exists()
        address(True)
        snap = status('running')
        assert process.pid == pid and process.poll() is None and snap['pid'] > 0
        time.sleep(2.5)
        assert len((root / 'launches').read_text().splitlines()) == 1
        stop(process)
        results.append('delayed address: same Agent PID, child launched exactly once, clean shutdown')

        process, state = launch('manual-stop', False)
        status('stopped')
        stop(process)
        address(False)
        before = (state / 'process-state.json').read_bytes()
        process, _ = launch('manual-stop', True)
        time.sleep(4.5)
        assert process.poll() is None and (state / 'process-state.json').read_bytes() == before
        address(True)
        status('stopped')
        assert len((root / 'launches').read_text().splitlines()) == 1
        stop(process)
        results.append('persisted stopped state survives missing address and auto-start=true')

        address(False)
        process, state = launch('bad-config', True, ('--start-timeout=-1s',))
        assert process.wait(timeout=3) != 0 and not state.exists()
        results.append('permanent configuration error fails immediately without waiting or launching')
        (root / 'result.json').write_text(json.dumps({'passed': results}, indent=2))
        print(json.dumps({'passed': results, 'evidence': str(root)}, indent=2), flush=True)
    finally:
        # Only processes created by this script, never installed services.
        for process in processes:
            if process.poll() is None:
                process.terminate()
                try:
                    process.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.wait(timeout=5)
        for stream in streams:
            stream.close()


if __name__ == '__main__':
    main()
