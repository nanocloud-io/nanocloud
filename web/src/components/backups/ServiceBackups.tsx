import { useCallback, useEffect, useState } from 'react';
import { backUpNow, cancelBackupJob, dropRestoredCopy, fetchBackupsOf, pauseBackupPolicy, undoRestoreBackup } from '../../api';
import { chipInputOf, describeBackup, formatAbsolute, idUnix, roughCount, stepSentence, undoOffered, whereWords } from '../../backups';
import { formatBytes } from '../../design';
import type { BackupItem, BackupList as BackupListData, BackupOverview, BackupRestoreStarted, BackupSubject } from '../../types';
import { Button } from '../../ui/Button';
import { useConfirm } from '../../ui/ConfirmDialog';
import { CopyField } from '../../ui/CopyField';
import { FactList } from '../settings/common';
import { BackupChip } from './BackupChip';
import { BackupList } from './BackupList';
import { PolicyDialog } from './PolicyDialog';
import { RestoreDialog } from './RestoreDialog';
import { RestoreProgress } from './RestoreProgress';
import { Section } from './Section';

interface ServiceBackupsProps {
  subject: BackupSubject;
  overview: BackupOverview;
  // Called after anything that changes what the daemon holds.
  onChanged: () => void;
}

const messageOf = (e: unknown) => (e instanceof Error ? e.message : String(e));

