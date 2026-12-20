import { useState, type ReactNode } from 'react';
import { removeBackupDestination, testBackupDestination } from '../../api';
import type { BackupDestination, BackupOverview, NanoEvent, Service } from '../../types';
import { backupStatus, type BackupStatus } from '../../backups';
import { Button } from '../../ui/Button';
import { Card } from '../../ui/Card';
import { useConfirm } from '../../ui/ConfirmDialog';
import { EventsFeed } from '../EventsFeed';
import { DestinationDialog } from './DestinationDialog';
import { DestinationList, resultNote } from './DestinationList';
import { PolicyDialog } from './PolicyDialog';
import { NeedsYouList } from './NeedsYouList';
import { SubjectTable } from './SubjectTable';
import { Step } from '../../ui/Step';

interface BackupsPageProps {
  // null until the first read has come back.
  overview: BackupOverview | null;
  error: string | null;
  // The services, for the name of each recipe ("PostgreSQL") in the empty state.
  services: Service[];
  // The daemon's event feed; only the backup events are shown.
  events: NanoEvent[];
  // Called after a change here, so the page reads the daemon again.
  onChanged: () => void;
}

// nothingSetUp is a box where no schedule exists and no backup has ever been
// taken, so there is no state to report, only a way to begin.
function nothingSetUp(o: BackupOverview): boolean {
  return o.subjects.every(s => !s.policy && !s.deleted && s.last_ok_unix === 0 && !s.job);
}

function joinWords(items: string[]): string {
  return items.length < 3 ? items.join(' and ') : `${items.slice(0, -1).join(', ')} and ${items[items.length - 1]}`;
}

// BackupsPage opens with the facts about how safe everything is. Below them it
// lists only what needs the person (added in S33); when nothing is set up it
// is a short way to begin instead.
type DestinationDialogState = { edit?: BackupDestination; initial?: 'this-disk' | 'folder' } | null;

export function BackupsPage({ overview, error, services, events, onChanged }: BackupsPageProps) {
  const [dialog, setDialog] = useState<DestinationDialogState>(null);
  const [schedule, setSchedule] = useState<{ kind: 'service' | 'vm'; name: string }[] | null>(null);
  const [notes, setNotes] = useState<Record<string, { text: string; ok: boolean }>>({});
  const [testing, setTesting] = useState<string | null>(null);
  const [confirm, confirmDialog] = useConfirm();

  const note = (name: string, n: { text: string; ok: boolean } | null) =>
    setNotes(prev => {
      const next = { ...prev };
      if (n) next[name] = n;
      else delete next[name];
      return next;
    });

  async function testOne(d: BackupDestination) {
    setTesting(d.name);
    note(d.name, null);
    try {
      note(d.name, resultNote(await testBackupDestination({ name: d.name })));
    } catch (e) {
      note(d.name, { text: e instanceof Error ? e.message : String(e), ok: false });
    } finally {
      setTesting(null);
    }
  }

  async function removeOne(d: BackupDestination) {
    note(d.name, null);
    if (d.used_by.length > 0) {
      note(d.name, { text: `Used by ${d.used_by.length} schedules: ${d.used_by.join(', ')}. Move them first.`, ok: false });
      return;
    }
    const held = overview ? overview.subjects.reduce((n, s) => n + (s.held[d.name]?.backups ?? 0), 0) : 0;
    const ok = await confirm({
      title: `Remove ${d.name}?`,
      body: `Nano Cloud stops using it. ${held > 0 ? `The ${held} backups in it stay` : 'Anything in it stays'} where ${held > 0 ? 'they are' : 'it is'}.`,
      confirmLabel: 'Remove destination',
    });
    if (!ok) return;
    try {
      await removeBackupDestination(d.name);
      onChanged();
    } catch (e) {
      note(d.name, { text: e instanceof Error ? e.message : String(e), ok: false });
    }
  }

  const status = overview ? backupStatus(overview) : null;
  const empty = overview !== null && nothingSetUp(overview);
  const backupEvents = events.filter(e => e.kind.startsWith('backup.'));

  return (
    <div style={{ padding: '28px clamp(16px, 3vw, 40px) 60px', maxWidth: 1320, width: '100%' }}>
      <h1 style={{ margin: '0 0 4px', fontSize: 28, fontWeight: 650, letterSpacing: '-0.025em' }}>Backups</h1>
      <p style={{ margin: '0 0 24px', color: 'var(--nd-muted)', fontSize: 14 }}>
        Copies of your databases, kept on a schedule. Each one is test-restored after it is taken.
      </p>

      {error && (
        <div
          role="alert"
          style={{
            marginBottom: 20,
            padding: '12px 14px',
            borderRadius: 10,
            border: '1px solid var(--nd-danger-line)',
            background: 'var(--nd-danger-bg)',
            color: 'var(--nd-danger)',
            fontSize: 13.5,
          }}
        >
          Couldn't load backups: {error}
        </div>
      )}

      {!overview && !error && <p className="nd-card-text">Loading backups…</p>}

      {overview && empty && (
        <FirstSteps
          overview={overview}
          services={services}
          onChoose={initial => setDialog({ initial })}
          onSchedule={() =>
            setSchedule(overview.subjects.filter(s => s.backupable && !s.deleted).map(s => ({ kind: s.kind, name: s.name })))
          }
        />
      )}
      {overview && !empty && (
        <div style={{ display: 'grid', gridTemplateColumns: 'minmax(0, 1fr)', gap: 'var(--nd-space-4)' }}>
          {status && <StatusCard status={status} />}
          <NeedsYouList overview={overview} onSchedule={name => setSchedule([{ kind: 'service', name }])} />
          <SubjectTable overview={overview} />
          <DestinationList
            destinations={overview.destinations}
            notes={notes}
            testing={testing}
            onAdd={() => setDialog({})}
            onTest={d => void testOne(d)}
            onEdit={d => setDialog({ edit: d })}
            onRemove={d => void removeOne(d)}
          />
          {backupEvents.length > 0 && (
            <section aria-label="Activity" style={{ maxWidth: 960 }}>
              <EventsFeed events={backupEvents} />
            </section>
          )}
        </div>
      )}
      {confirmDialog}
      {schedule && overview && (
        <PolicyDialog subjects={schedule} destinations={overview.destinations} onClose={() => setSchedule(null)} onSaved={onChanged} />
      )}
      {dialog && overview && (
        <DestinationDialog
          edit={dialog.edit}
          initial={dialog.initial}
          existing={overview.destinations}
          onClose={() => setDialog(null)}
          onSaved={onChanged}
        />
      )}
    </div>
  );
}

