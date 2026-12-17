'use strict';
const assert = require('node:assert/strict');

// Live checks run on the platform host. Target numbers identify inventory
// aliases, never the last octet of a machine's current address.
function liveDevice(devices, target) {
  const alias = 'rcd' + target;
  const matches = devices.filter(d => d.host_alias === alias);
  assert.equal(matches.length, 1, 'Expected one registered target for ' + alias);
  return matches[0];
}

function checkBeforeUpgrade(device, manifest) {
  assert.ok(device.state === 'checked' && !device.active_operation_id && device.last_task_id > 0,
    'Require a successful inspection and no active operation');
  const c = device.components.find(item => item.component === manifest.component);
  assert.ok(c && ['running', 'stopped'].includes(c.state), 'Unknown component state');
  if (manifest.component === 'communicate') assert.equal(c.state, 'stopped');
  const prior = c.state === 'stopped' ? c.disk_build : c.running_build;
  assert.ok(prior?.version && manifest.version && manifest.binary_sha256, 'Missing version evidence');
  const repeated = prior.version === manifest.version || c.disk_build?.version === manifest.version
    || c.disk_sha256 === manifest.binary_sha256 || c.running_sha256 === manifest.binary_sha256;
  assert.ok(!repeated, 'Already installed; inspect original operation instead of submitting again');
}

function confirmsUpgrade(before, after, manifest) {
  if (after.id !== before.id || after.host_alias !== before.host_alias
    || after.state !== 'checked' || !(after.last_task_id > before.last_task_id)) return false;
  const prior = before.components.find(c => c.component === manifest.component);
  const next = after.components.find(c => c.component === manifest.component);
  if (!prior || !next || prior.state !== next.state || next.disk_sha256 !== manifest.binary_sha256
    || next.disk_build?.version !== manifest.version) return false;
  return next.state === 'stopped' || (next.state === 'running' && !next.disk_differs
    && next.running_build?.version === manifest.version && next.running_sha256 === manifest.binary_sha256);
}

function upgradeEvidence(before, after, manifest) {
  assert.ok(confirmsUpgrade(before, after, manifest), 'Target installation has not been proven');
  const installed = after.components.find(c => c.component === manifest.component);
  const stopped = installed.state === 'stopped';
  return {
    inspection_task_id: after.last_task_id,
    installed_stopped: stopped,
    running_version: stopped ? null : installed.running_build.version,
    running_sha256: stopped ? null : installed.running_sha256,
    disk_version: installed.disk_build.version,
    disk_sha256: installed.disk_sha256,
  };
}

module.exports = { liveDevice, checkBeforeUpgrade, confirmsUpgrade, upgradeEvidence };
