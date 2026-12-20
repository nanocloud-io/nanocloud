import { useId, type ReactNode } from 'react';
import { Card } from '../../ui/Card';

// Section is one titled card on the Backups page, named for a screen reader
// by its title.
export function Section({ title, action, children }: { title: string; action?: ReactNode; children: ReactNode }) {
  const id = useId();
  return (
    <Card aria-labelledby={id} style={{ maxWidth: 960 }}>
      <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 12, flexWrap: 'wrap' }}>
        <h2 id={id} className="nd-card-title">
          {title}
        </h2>
        {action}
      </div>
      <div style={{ marginTop: 'var(--nd-space-3)' }}>{children}</div>
    </Card>
  );
}
