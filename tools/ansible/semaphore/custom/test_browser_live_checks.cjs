'use strict';
const assert = require('node:assert/strict');
const test = require('node:test');
const { liveDevice, checkBeforeUpgrade, confirmsUpgrade, upgradeEvidence } = require('./browser_live_checks.cjs');

const manifest = { component: 'communicate', version: '2', binary_sha256: 'new' };
const device = { id: 'stable', host_alias: 'rcd46', address: '192.168.10.31', last_task_id: 30,
  state: 'checked', components: [{ component: 'communicate', state: 'stopped',
    disk_sha256: 'old', disk_build: { version: '1' } }] };
const updated = { ...device, last_task_id: 32, components: [{ ...device.components[0],
  disk_sha256: 'new', disk_build: { version: '2' } }] };

test('live target follows its unique binding even when the former address is reused', () => {
  const other = { host_alias: 'rcd58', address: '192.168.10.46' };
  assert.equal(liveDevice([other, device], '46'), device);
  assert.throws(() => liveDevice([other], '46'));
  assert.throws(() => liveDevice([device, device], '46'));
});

test('stopped component refuses a repeated version or binary and needs a fresh matching inspection', () => {
  checkBeforeUpgrade(device, manifest);
  assert.throws(() => checkBeforeUpgrade(updated, manifest));
  assert.throws(() => checkBeforeUpgrade(device, { ...manifest, version: '1' }));
  assert.throws(() => checkBeforeUpgrade(device, { ...manifest, binary_sha256: 'old' }));
  assert.equal(confirmsUpgrade(device, updated, manifest), true);
  assert.deepEqual(upgradeEvidence(device, updated, manifest), {
    inspection_task_id: 32, installed_stopped: true, running_version: null, running_sha256: null,
    disk_version: '2', disk_sha256: 'new',
  });
  for (const change of [{ last_task_id: 30 }, { state: 'check_failed' }, { host_alias: 'rcd58' },
    { components: device.components }]) {
    assert.equal(confirmsUpgrade(device, { ...updated, ...change }, manifest), false);
    assert.throws(() => upgradeEvidence(device, { ...updated, ...change }, manifest));
  }
});

test('running component requires running and disk evidence to agree', () => {
  const pkg = { ...manifest, component: 'manager' };
  const c = { ...updated.components[0], component: 'manager', state: 'running' };
  const before = { ...device, components: [c] };
  const after = { ...updated, components: [c] };
  assert.equal(confirmsUpgrade(before, after, pkg), false);
  const current = { ...after, components: [{ ...c, running_sha256: 'new', running_build: { version: '2' } }] };
  assert.deepEqual(upgradeEvidence(before, current, pkg), {
    inspection_task_id: 32, installed_stopped: false, running_version: '2', running_sha256: 'new',
    disk_version: '2', disk_sha256: 'new',
  });
});
