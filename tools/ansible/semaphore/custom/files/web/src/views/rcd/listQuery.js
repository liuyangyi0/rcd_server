// Only Enter / 查询 submits the draft. A filter selection applies immediately
// without taking the search text with it. Describe the last successful rows
// separately while another query is in flight or has failed.
export default {
  data() {
    return {
      search: '',
      submittedSearch: '',
      state: '',
      pageSize: 20,
      displayedQuery: null,
      lastUpdatedAt: '',
    };
  },
  computed: {
    queryParams() {
      const params = {
        q: this.submittedSearch, state: this.state, page_size: this.pageSize,
      };
      if (this.operationKinds) params.kind = this.kind;
      return params;
    },
    draftChanged() { return (this.search || '').trim() !== this.submittedSearch; },
    filtersActive() {
      return !!(this.draftChanged || this.submittedSearch || this.state || this.kind);
    },
    canPage() {
      const query = this.queryParams;
      return !this.loading && !!this.displayedQuery
        && Object.keys(query).every((key) => this.displayedQuery[key] === query[key]);
    },
    displayedSummary() {
      const query = this.displayedQuery;
      if (!query) return '';
      const parts = [];
      if (query.q) parts.push(`“${query.q}”`);
      if (query.state) parts.push(this.states.find((s) => s.value === query.state)?.text);
      if (query.kind) parts.push(this.operationKinds.find((s) => s.value === query.kind)?.text);
      return `当前列表 · ${parts.length ? parts.join(' · ') : '全部'} · 每页 ${query.page_size} 条`;
    },
  },
  methods: {
    searchNow() {
      this.submittedSearch = (this.search || '').trim();
      return this.firstPage();
    },
    clearSearch() {
      this.search = '';
      return this.searchNow();
    },
    clearFilters() {
      this.state = '';
      if (this.operationKinds) this.kind = '';
      return this.clearSearch();
    },
    resetList() {
      this.page = 1;
      this.total = 0;
      this.totalPages = 0;
      this.displayedQuery = null;
      this.lastUpdatedAt = '';
      this.error = '';
      this.clearFilters();
    },
  },
};
