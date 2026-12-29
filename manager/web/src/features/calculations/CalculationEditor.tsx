import { forwardRef, useEffect, useImperativeHandle, useMemo, useRef, useState } from 'react';
import type { CalculationProblem } from '../../api/types';
import { CodeEditor } from '../../components/CodeEditor';

export interface CalculationEditorHandle {
  getValue(): string;
  insertText(value: string): void;
  focusProblem(problem: CalculationProblem): void;
}

interface Props {
  defaultValue: string;
  disabled?: boolean;
  problems?: CalculationProblem[];
  onDirty(): void;
  onSaveShortcut?: () => void;
}

interface EditorChunk {
  content: string;
  firstRule: number;
  lastRule: number;
}

const RULE_MARKER = '[[rules]]';
const RULES_PER_PAGE = 100;

const CalculationEditor = forwardRef<CalculationEditorHandle, Props>(function CalculationEditor(
  { defaultValue, disabled, problems, onDirty, onSaveShortcut },
  ref,
) {
  const editor = useRef<HTMLTextAreaElement | null>(null);
  const chunksRef = useRef(splitIntoChunks(defaultValue));
  const pendingLine = useRef<number | undefined>(undefined);
  const [chunks, setChunks] = useState(chunksRef.current);
  const [page, setPage] = useState(0);
  const [highlightLine, setHighlightLine] = useState<number | null>(null);
  const highlightLineRef = useRef<number | null>(null);
  highlightLineRef.current = highlightLine;
  const current = chunks[Math.min(page, chunks.length - 1)];
  const ruleCount = chunks.reduce((count, chunk) => count + Math.max(0, chunk.lastRule - chunk.firstRule + 1), 0);

  const chunkErrorLines = useMemo(() => {
    if (!problems || problems.length === 0) return [] as number[];
    const lines = new Set<number>();
    for (const problem of problems) {
      if (problem.ruleIndex && problem.ruleIndex > 0) {
        if (current.firstRule > 0 && problem.ruleIndex >= current.firstRule && problem.ruleIndex <= current.lastRule) {
          lines.add(findProblemLine(current, problem));
        }
      } else if (page === 0) {
        lines.add(1);
      }
    }
    return Array.from(lines).sort((a, b) => a - b);
  }, [current, page, problems]);

  const updateCurrent = (value: string) => {
    const next = chunksRef.current.map((chunk, index) => (index === page ? { ...chunk, content: value } : chunk));
    chunksRef.current = next;
    setChunks(next);
    setHighlightLine(null);
    onDirty();
  };

  useImperativeHandle(ref, () => ({
    getValue: () => chunksRef.current.map((chunk) => chunk.content).join(''),
    insertText(value) {
      const target = editor.current;
      if (!target || disabled) return;
      const start = target.selectionStart;
      const end = target.selectionEnd;
      updateCurrent(target.value.slice(0, start) + value + target.value.slice(end));
      window.requestAnimationFrame(() => {
        target.focus();
        target.setSelectionRange(start + value.length, start + value.length);
      });
    },
    focusProblem(problem) {
      const rule = problem.ruleIndex && problem.ruleIndex > 0 ? problem.ruleIndex : 1;
      const nextPage = problem.ruleIndex && problem.ruleIndex > 0
        ? Math.min(chunksRef.current.length - 1, Math.max(0, Math.floor((rule - 1) / RULES_PER_PAGE)))
        : 0;
      const targetChunk = chunksRef.current[nextPage];
      const line = targetChunk ? findProblemLine(targetChunk, problem) : 1;
      if (nextPage !== page) {
        pendingLine.current = line;
        setHighlightLine(null);
        setPage(nextPage);
      } else if (highlightLineRef.current !== line) {
        setHighlightLine(line);
      } else {
        setHighlightLine(null);
        window.requestAnimationFrame(() => setHighlightLine(line));
      }
    },
  }), [page, disabled, onDirty]);

  useEffect(() => {
    if (pendingLine.current === undefined) {
      setHighlightLine(null);
      return;
    }
    const line = pendingLine.current;
    pendingLine.current = undefined;
    setHighlightLine(line);
  }, [page]);

  return (
    <div className="calculation-editor-shell">
      <div className="calculation-editor-pagination">
        <div className="calculation-editor-title" title="仅渲染当前 100 条规则，保存时自动合并完整 TOML（支持 Ctrl+S 保存）">
          <strong>分段编辑</strong>
        </div>
        <div className="calculation-editor-page-controls">
          <button className="button button-secondary btn-compact" type="button" disabled={page === 0} onClick={() => setPage((value) => Math.max(0, value - 1))}>上一段</button>
          <label>
            <span className="visually-hidden">规则分段</span>
            <select value={page} onChange={(event) => setPage(Number(event.target.value))}>
              {chunks.map((chunk, index) => (
                <option key={`${chunk.firstRule}:${index}`} value={index}>
                  {chunk.firstRule ? `规则 ${chunk.firstRule}–${chunk.lastRule}` : '配置头'}
                </option>
              ))}
            </select>
          </label>
          <button className="button button-secondary btn-compact" type="button" disabled={page >= chunks.length - 1} onClick={() => setPage((value) => Math.min(chunks.length - 1, value + 1))}>下一段</button>
        </div>
        <small>共 {ruleCount.toLocaleString('zh-CN')} 条规则 · 第 {page + 1}/{chunks.length} 段</small>
      </div>
      <CodeEditor
        value={current.content}
        onChange={updateCurrent}
        disabled={disabled}
        ariaLabel={`中央计算 TOML 编辑器，${current.firstRule ? `规则 ${current.firstRule} 至 ${current.lastRule}` : '配置头'}`}
        highlightLine={highlightLine}
        errorLines={chunkErrorLines}
        textareaRef={editor}
        onSaveShortcut={onSaveShortcut}
        className="calculation-editor-code"
      />
    </div>
  );
});

