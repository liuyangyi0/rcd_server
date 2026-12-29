import { useEffect, useMemo, useState } from 'react';
import { Modal } from './Modal';

export interface CodeDiffModalProps {
  open: boolean;
  title?: string;
  fileName?: string;
  before: string;
  after: string;
  onClose: () => void;
}

export interface DiffLine {
  kind: 'context' | 'add' | 'remove';
  oldLine: number | null;
  newLine: number | null;
  text: string;
}

export interface LineDiffResult {
  lines: DiffLine[];
  added: number;
  removed: number;
  unchanged: number;
  hasChanges: boolean;
}

type RenderRow =
  | { type: 'line'; line: DiffLine; key: string }
  | { type: 'hunk'; omitted: number; key: string };

const MAX_LCS_CELLS = 2_000_000;
const CONTEXT_RADIUS = 3;

function splitLines(text: string): string[] {
  if (text === '') return [];
  return text.replace(/\r\n/g, '\n').split('\n');
}

export function computeLineDiff(before: string, after: string): LineDiffResult {
  const a = splitLines(before);
  const b = splitLines(after);

  if (before === after || (a.length === b.length && a.every((line, index) => line === b[index]))) {
    const lines: DiffLine[] = a.map((text, index) => ({
      kind: 'context',
      oldLine: index + 1,
      newLine: index + 1,
      text,
    }));
    return { lines, added: 0, removed: 0, unchanged: lines.length, hasChanges: false };
  }

  let prefix = 0;
  while (prefix < a.length && prefix < b.length && a[prefix] === b[prefix]) {
    prefix += 1;
  }

  let suffix = 0;
  while (
    suffix < a.length - prefix
    && suffix < b.length - prefix
    && a[a.length - 1 - suffix] === b[b.length - 1 - suffix]
  ) {
    suffix += 1;
  }

  const midA = a.slice(prefix, a.length - suffix);
  const midB = b.slice(prefix, b.length - suffix);
  const m = midA.length;
  const n = midB.length;

  const lines: DiffLine[] = [];
  let added = 0;
  let removed = 0;
  let unchanged = 0;

  for (let i = 0; i < prefix; i += 1) {
    lines.push({ kind: 'context', oldLine: i + 1, newLine: i + 1, text: a[i] });
    unchanged += 1;
  }

  if (m === 0) {
    for (let j = 0; j < n; j += 1) {
      lines.push({ kind: 'add', oldLine: null, newLine: prefix + j + 1, text: midB[j] });
      added += 1;
    }
  } else if (n === 0) {
    for (let i = 0; i < m; i += 1) {
      lines.push({ kind: 'remove', oldLine: prefix + i + 1, newLine: null, text: midA[i] });
      removed += 1;
    }
  } else if (m * n <= MAX_LCS_CELLS) {
    const cols = n + 1;
    const dp = new Int32Array((m + 1) * cols);
    for (let i = m - 1; i >= 0; i -= 1) {
      const rowOffset = i * cols;
      const nextRowOffset = (i + 1) * cols;
      const left = midA[i];
      for (let j = n - 1; j >= 0; j -= 1) {
        if (left === midB[j]) {
          dp[rowOffset + j] = dp[nextRowOffset + j + 1] + 1;
        } else {
          const down = dp[nextRowOffset + j];
          const right = dp[rowOffset + j + 1];
          dp[rowOffset + j] = down >= right ? down : right;
        }
      }
    }

    let i = 0;
    let j = 0;
    while (i < m && j < n) {
      if (midA[i] === midB[j]) {
        lines.push({ kind: 'context', oldLine: prefix + i + 1, newLine: prefix + j + 1, text: midA[i] });
        unchanged += 1;
        i += 1;
        j += 1;
      } else if (dp[(i + 1) * cols + j] >= dp[i * cols + j + 1]) {
        lines.push({ kind: 'remove', oldLine: prefix + i + 1, newLine: null, text: midA[i] });
        removed += 1;
        i += 1;
      } else {
        lines.push({ kind: 'add', oldLine: null, newLine: prefix + j + 1, text: midB[j] });
        added += 1;
        j += 1;
      }
    }
    while (i < m) {
      lines.push({ kind: 'remove', oldLine: prefix + i + 1, newLine: null, text: midA[i] });
      removed += 1;
      i += 1;
    }
    while (j < n) {
      lines.push({ kind: 'add', oldLine: null, newLine: prefix + j + 1, text: midB[j] });
      added += 1;
      j += 1;
    }
  } else {
    // Guard against OOM on massive full-file replacements while keeping line numbers exact.
    for (let i = 0; i < m; i += 1) {
      lines.push({ kind: 'remove', oldLine: prefix + i + 1, newLine: null, text: midA[i] });
      removed += 1;
    }
    for (let j = 0; j < n; j += 1) {
      lines.push({ kind: 'add', oldLine: null, newLine: prefix + j + 1, text: midB[j] });
      added += 1;
    }
  }

  for (let s = 0; s < suffix; s += 1) {
    const oldIdx = a.length - suffix + s;
    const newIdx = b.length - suffix + s;
    lines.push({ kind: 'context', oldLine: oldIdx + 1, newLine: newIdx + 1, text: a[oldIdx] });
    unchanged += 1;
  }

  return { lines, added, removed, unchanged, hasChanges: added > 0 || removed > 0 };
}

