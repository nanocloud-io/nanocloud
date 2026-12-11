import type { ReactNode } from 'react';

// Step is one numbered line of a checklist: a circle holding its number, or a
// tick once it is done, beside a title and a few words under it.
export function Step({ n, done, title, children }: { n: number; done: boolean; title: string; children: ReactNode }) {
  return (
    <li style={{ display: 'grid', gridTemplateColumns: '28px 1fr', gap: 'var(--nd-space-3)', alignItems: 'start' }}>
      <span
        aria-hidden="true"
        style={{
          width: 28,
          height: 28,
          borderRadius: '50%',
          display: 'grid',
          placeItems: 'center',
          fontSize: 'var(--nd-text-sm)',
          fontWeight: 600,
          border: `1px solid ${done ? 'var(--nd-ready-line)' : 'var(--nd-line)'}`,
          background: done ? 'var(--nd-ready-bg)' : 'transparent',
          color: done ? 'var(--nd-ready)' : 'var(--nd-muted)',
        }}
      >
        {done ? '✓' : n}
      </span>
      <div>
        <div style={{ fontWeight: 600, fontSize: 'var(--nd-text-md)' }}>
          {title}
          {done && <span className="nd-sr-only"> (done)</span>}
        </div>
        <div className="nd-card-text">{children}</div>
      </div>
    </li>
  );
}
