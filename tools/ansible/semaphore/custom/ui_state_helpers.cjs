const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const { webcrypto } = require('node:crypto');

// Run the same helpers as the native Vue pages with isolated storage and HTTP.
function prepareView(context, stored = new Map()) {
  const storage = {
    getItem(key) { return stored.has(key) ? stored.get(key) : null; },
    setItem(key, value) { stored.set(key, value); },
    removeItem(key) { stored.delete(key); },
  };
  function helper(name) {
    const filename = path.join(__dirname, 'files/web/src/views/rcd', name);
    const code = fs.readFileSync(filename, 'utf8')
      .replace(/^import .*;\r?$/gm, '').replace('export default', 'module.exports =');
    const env = { module: {}, Vue: { observable: (v) => v }, crypto: webcrypto,
      axios: context.axios, sessionStorage: storage };
    vm.runInNewContext(code, env, { filename });
    return env.module.exports;
  }
  context.PendingOperation = {};
  context.receiptStore = helper('operationReceipt.js');
  context.listQuery = helper('listQuery.js');
  return { stored, storage, receiptStore: context.receiptStore };
}

function prepareDefinition(context) {
  const definition = context.module.exports;
  const { listQuery } = context;
  if (definition.mixins?.includes(listQuery)) {
    const data = definition.data;
    definition.data = () => ({ ...listQuery.data(), ...data() });
    definition.methods = { ...listQuery.methods, ...definition.methods };
    definition.computed = { ...listQuery.computed, ...definition.computed };
  }
  return definition;
}

module.exports = { prepareView, prepareDefinition };
