import { useEffect, useState, type FormEvent } from 'react';
import { ChevronLeft, ChevronRight } from 'lucide-react';
import { formatNumber } from '../lib/format';

const DEFAULT_PAGE_SIZES = [50, 100, 200] as const;

interface PaginationProps {
  page: number;
  pageSize: number;
  total: number;
  onPageChange: (page: number) => void;
  onPageSizeChange?: (pageSize: number) => void;
  pageSizeOptions?: readonly number[];
}

export function Pagination({
  page,
  pageSize,
  total,
  onPageChange,
  onPageSizeChange,
  pageSizeOptions = DEFAULT_PAGE_SIZES,
}: PaginationProps) {
  const safePageSize = Math.max(1, pageSize);
  const pages = Math.max(1, Math.ceil(total / safePageSize));
  const displayPage = Math.min(pages, Math.max(1, page));
  const [jumpInput, setJumpInput] = useState(String(displayPage));

  useEffect(() => {
    setJumpInput(String(displayPage));
  }, [displayPage]);

  const handleJump = (event: FormEvent) => {
    event.preventDefault();
    const parsed = Number.parseInt(jumpInput.trim(), 10);
    if (!Number.isFinite(parsed)) {
      setJumpInput(String(displayPage));
      return;
    }
    const clamped = Math.min(pages, Math.max(1, parsed));
    setJumpInput(String(clamped));
    if (clamped !== page) {
      onPageChange(clamped);
    }
  };

  return (
    <div className="pagination">
      <div className="pagination-summary">
        <span>第 {formatNumber(displayPage)} / {formatNumber(pages)} 页（共 {formatNumber(total)} 条）</span>
        {onPageSizeChange ? (
          <label className="pagination-size">
            <span>每页</span>
            <select
              aria-label="每页条数"
              value={safePageSize}
              onChange={(event) => onPageSizeChange(Number(event.target.value))}
            >
              {pageSizeOptions.map((size) => (
                <option key={size} value={size}>{size} 条</option>
              ))}
            </select>
          </label>
        ) : null}
      </div>

      <div className="pagination-controls">
        <div className="pagination-buttons">
          <button
            type="button"
            className="icon-button pagination-button"
            aria-label="上一页"
            disabled={displayPage <= 1}
            onClick={() => onPageChange(Math.max(1, displayPage - 1))}
          >
            <ChevronLeft aria-hidden="true" size={17} />
          </button>
          <span className="current-page">{displayPage}</span>
          <button
            type="button"
            className="icon-button pagination-button"
            aria-label="下一页"
            disabled={displayPage >= pages}
            onClick={() => onPageChange(Math.min(pages, displayPage + 1))}
          >
            <ChevronRight aria-hidden="true" size={17} />
          </button>
        </div>

        {pages > 1 ? (
          <form className="pagination-jump" onSubmit={handleJump}>
            <label>
              <span>跳至</span>
              <input
                type="number"
                aria-label="跳转页码"
                min={1}
                max={pages}
                value={jumpInput}
                onChange={(event) => setJumpInput(event.target.value)}
              />
            </label>
            <button type="submit" className="button button-small button-secondary">跳转</button>
          </form>
        ) : null}
      </div>
    </div>
  );
}
