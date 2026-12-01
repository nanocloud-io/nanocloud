import { useState } from 'react';
import type { BackupOverview } from '../../types';
import { Button } from '../../ui/Button';
import { PolicyDialog } from './PolicyDialog';

const KEY = (name: string) => `nanocloud.backup-nudge.${name}`;

// Storage is a convenience: it can be off (private windows) or full, and
// then a dismissal simply lasts for this visit.
function dismissedBefore(name: string): boolean {
  try {
    return localStorage.getItem(KEY(name)) === 'dismissed';
  } catch {
    return false;
  }
}

function remember(name: string) {
  try {
    localStorage.setItem(KEY(name), 'dismissed');
  } catch {
    // Not remembered; the state below still hides it for now.
  }
}

// BackupNudge is one line on the dashboard, shown while a database has no
// schedule and no backup: it says so and offers the usual one. Dismissing it
// is remembered, per database, in this browser only.
export function BackupNudge({ overview, onChanged }: { overview: BackupOverview | null; onChanged: () => void }) {
  const [hidden, setHidden] = useState<string[]>([]);
  const [scheduling, setScheduling] = useState(false);
  const target = overview?.subjects.find(
    s =>
      s.kind === 'service' &&
      s.backupable &&
      !s.deleted &&
      !s.policy &&
      s.health === 'none' &&
      !hidden.includes(s.name) &&
      !dismissedBefore(s.name),
  );
  if (!overview || !target) return null;

  return (
    <>
      <div
        role="status"
        style={{
          display: 'flex',
          alignItems: 'center',
          gap: 12,
          flexWrap: 'wrap',
          margin: '0 0 16px',
          padding: '10px 14px',
          border: '1px solid var(--nd-line)',
          borderRadius: 12,
          background: 'var(--nd-surface)',
          fontSize: 14,
        }}
      >
        <span>{target.name} has no backups.</span>
        <Button size="sm" onClick={() => setScheduling(true)}>
          Back it up nightly
        </Button>
        <span style={{ marginLeft: 'auto' }}>
          <Button
            size="sm"
            variant="quiet"
            onClick={() => {
              remember(target.name);
              setHidden(h => [...h, target.name]);
            }}
          >
            Dismiss
          </Button>
        </span>
      </div>
      {scheduling && (
        <PolicyDialog
          subjects={[{ kind: 'service', name: target.name }]}
          destinations={overview.destinations}
          onClose={() => setScheduling(false)}
          onSaved={onChanged}
        />
      )}
    </>
  );
}
