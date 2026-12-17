<template>
  <section v-if="!receipt.sending && (receipt.error || receipt.key || receipt.corrupt)"
    class="pending-operation" aria-label="待确认请求">
    <h2>待确认请求</h2>
    <p v-if="receipt.error" role="alert">{{ receipt.error }}</p>
    <template v-else>
      <p v-if="receipt.corrupt">本标签页的请求编号损坏，无法自动找回。请先核对操作任务和原生任务日志。</p>
      <p v-else>原请求编号 <code>{{ receipt.key }}</code> · 只查询原任务，不会再次执行。</p>
      <p v-if="message" role="status">{{ message }}</p>
      <v-btn v-if="operationId" small color="primary" depressed @click="show">
        查看原操作任务
      </v-btn>
      <v-btn v-else-if="!receipt.corrupt" small outlined :loading="busy" @click="lookup">
        确认原请求结果
      </v-btn>
      <template v-if="missing || receipt.corrupt">
        <p>只有人工核对过任务记录、执行日志和设备现状后，才可解除本地待查。此操作不会取消任务或重新提交。</p>
        <v-checkbox v-model="reviewed" dense hide-details
          label="已核对原任务和现场状态，确认可以解除本地待查" />
        <v-btn small outlined :disabled="busy || !reviewed" @click="dismiss">解除本地待查</v-btn>
      </template>
    </template>
  </section>
</template>
<script>
import receiptStore from './operationReceipt';

export default {
  props: { receipt: { type: Object, required: true } },
  data() {
    return {
      busy: false, message: '', operationId: '', missing: false, reviewed: false, sequence: 0,
    };
  },
  created() { this.restore(); },
  beforeDestroy() { this.sequence += 1; },
  watch: {
    receipt() { this.restore(); },
    'receipt.key': function keyChanged(key) {
      if (!key || this.receipt.sending) this.reset();
    },
  },
  methods: {
    reset() {
      this.sequence += 1;
      this.message = '';
      this.operationId = '';
      this.busy = false;
      this.missing = false;
      this.reviewed = false;
    },
    restore() {
      this.reset();
      if (this.receipt.key && !this.receipt.sending) this.lookup();
    },
    async lookup() {
      const { receipt } = this;
      const { key } = receipt;
      if (!key || this.busy || receipt.sending) return;
      this.reset();
      const sequence = this.sequence;
      const current = () => sequence === this.sequence && this.receipt === receipt
        && receipt.key === key;
      this.busy = true;
      try {
        const { data } = await receiptStore.lookup(receipt, key);
        if (!current()) return;
        receiptStore.verify(receipt, data);
        this.operationId = data.id;
        this.message = '已找到原任务，请打开执行过程核对结果。';
      } catch (e) {
        if (!current()) return;
        this.missing = e.response?.status === 404;
        this.message = this.missing
          ? '尚未查到当前账号的原请求，请稍后再次查询。查无记录不能证明任务未执行。'
          : e.response?.data?.error || '暂时无法确认，请检查连接并使用原账号重试。';
      } finally {
        if (current()) this.busy = false;
      }
    },
    show() {
      const { receipt, operationId } = this;
      if (!operationId || !receiptStore.clear(receipt, receipt.key)) return;
      const path = `/project/${receipt.project}/rcd/operations`;
      if (this.$route.path !== path || this.$route.query.operation !== operationId) {
        this.$router.push({ path, query: { operation: operationId } });
      }
    },
    dismiss() {
      if (this.busy || !this.reviewed || !(this.missing || this.receipt.corrupt)) return;
      if (receiptStore.clear(this.receipt, this.receipt.key)) this.reset();
    },
  },
};
</script>
<style scoped>
.pending-operation {
  border: 1px solid #e8cc90;
  border-left: 4px solid #b07013;
  background: #fffaf0;
  border-radius: 6px;
  padding: 14px 18px;
  margin: 0 0 20px;
  overflow-wrap: anywhere;
  font-size: 14px;
  color: #63400e;
}
.pending-operation h2 { font-size: 16px; }
.pending-operation p { margin: 6px 0; }
.pending-operation .v-btn { margin: 6px 0; letter-spacing: 0; }
</style>
