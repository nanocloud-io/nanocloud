import { protectionWord, spaceWords } from '../../backups';
import type { BackupDestination, BackupTestResult } from '../../types';
import { Button } from '../../ui/Button';
import { Section } from './Section';

interface DestinationListProps {
  destinations: BackupDestination[];
  // What a test or a refused removal just said, by destination name.
  notes: Record<string, { text: string; ok: boolean }>;
  onAdd: () => void;
  onTest: (d: BackupDestination) => void;
  onEdit: (d: BackupDestination) => void;
  onRemove: (d: BackupDestination) => void;
  // The name of a destination being tested now.
  testing?: string | null;
}

// resultNote words what a test found, for the line under a destination.
export function resultNote(r: BackupTestResult): { text: string; ok: boolean } {
  return r.ok ? { text: `Test passed: ${r.level_word}.`, ok: true } : { text: r.message.split('\n')[0], ok: false };
}

// DestinationList is where backups can go, each with how far it protects in
// words, how much room it has and, if it cannot be used, why. Removing one
// never deletes the backups in it.
export function DestinationList({ destinations, notes, onAdd, onTest, onEdit, onRemove, testing }: DestinationListProps) {
  return (
    <Section
      title="Destinations"
      action={
        <Button size="sm" variant={destinations.length === 0 ? 'primary' : 'secondary'} onClick={onAdd}>
          Add destination
        </Button>
      }
    >
      <ul style={{ listStyle: 'none', margin: 0, padding: 0 }}>
        {destinations.map((d, i) => {
          const note = notes[d.name];
          const builtIn = d.name === 'this-disk';
          return (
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
              {note && (
                <div role="status" style={{ fontSize: 13, color: note.ok ? 'var(--nd-text-2)' : 'var(--nd-alert)' }}>
                  {note.text}
                </div>
              )}
              <div style={{ display: 'flex', gap: 8, marginTop: 6, flexWrap: 'wrap' }}>
                <Button size="sm" onClick={() => onTest(d)} busy={testing === d.name} aria-label={`Test ${d.name}`}>
                  Test
                </Button>
                {!builtIn && (
                  <Button size="sm" onClick={() => onEdit(d)} aria-label={`Edit ${d.name}`}>
                    Edit
                  </Button>
                )}
                {!builtIn && (
                  <Button size="sm" variant="quiet" onClick={() => onRemove(d)} aria-label={`Remove ${d.name}`}>
                    Remove
                  </Button>
                )}
              </div>
            </li>
          );
        })}
      </ul>
    </Section>
  );
}