// ServiceBackups is a service's Backups tab: the last good backup and how it
// was checked, the schedule, what is happening now, and every backup kept.
export function ServiceBackups({ subject, overview, onChanged }: ServiceBackupsProps) {
  const [data, setData] = useState<BackupListData | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [scheduling, setScheduling] = useState(false);
  const [restoring, setRestoring] = useState<{ backup: BackupItem; mode: 'replace' | 'copy' } | null>(null);
  // Copies a restore opened, with what to run to bring a table across. The
  // daemon does not list them, so only the ones opened in this visit are here.
  const [copies, setCopies] = useState<{ db: string; copyBack?: string; connect?: string }[]>([]);
  const [confirm, confirmDialog] = useConfirm();
  const name = subject.name;

  const reload = useCallback(() => {
    fetchBackupsOf('service', name).then(
      d => {
        setData(d);
        setError(null);
      },
      e => setError(messageOf(e)),
    );
  }, [name]);
  // Read again whenever the overview says something about this subject moved.
  useEffect(reload, [reload, subject.last_ok_id, subject.busy, subject.policy?.paused]);

  async function act(run: () => Promise<unknown>) {
    setBusy(true);
    setError(null);
    try {
      await run();
      onChanged();
      reload();
    } catch (e) {
      setError(messageOf(e));
    } finally {
      setBusy(false);
    }
  }

  const job = subject.job && (subject.job.state === 'queued' || subject.job.state === 'running') ? subject.job : null;
  const nowUnix = Math.floor(Date.now() / 1000);
  const undo = !job && data && undoOffered(data.undo, subject.last_ok_unix, nowUnix) ? data.undo : null;

  function started(r: BackupRestoreStarted, mode: 'replace' | 'copy') {
    if (mode === 'copy' && r.copy) setCopies(c => [...c, { db: r.copy!, copyBack: r.copy_back, connect: r.connect }]);
    onChanged();
    reload();
  }

  async function undoIt() {
    const ok = await confirm({
      title: 'Undo the restore?',
      body: 'The database is put back as it was before the restore. This is a restore too, so what is there now is backed up first.',
      confirmLabel: 'Undo restore',
      tone: 'primary',
    });
    if (ok) await act(() => undoRestoreBackup(name));
  }

  async function dropCopy(db: string) {
    const ok = await confirm({
      title: `Delete the copy ${db}?`,
      body: 'Only the copy is deleted. The live database is not touched.',
      confirmLabel: 'Delete the copy',
    });
    if (!ok) return;
    await act(() => dropRestoredCopy(name, db));
    setCopies(c => c.filter(x => x.db !== db));
  }
  const view = describeBackup(chipInputOf(subject, overview.destinations));
  const last = subject.last_good;
  const policy = subject.policy;
  const newest = data?.backups.find(b => b.trusted && (b.includes || b.excludes));

  const counted = last?.verify?.counts ?? last?.counts;
  const check = !last
    ? null
    : last.verify?.result === 'verified'
      ? `Verified: restored into a scratch copy${counted ? `, ${counted.tables} tables, about ${roughCount(counted.rows_estimate)} rows` : ''}`
      : last.verify?.result === 'not_verified'
        ? `Not verified: the test restore was skipped${last.verify.reason ? `, ${last.verify.reason}` : ''}`
        : last.verify?.result === 'failed'
          ? `Check failed${last.verify.reason ? `: ${last.verify.reason}` : ''}`
          : 'Not checked yet';

  return (
    <div style={{ display: 'grid', gridTemplateColumns: 'minmax(0, 1fr)', gap: 'var(--nd-space-4)' }}>
      {job && job.action === 'restore' && <RestoreProgress job={job} />}
      {job && job.action !== 'restore' && (
        <div
          role="status"
          aria-label="Backup in progress"
          style={{
            display: 'flex',
            alignItems: 'center',
            gap: 12,
            flexWrap: 'wrap',
            padding: '10px 14px',
            border: '1px solid var(--nd-line)',
            borderRadius: 12,
            background: 'var(--nd-surface)',
          }}
        >
          <BackupChip state={view.state} text={view.text} title={view.title} />
          {job.step && <span className="nd-card-text">{stepSentence(job.step)}</span>}
          <span style={{ marginLeft: 'auto' }}>
            <Button size="sm" onClick={() => void act(() => cancelBackupJob(job.id))} disabled={busy}>
              Cancel
            </Button>
          </span>
        </div>
      )}

      {undo && (
        <div
          role="status"
          aria-label="Restore done"
          style={{
            display: 'flex',
            alignItems: 'center',
            gap: 12,
            flexWrap: 'wrap',
            padding: '10px 14px',
            border: '1px solid var(--nd-line)',
            borderRadius: 12,
            background: 'var(--nd-surface)',
          }}
        >
          <span>
            Restored from {formatAbsolute(data!.backups.find(b => b.id === undo.restored_id)?.started_unix ?? idUnix(undo.restored_id))} at{' '}
            {formatAbsolute(undo.at_unix)}. Not right?
          </span>
          <span style={{ marginLeft: 'auto' }}>
            <Button size="sm" onClick={() => void undoIt()} disabled={busy}>
              Undo restore
            </Button>
          </span>
        </div>
      )}

      {!job &&
        copies.map(c => (
          <Section key={c.db} title={`A copy is open: ${c.db}`}>
            <div style={{ display: 'grid', gap: 'var(--nd-space-3)' }}>
              <p className="nd-card-text" style={{ margin: 0 }}>
                The backup is restored into {c.db}, beside the live database. Nothing was replaced.
              </p>
              {c.connect && <CopyField label="Connect to the copy" value={c.connect} />}
              {c.copyBack && <CopyField label="Bring a table across" value={c.copyBack} />}
              <p className="nd-card-text" style={{ margin: 0 }}>
                The tools ask for the password, which is on the Access tab. It is not in the command, so it does not land in your shell
                history.
              </p>
              <div>
                <Button size="sm" onClick={() => void dropCopy(c.db)} disabled={busy}>
                  Delete the copy
                </Button>
              </div>
            </div>
          </Section>
        ))}

      <Section title="Last backup">
        <FactList
          facts={[
            [
              'Last good backup',
              last
                ? `${formatAbsolute(last.started_unix ?? subject.last_ok_unix)}${last.bytes ? ` · ${formatBytes(last.bytes)}` : ''}`
                : 'None yet',
            ],
            ...(check ? ([['Check', check]] as [string, string][]) : []),
            ['Where', whereWords(subject, overview.destinations)],
            ['Schedule', policy ? `${policy.sentence}${policy.paused ? ' (paused)' : ''}` : 'None'],
          ]}
        />
        <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap', marginTop: 'var(--nd-space-4)' }}>
          <Button variant="primary" onClick={() => void act(() => backUpNow('service', name))} disabled={busy || subject.busy}>
            Back up now
          </Button>
          {policy ? (
            <>
              <Button onClick={() => setScheduling(true)}>Edit schedule</Button>
              <Button onClick={() => void act(() => pauseBackupPolicy('service', name, !policy.paused))} disabled={busy}>
                {policy.paused ? 'Resume' : 'Pause'}
              </Button>
            </>
          ) : (
            <Button onClick={() => setScheduling(true)}>Set up a schedule</Button>
          )}
        </div>
        {error && (
          <div role="alert" className="nd-field-error" style={{ marginTop: 'var(--nd-space-3)' }}>
            {error}
          </div>
        )}
      </Section>

      {data && (
        <Section title={`Backups (${data.backups.length})`}>
          {data.unreachable.length > 0 && (
            <p className="nd-card-text" style={{ color: 'var(--nd-alert)', marginTop: 0 }}>
              Could not read {data.unreachable.join(', ')}.
            </p>
          )}
          {data.truncated && <p className="nd-card-text">Only the newest are listed.</p>}
          {data.backups.length === 0 ? (
            <p className="nd-card-text">No backups of {name} yet.</p>
          ) : (
            <BackupList backups={data.backups} onRestore={(backup, mode) => setRestoring({ backup, mode })} />
          )}
        </Section>
      )}

      {newest && (
        <details className="nd-card" style={{ maxWidth: 960 }}>
          <summary style={{ cursor: 'pointer', fontWeight: 600 }}>What's in this backup</summary>
          <div style={{ display: 'grid', gap: 'var(--nd-space-2)', marginTop: 'var(--nd-space-3)' }}>
            {newest.includes && (
              <p className="nd-card-text" style={{ margin: 0 }}>
                {newest.includes}
              </p>
            )}
            {newest.excludes && (
              <p className="nd-card-text" style={{ margin: 0 }}>
                {newest.excludes}
              </p>
            )}
          </div>
        </details>
      )}

      {confirmDialog}
      {restoring && (
        <RestoreDialog
          service={name}
          backup={restoring.backup}
          mode={restoring.mode}
          how={data?.replace ?? ''}
          onSwitch={mode => setRestoring({ backup: restoring.backup, mode })}
          onClose={() => setRestoring(null)}
          onStarted={started}
        />
      )}

      {scheduling && (
        <PolicyDialog
          subjects={[{ kind: 'service', name }]}
          destinations={overview.destinations}
          current={policy}
          onClose={() => setScheduling(false)}
          onSaved={() => {
            onChanged();
            reload();
          }}
        />
      )}
    </div>
  );
}