function splitIntoChunks(value: string): EditorChunk[] {
  const starts: number[] = [];
  let cursor = 0;
  while (cursor < value.length) {
    const found = value.indexOf(RULE_MARKER, cursor);
    if (found < 0) break;
    starts.push(found);
    cursor = found + RULE_MARKER.length;
  }
  if (!starts.length) return [{ content: value, firstRule: 0, lastRule: 0 }];
  const prefix = value.slice(0, starts[0]);
  const rules = starts.map((start, index) => value.slice(start, starts[index + 1] ?? value.length));
  const chunks: EditorChunk[] = [];
  for (let offset = 0; offset < rules.length; offset += RULES_PER_PAGE) {
    const pageRules = rules.slice(offset, offset + RULES_PER_PAGE);
    chunks.push({ content: `${offset === 0 ? prefix : ''}${pageRules.join('')}`, firstRule: offset + 1, lastRule: offset + pageRules.length });
  }
  return chunks;
}

function countLineAt(content: string, offset: number): number {
  let line = 1;
  const bound = Math.min(offset, content.length);
  for (let i = 0; i < bound; i += 1) {
    if (content.charCodeAt(i) === 10) line += 1;
  }
  return line;
}

function findProblemLine(chunk: EditorChunk, problem: CalculationProblem): number {
  if (!problem.ruleIndex || problem.ruleIndex <= 0 || chunk.firstRule <= 0) return 1;
  const localIndex = Math.max(0, problem.ruleIndex - chunk.firstRule);
  let cursor = 0;
  let ruleOffset = 0;
  for (let index = 0; index <= localIndex; index += 1) {
    const found = chunk.content.indexOf(RULE_MARKER, cursor);
    if (found < 0) break;
    ruleOffset = found;
    cursor = found + RULE_MARKER.length;
  }
  if (problem.field) {
    const nextRuleOffset = chunk.content.indexOf(RULE_MARKER, ruleOffset + RULE_MARKER.length);
    const blockEnd = nextRuleOffset < 0 ? chunk.content.length : nextRuleOffset;
    const block = chunk.content.slice(ruleOffset, blockEnd);
    const escapedField = problem.field.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
    const fieldRegex = new RegExp(`^\\s*${escapedField}\\s*=`, 'im');
    const match = fieldRegex.exec(block);
    if (match) {
      return countLineAt(chunk.content, ruleOffset + match.index);
    }
  }
  return countLineAt(chunk.content, ruleOffset);
}

export default CalculationEditor;
