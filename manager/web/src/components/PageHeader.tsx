import type { ReactNode } from 'react';

export function PageHeader({
  title,
  code,
  description,
  actions,
}: {
  title: string;
  code?: string;
  description?: string;
  actions?: ReactNode;
}) {
  return (
    <div className="page-header">
      <div>
        <div className="page-title-row">
          <h1>{title}</h1>
          {code ? <span className="page-code" aria-hidden="true">{code}</span> : null}
        </div>
        {description ? <p>{description}</p> : null}
      </div>
      {actions ? <div className="page-actions">{actions}</div> : null}
    </div>
  );
}
