interface RestoreProgressProps {
  job: { steps: string[]; step?: string; mode?: 'replace' | 'copy' | 'undo' };
}

const HEADING = { replace: 'Restoring the database', copy: 'Opening a copy', undo: 'Undoing the restore' } as const;

// What each step reads as before it is done, and once it is.
const WORDS: Record<string, [string, string]> = {
  fetch: ['Checking the backup (signature and checksums)', 'Checked the backup (signature and checksums)'],
  before: ['Backing up the database as it is now', 'Backed up the database as it is now'],
};

// RestoreProgress is the steps of a restore: what is done, what is happening
// now, what is waiting. The marks are for the eye; each state is also said.
export function RestoreProgress({ job }: RestoreProgressProps) {
  const mode = job.mode ?? 'replace';
  const at = job.step ? job.steps.indexOf(job.step) : -1;
  const label = (step: string, done: boolean) =>
    step === 'restore' ? (mode === 'copy' ? 'Restoring into a copy' : 'Restoring') : (WORDS[step]?.[done ? 1 : 0] ?? step);
  const rows = [...job.steps.map((step, i) => ({ text: label(step, i < at), i })), { text: 'Done', i: job.steps.length }];

  return (
    <div
      role="status"
      aria-label="Restore in progress"
      style={{ padding: '12px 14px', border: '1px solid var(--nd-line)', borderRadius: 12, background: 'var(--nd-surface)' }}
    >
      <h3 style={{ margin: '0 0 8px', fontSize: 14, fontWeight: 600 }}>{HEADING[mode]}</h3>
      <ol style={{ listStyle: 'none', margin: 0, padding: 0, display: 'grid', gap: 4 }}>
        {rows.map(r => {
          const state = r.i < at ? 'done' : r.i === at ? 'now' : 'waiting';
          return (
            <li
              key={r.i}
              data-state={state}
              style={{ display: 'flex', gap: 8, fontSize: 13.5, color: state === 'waiting' ? 'var(--nd-muted)' : 'var(--nd-text)' }}
            >
              <span aria-hidden="true" style={{ width: 14, color: state === 'now' ? 'var(--nd-warn)' : undefined }}>
                {state === 'done' ? '✓' : state === 'now' ? '●' : '○'}
              </span>
              <span>
                {r.text}
                <span className="nd-sr-only"> ({state})</span>
              </span>
            </li>
          );
        })}
      </ol>
    </div>
  );
}