function buildRows(lines: DiffLine[], showAllContext: boolean): { rows: RenderRow[]; hasHiddenContext: boolean } {
  if (showAllContext) {
    return {
      rows: lines.map((line, index) => ({ type: 'line', line, key: `l-${index}` })),
      hasHiddenContext: false,
    };
  }

  const visible = new Uint8Array(lines.length);
  for (let i = 0; i < lines.length; i += 1) {
    if (lines[i].kind !== 'context') {
      const from = Math.max(0, i - CONTEXT_RADIUS);
      const to = Math.min(lines.length - 1, i + CONTEXT_RADIUS);
      for (let k = from; k <= to; k += 1) visible[k] = 1;
    }
  }

  const rows: RenderRow[] = [];
  let hasHiddenContext = false;
  let index = 0;
  while (index < lines.length) {
    if (visible[index]) {
      rows.push({ type: 'line', line: lines[index], key: `l-${index}` });
      index += 1;
    } else {
      const start = index;
      while (index < lines.length && !visible[index]) index += 1;
      const omitted = index - start;
      if (omitted <= 2) {
        for (let k = start; k < index; k += 1) {
          rows.push({ type: 'line', line: lines[k], key: `l-${k}` });
        }
      } else {
        hasHiddenContext = true;
        rows.push({ type: 'hunk', omitted, key: `h-${start}-${index}` });
      }
    }
  }
  return { rows, hasHiddenContext };
}

export function CodeDiffModal({
  open,
  title = '对比改动',
  fileName,
  before,
  after,
  onClose,
}: CodeDiffModalProps) {
  const [showAllContext, setShowAllContext] = useState(false);

  useEffect(() => {
    setShowAllContext(false);
  }, [open, fileName]);

  const diff = useMemo(() => (open ? computeLineDiff(before, after) : null), [open, before, after]);
  const lineEndingOnly = Boolean(open && diff && !diff.hasChanges && before !== after);
  const { rows, hasHiddenContext } = useMemo(
    () => (diff && diff.hasChanges ? buildRows(diff.lines, showAllContext) : { rows: [] as RenderRow[], hasHiddenContext: false }),
    [diff, showAllContext],
  );

  return (
    <Modal
      open={open}
      title={title}
      description={fileName}
      width="large"
      onClose={onClose}
      footer={(
        <button className="button button-secondary" type="button" onClick={onClose}>
          关闭
        </button>
      )}
    >
      {!diff || !diff.hasChanges ? (
        <div className="code-diff-empty" role="status">
          {lineEndingOnly ? (
            <>
              <strong>仅换行符差异（CRLF / LF），文本内容未变</strong>
              <p>当前草稿与基线文本逐行一致，仅行尾换行符格式不同。</p>
            </>
          ) : (
            <>
              <strong>无改动</strong>
              <p>当前草稿与基线内容完全一致。</p>
            </>
          )}
        </div>
      ) : (
        <div className="code-diff-container">
          <div className="code-diff-summary">
            <div className="code-diff-stats">
              {fileName ? <span className="code-diff-file mono">{fileName}</span> : null}
              <span className="code-diff-stat code-diff-stat-add">+{diff.added} 行新增</span>
              <span className="code-diff-stat code-diff-stat-del">-{diff.removed} 行删除</span>
              <span className="code-diff-stat code-diff-stat-ctx">{diff.unchanged} 行未变</span>
            </div>
            {hasHiddenContext || showAllContext ? (
              <button
                type="button"
                className="button button-secondary btn-compact"
                onClick={() => setShowAllContext((value) => !value)}
              >
                {showAllContext ? '仅看改动及上下文' : '展开全部上下文'}
              </button>
            ) : null}
          </div>
          <div className="code-diff-scroll">
            <table className="code-diff-table" aria-label="代码差异对比">
              <thead className="visually-hidden">
                <tr>
                  <th>原行号</th>
                  <th>新行号</th>
                  <th>变更</th>
                  <th>内容</th>
                </tr>
              </thead>
              <tbody>
                {rows.map((row) => {
                  if (row.type === 'hunk') {
                    return (
                      <tr key={row.key} className="code-diff-row-hunk">
                        <td colSpan={4}>省略 {row.omitted} 行未改动内容</td>
                      </tr>
                    );
                  }
                  const { line } = row;
                  const sign = line.kind === 'add' ? '+' : line.kind === 'remove' ? '-' : ' ';
                  const rowClass = line.kind === 'add'
                    ? 'code-diff-row-add'
                    : line.kind === 'remove'
                      ? 'code-diff-row-del'
                      : 'code-diff-row-ctx';
                  return (
                    <tr key={row.key} className={rowClass}>
                      <td className="code-diff-ln">{line.oldLine ?? ''}</td>
                      <td className="code-diff-ln">{line.newLine ?? ''}</td>
                      <td className="code-diff-sign">{sign}</td>
                      <td className="code-diff-code">{line.text}</td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        </div>
      )}
    </Modal>
  );
}
