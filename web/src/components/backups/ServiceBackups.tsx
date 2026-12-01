import { useCallback, useEffect, useState } from 'react';
import { backUpNow, cancelBackupJob, fetchBackupsOf, pauseBackupPolicy } from '../../api';
import { chipInputOf, describeBackup, formatAbsolute, roughCount, stepSentence, whereWords } from '../../backups';
import { formatBytes } from '../../design';
import type { BackupList as BackupListData, BackupOverview, BackupSubject } from '../../types';
import { Button } from '../../ui/Button';
import { FactList } from '../settings/common';
import { BackupChip } from './BackupChip';
import { BackupList } from './BackupList';
import { PolicyDialog } from './PolicyDialog';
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
      {job && (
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
          {data.backups.length === 0 ? <p className="nd-card-text">No backups of {name} yet.</p> : <BackupList backups={data.backups} />}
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
