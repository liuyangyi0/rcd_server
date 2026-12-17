import Vue from 'vue';
import axios from 'axios';

const validKey = (key) => typeof key === 'string' && /^[a-f0-9]{40}$/.test(key);
const storageError = '无法可靠保存或读取待确认编号。请检查本标签页的存储权限并刷新，核对原任务后再操作。';

// One outstanding submission per tab, project and operator. The stored value
// is only a random request ID. Never serialize the form or its consent flags.
function open(project, user) {
  const receipt = Vue.observable({
    project, user, slot: '', key: '', corrupt: false, error: '', sending: false,
  });
  if (![project, user].every((id) => Number.isSafeInteger(id) && id > 0)) {
    receipt.error = '无法确认项目或当前登录账号，请重新登录后再操作。';
    return receipt;
  }
  receipt.slot = `rcd:operation:v1:${project}:${user}`;
  try {
    const key = sessionStorage.getItem(receipt.slot);
    if (validKey(key)) receipt.key = key;
    else if (key !== null) receipt.corrupt = true;
  } catch (e) {
    receipt.error = storageError;
  }
  return receipt;
}

function blocked(receipt) {
  if (receipt.error) return receipt.error;
  return receipt.key || receipt.corrupt
    ? '本项目有待确认请求。请先关闭弹窗，在页面顶部核对原任务。' : '';
}

function reserve(receipt, project) {
  if (project !== receipt.project || blocked(receipt)) return '';
  try {
    const key = Array.from(
      crypto.getRandomValues(new Uint8Array(20)),
      (v) => v.toString(16).padStart(2, '0'),
    ).join('');
    if (sessionStorage.getItem(receipt.slot) !== null) throw new Error('Occupied receipt');
    sessionStorage.setItem(receipt.slot, key);
    if (sessionStorage.getItem(receipt.slot) !== key) throw new Error('Missing receipt');
    Object.assign(receipt, { key, sending: true });
    return key;
  } catch (e) {
    Object.assign(receipt, { error: storageError });
    return '';
  }
}

function clear(receipt, key) {
  if (receipt.key !== key || (!receipt.corrupt && !validKey(key))) return false;
  try {
    const saved = sessionStorage.getItem(receipt.slot);
    // An old response may arrive after a new view has reserved another key.
    if (receipt.corrupt ? validKey(saved) : saved !== key) return false;
    sessionStorage.removeItem(receipt.slot);
    if (sessionStorage.getItem(receipt.slot) !== null) throw new Error('Receipt still present');
    Object.assign(receipt, { key: '', corrupt: false });
    return true;
  } catch (e) {
    Object.assign(receipt, { error: storageError });
    return false;
  }
}

function url(receipt, key) {
  if (!validKey(key) || key !== receipt.key) throw new Error('Invalid receipt');
  return `/api/project/${receipt.project}/rcd/operations`;
}

function lookup(receipt, key) {
  return axios.get(`${url(receipt, key)}/lookup`, {
    headers: { 'X-RCD-Operator-ID': String(receipt.user) },
    params: { request_id: key },
    timeout: 15000,
  });
}

function create(receipt, key, body, revision) {
  return axios.post(url(receipt, key), body, {
    headers: {
      'X-RCD-Operator-ID': String(receipt.user),
      'If-Match': `"${revision}"`,
      'Idempotency-Key': key,
    },
    timeout: 30000,
  });
}

function verify(receipt, data) {
  if (data?.user_id !== receipt.user || !/^[a-f0-9]{64}$/.test(data?.id || '')) {
    throw new Error('Unconfirmed operation');
  }
}

export default {
  open,
  blocked,
  reserve,
  clear,
  lookup,
  create,
  verify,
  page: {
    props: { user: Object },
    computed: {
      receipt() { return open(this.projectId, this.user?.id); },
      operationBlock() { return blocked(this.receipt); },
    },
  },
};
