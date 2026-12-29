import { useCallback, useEffect, useMemo, useRef, type KeyboardEvent, type RefObject } from 'react';

export interface CodeEditorProps {
  value: string;
  onChange?: (value: string) => void;
  readOnly?: boolean;
  disabled?: boolean;
  ariaLabel: string;
  placeholder?: string;
  rows?: number;
  minHeight?: number;
  highlightLine?: number | null;
  highlightTrigger?: number;
  errorLines?: number[];
  textareaRef?: RefObject<HTMLTextAreaElement | null>;
  onSaveShortcut?: () => void;
  className?: string;
}

const LINE_HEIGHT_PX = 21;
const PADDING_TOP_PX = 10;

function countLines(text: string): number {
  let count = 1;
  for (let i = 0; i < text.length; i += 1) {
    if (text.charCodeAt(i) === 10) count += 1;
  }
  return count;
}

function lineBounds(text: string, lineNumber: number): { start: number; end: number } {
  if (lineNumber <= 1) {
    const firstBreak = text.indexOf('\n');
    return { start: 0, end: firstBreak < 0 ? text.length : firstBreak };
  }
  let currentLine = 1;
  let start = 0;
  for (let i = 0; i < text.length; i += 1) {
    if (text.charCodeAt(i) === 10) {
      currentLine += 1;
      if (currentLine === lineNumber) {
        start = i + 1;
        const nextBreak = text.indexOf('\n', start);
        return { start, end: nextBreak < 0 ? text.length : nextBreak };
      }
    }
  }
  return { start: text.length, end: text.length };
}

export function CodeEditor({
  value,
  onChange,
  readOnly = false,
  disabled = false,
  ariaLabel,
  placeholder,
  rows,
  minHeight,
  highlightLine = null,
  highlightTrigger,
  errorLines,
  textareaRef,
  onSaveShortcut,
  className = '',
}: CodeEditorProps) {
  const internalRef = useRef<HTMLTextAreaElement | null>(null);
  const gutterRef = useRef<HTMLDivElement | null>(null);
  const highlightLayerRef = useRef<HTMLDivElement | null>(null);
  const valueRef = useRef(value);
  valueRef.current = value;
  const disabledRef = useRef(disabled);
  disabledRef.current = disabled;

  const setTextareaRef = useCallback((node: HTMLTextAreaElement | null) => {
    internalRef.current = node;
    if (textareaRef) {
      (textareaRef as { current: HTMLTextAreaElement | null }).current = node;
    }
  }, [textareaRef]);

  const lineCount = useMemo(() => countLines(value), [value]);

  const normalizedErrorLines = useMemo(() => {
    if (!errorLines || errorLines.length === 0) return [] as number[];
    const unique = new Set<number>();
    for (const line of errorLines) {
      if (Number.isInteger(line) && line >= 1 && line <= lineCount) unique.add(line);
    }
    return Array.from(unique).sort((a, b) => a - b);
  }, [errorLines, lineCount]);

  const errorLineSet = useMemo(() => new Set(normalizedErrorLines), [normalizedErrorLines]);

  const activeHighlightLine = highlightLine !== null && highlightLine !== undefined && Number.isInteger(highlightLine) && highlightLine >= 1 && highlightLine <= lineCount
    ? highlightLine
    : null;

  const syncScrollPositions = useCallback((scrollTop: number) => {
    if (gutterRef.current) gutterRef.current.scrollTop = scrollTop;
    if (highlightLayerRef.current) {
      highlightLayerRef.current.style.transform = `translateY(${-scrollTop}px)`;
    }
  }, []);

  useEffect(() => {
    if (highlightLine === null || highlightLine === undefined || !Number.isInteger(highlightLine) || highlightLine < 1) return;
    const total = countLines(valueRef.current);
    if (highlightLine > total) return;
    const textarea = internalRef.current;
    if (!textarea) return;
    const targetTop = Math.max(0, (highlightLine - 4) * LINE_HEIGHT_PX);
    textarea.scrollTop = targetTop;
    const clampedTop = textarea.scrollTop;
    syncScrollPositions(clampedTop);
    if (!disabledRef.current) {
      const { start, end } = lineBounds(valueRef.current, highlightLine);
      textarea.focus({ preventScroll: true });
      textarea.setSelectionRange(start, end);
      if (textarea.scrollTop !== clampedTop) {
        syncScrollPositions(textarea.scrollTop);
      }
    }
  }, [highlightLine, highlightTrigger, syncScrollPositions]);

  const handleKeyDown = (event: KeyboardEvent<HTMLTextAreaElement>) => {
    if (onSaveShortcut && (event.ctrlKey || event.metaKey) && event.key.toLowerCase() === 's') {
      event.preventDefault();
      onSaveShortcut();
    }
  };

  const gutterDigits = Math.max(2, String(lineCount).length);
  const gutterItems = useMemo(() => {
    const items: number[] = [];
    for (let line = 1; line <= lineCount; line += 1) items.push(line);
    return items;
  }, [lineCount]);

  return (
    <div
      className={`code-editor${disabled ? ' is-disabled' : ''}${readOnly ? ' is-readonly' : ''}${className ? ` ${className}` : ''}`}
      style={minHeight ? { minHeight } : undefined}
    >
      <div
        className="code-editor-gutter-shell"
        aria-hidden="true"
        style={{ width: `${Math.max(44, gutterDigits * 9 + 18)}px` }}
      >
        <div ref={gutterRef} className="code-editor-gutter">
          {gutterItems.map((line) => {
            const isError = errorLineSet.has(line);
            const isHighlighted = activeHighlightLine === line;
            const lineClass = `code-editor-line-num${isError ? ' is-error' : ''}${isHighlighted ? ' is-highlighted' : ''}`;
            return (
              <div key={line} className={lineClass} data-line={line}>
                {line}
              </div>
            );
          })}
        </div>
      </div>
      <div className="code-editor-main">
        <div className="code-editor-highlights" aria-hidden="true">
          <div ref={highlightLayerRef} className="code-editor-highlights-inner">
            {normalizedErrorLines.map((line) => (
              <div
                key={`err-${line}`}
                className="code-editor-line-error"
                style={{ top: `${PADDING_TOP_PX + (line - 1) * LINE_HEIGHT_PX}px` }}
              />
            ))}
            {activeHighlightLine !== null ? (
              <div
                className="code-editor-line-highlight"
                style={{ top: `${PADDING_TOP_PX + (activeHighlightLine - 1) * LINE_HEIGHT_PX}px` }}
              />
            ) : null}
          </div>
        </div>
        <textarea
          ref={setTextareaRef}
          className="code-editor-input"
          aria-label={ariaLabel}
          value={value}
          readOnly={readOnly}
          disabled={disabled}
          placeholder={placeholder}
          rows={rows}
          spellCheck={false}
          autoCapitalize="off"
          autoCorrect="off"
          style={minHeight ? { minHeight } : undefined}
          onChange={(event) => onChange?.(event.target.value)}
          onScroll={(event) => syncScrollPositions(event.currentTarget.scrollTop)}
          onKeyDown={handleKeyDown}
        />
      </div>
    </div>
  );
}
