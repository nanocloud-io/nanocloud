import { protectionWord, spaceWords } from '../../backups';
import type { BackupDestination } from '../../types';
import { Section } from './Section';

// DestinationList is where backups can go, each with how far it protects in
// words, how much room it has and, if it cannot be used, why. Deleting a
// destination never deletes its backups, and nothing here does either.
export function DestinationList({ destinations }: { destinations: BackupDestination[] }) {
  return (
    <Section title="Destinations">
      <ul style={{ listStyle: 'none', margin: 0, padding: 0 }}>
        {destinations.map((d, i) => (
          <li key={d.name} style={{ padding: '10px 0', borderTop: i ? '1px solid var(--nd-line)' : 'none', display: 'grid', gap: 2 }}>
            <div style={{ display: 'flex', gap: 12, justifyContent: 'space-between', flexWrap: 'wrap' }}>
              <span style={{ fontWeight: 600 }}>{d.name}</span>
              <span style={{ fontSize: 13 }}>{protectionWord(d.level)}</span>
            </div>
            <div className="nd-card-text" style={{ fontFamily: 'var(--nd-font-mono)', overflowWrap: 'anywhere' }}>
              {d.path}
            </div>
            <div className="nd-card-text" style={{ fontVariantNumeric: 'tabular-nums' }}>
              {spaceWords(d)}
            </div>
            <div className="nd-card-text">{d.used_by.length > 0 ? `Used by ${d.used_by.join(', ')}` : 'Not used by any schedule'}</div>
            {d.problem && (
              <div role="status" style={{ fontSize: 13, color: 'var(--nd-alert)' }}>
                {d.problem}
              </div>
            )}
          </li>
        ))}
      </ul>
    </Section>
  );
}
