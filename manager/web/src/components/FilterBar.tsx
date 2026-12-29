import { useEffect, useRef, type FormEvent, type ReactNode } from 'react';
import { Search, X } from 'lucide-react';
import { hasAnyOverlay } from './overlayStack';

export interface FilterBarProps {
  searchValue: string;
  onSearchChange: (value: string) => void;
  searchPlaceholder?: string;
  searchAriaLabel?: string;
  onSubmit?: () => void;
  enableSlashShortcut?: boolean;
  children?: ReactNode;
  actions?: ReactNode;
  className?: string;
}

function isEditableElement(target: EventTarget | null): boolean {
  if (!(target instanceof HTMLElement)) return false;
  const tag = target.tagName;
  if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT') return true;
  if (target.isContentEditable) return true;
  return Boolean(target.closest('[contenteditable="true"], [contenteditable=""]'));
}

export function FilterBar({
  searchValue,
  onSearchChange,
  searchPlaceholder = '搜索…',
  searchAriaLabel,
  onSubmit,
  enableSlashShortcut = true,
  children,
  actions,
  className = '',
}: FilterBarProps) {
  const inputRef = useRef<HTMLInputElement>(null);

  useEffect(() => {
    if (!enableSlashShortcut) return;
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key !== '/' || event.ctrlKey || event.metaKey || event.altKey) return;
      if (event.defaultPrevented || hasAnyOverlay()) return;
      if (isEditableElement(event.target) || isEditableElement(document.activeElement)) return;
      const input = inputRef.current;
      if (!input || input.disabled || input.closest('[hidden], [inert], [aria-hidden="true"]')) return;
      event.preventDefault();
      input.focus();
      input.select();
    };
    document.addEventListener('keydown', onKeyDown);
    return () => document.removeEventListener('keydown', onKeyDown);
  }, [enableSlashShortcut]);

  const handleSubmit = (event: FormEvent) => {
    event.preventDefault();
    onSubmit?.();
  };

  const content = (
    <>
      <div className={`filter-bar-search${onSubmit ? ' has-submit' : ''}`}>
        <Search aria-hidden="true" size={15} className="filter-bar-icon" />
        <input
          ref={inputRef}
          type="text"
          className="filter-bar-input"
          value={searchValue}
          placeholder={searchPlaceholder}
          aria-label={searchAriaLabel ?? searchPlaceholder}
          onChange={(event) => onSearchChange(event.target.value)}
        />
        {searchValue ? (
          <button
            type="button"
            className="filter-bar-clear"
            aria-label="清除搜索"
            title="清除搜索"
            onClick={() => {
              onSearchChange('');
              inputRef.current?.focus();
            }}
          >
            <X aria-hidden="true" size={14} />
          </button>
        ) : enableSlashShortcut ? (
          <kbd className="filter-bar-kbd" aria-hidden="true">/</kbd>
        ) : null}
        {onSubmit ? (
          <button type="submit" className="filter-bar-submit">
            搜索
          </button>
        ) : null}
      </div>
      {children ? <div className="filter-bar-fields">{children}</div> : null}
      {actions ? <div className="filter-bar-actions">{actions}</div> : null}
    </>
  );

  const rootClassName = `filter-bar${className ? ` ${className}` : ''}`;

  if (onSubmit) {
    return (
      <form className={rootClassName} onSubmit={handleSubmit}>
        {content}
      </form>
    );
  }

  return <div className={rootClassName}>{content}</div>;
}