function Fact({ label, children, tone }: { label: string; children: ReactNode; tone?: 'danger' | 'alert' }) {
  return (
    <div style={{ display: 'grid', gridTemplateColumns: 'minmax(120px, 160px) 1fr', gap: 'var(--nd-space-3)', padding: '6px 0' }}>
      <dt style={{ color: 'var(--nd-muted)', fontSize: 14 }}>{label}</dt>
      <dd style={{ margin: 0, fontSize: 14, fontVariantNumeric: 'tabular-nums', color: tone ? `var(--nd-${tone})` : undefined }}>
        {children}
      </dd>
    </div>
  );
}

// StatusCard is the counts and the best protection, as rows. A row for a kind
// of trouble appears only when there is some.
function StatusCard({ status: s }: { status: BackupStatus }) {
  return (
    <Card aria-labelledby="backups-status" style={{ maxWidth: 960 }}>
      <h2 id="backups-status" className="nd-card-title">
        Status
      </h2>
      <dl style={{ margin: 'var(--nd-space-3) 0 0' }}>
        <Fact label="Backed up">
          {s.backedUp} of {s.total}
        </Fact>
        {s.failing > 0 && (
          <Fact label="Failing" tone="danger">
            {s.failing}
          </Fact>
        )}
        {s.stale > 0 && (
          <Fact label="Out of date" tone="alert">
            {s.stale}
          </Fact>
        )}
        {s.never > 0 && <Fact label="Never backed up">{s.never}</Fact>}
        {s.protection && <Fact label="Best protection">{s.protection}</Fact>}
      </dl>
      <p className="nd-card-text" style={{ marginTop: 'var(--nd-space-3)' }}>
        {s.note}
      </p>
    </Card>
  );
}

// FirstSteps is the page when nothing is set up: where backups go, what to
// protect (databases first, since that is where data cannot be rebuilt), and
// how to check the first one.
function FirstSteps({
  overview,
  services,
  onChoose,
  onSchedule,
}: {
  overview: BackupOverview;
  services: Service[];
  onChoose: (c: 'this-disk' | 'folder') => void;
  onSchedule: () => void;
}) {
  const recipeOf = new Map(services.map(s => [s.name, s.recipe_name]));
  const databases = overview.subjects
    .filter(s => s.backupable && !s.deleted)
    .map(s => (recipeOf.has(s.name) ? `${s.name} (${recipeOf.get(s.name)})` : s.name));
  return (
    <Card aria-labelledby="backups-first" style={{ maxWidth: 720 }}>
      <h2 id="backups-first" className="nd-card-title">
        Nothing is backed up yet
      </h2>
      <p className="nd-card-text">Backups are files Nano Cloud writes on a schedule you choose.</p>
      <ol style={{ listStyle: 'none', margin: 'var(--nd-space-4) 0 0', padding: 0, display: 'grid', gap: 'var(--nd-space-4)' }}>
        <Step n={1} done={false} title="Choose where they go">
          This disk works now, but it only protects against mistakes, not a dead disk.
          <div style={{ display: 'flex', gap: 8, marginTop: 8, flexWrap: 'wrap' }}>
            <Button size="sm" onClick={() => onChoose('this-disk')}>
              Use this disk
            </Button>
            <Button size="sm" onClick={() => onChoose('folder')}>
              Add a folder
            </Button>
          </div>
        </Step>
        <Step n={2} done={false} title="Choose what to protect">
          {databases.length > 0
            ? `${joinWords(databases)} hold${databases.length === 1 ? 's' : ''} data that can't be rebuilt.`
            : 'Databases you launch from Services appear here. Nothing else can be backed up in this version.'}
          {databases.length > 0 && (
            <div style={{ marginTop: 8 }}>
              <Button size="sm" onClick={onSchedule}>
                {databases.length === 1 ? 'Back up nightly' : `Back up all ${databases.length} nightly`}
              </Button>
            </div>
          )}
        </Step>
        <Step n={3} done={false} title="Check the first one">
          After the first scheduled run, open the service and look at its Backups.
        </Step>
      </ol>
    </Card>
  );
}
