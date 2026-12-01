import { useId, type ReactNode } from 'react';
import { Card } from '../../ui/Card';

// Section is one titled card on the Backups page, named for a screen reader
// by its title.
export function Section({ title, children }: { title: string; children: ReactNode }) {
  const id = useId();
  return (
    <Card aria-labelledby={id} style={{ maxWidth: 960 }}>
      <h2 id={id} className="nd-card-title">
        {title}
      </h2>
      <div style={{ marginTop: 'var(--nd-space-3)' }}>{children}</div>
    </Card>
  );
}
