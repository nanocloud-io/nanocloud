import { needsYou, type NeedKind } from '../../backups';
import type { BackupOverview } from '../../types';
import { Button } from '../../ui/Button';
import { Section } from './Section';

const WORDS: Record<NeedKind, { text: string; color: string }> = {
  failing: { text: 'Backup failed', color: 'var(--nd-danger)' },
  stale: { text: 'Out of date', color: 'var(--nd-alert)' },
  none: { text: 'No backups', color: 'var(--nd-muted)' },
  unreachable: { text: 'Destination cannot be reached', color: 'var(--nd-alert)' },
};

// NeedsYouList is only what needs the person. When nothing does it is not on
// the page at all: an empty box saying all is well is not information.
export function NeedsYouList({ overview, onSchedule }: { overview: BackupOverview; onSchedule: (name: string) => void }) {
  const items = needsYou(overview);
  if (items.length === 0) return null;
  return (
    <Section title="Needs you">
      <ul style={{ listStyle: 'none', margin: 0, padding: 0 }}>
        {items.map((n, i) => (
          <li
            key={`${n.kind}:${n.name}`}
            style={{ padding: '10px 0', borderTop: i ? '1px solid var(--nd-line)' : 'none', display: 'grid', gap: 2 }}
          >
            <div style={{ display: 'flex', gap: 12, justifyContent: 'space-between', flexWrap: 'wrap' }}>
              <span style={{ fontWeight: 600, overflowWrap: 'anywhere', minWidth: 0 }}>{n.name}</span>
              <span style={{ fontSize: 12, color: WORDS[n.kind].color }}>{WORDS[n.kind].text}</span>
            </div>
            {n.kind === 'none' && (
              <div style={{ marginTop: 4 }}>
                <Button size="sm" onClick={() => onSchedule(n.name)} aria-label={`Set up a schedule for ${n.name}`}>
                  Set up a schedule
                </Button>
              </div>
            )}
            {n.reason && <div className="nd-card-text">{n.reason}</div>}
          </li>
        ))}
      </ul>
    </Section>
  );
}
