import { useRef, useState } from 'react';
import { restoreBackup } from '../../api';
import { checkWords, formatAbsolute } from '../../backups';
import { formatBytes } from '../../design';
import type { BackupItem, BackupRestoreStarted } from '../../types';
import { ConfirmDialog } from '../../ui/ConfirmDialog';

interface RestoreDialogProps {
  service: string;
  backup: BackupItem;
  mode: 'replace' | 'copy';
  // How the service's restore swaps: "swap" keeps the old database until the
  // new is ready; "window" leaves none for as long as the restore runs.
  how: '' | 'swap' | 'window';
  onSwitch: (mode: 'replace' | 'copy') => void;
  onClose: () => void;
  onStarted: (started: BackupRestoreStarted, mode: 'replace' | 'copy') => void;
}

const messageOf = (e: unknown) => (e instanceof Error ? e.message : String(e));

// RestoreDialog asks before a restore. Replacing is destructive, so the
// service's name has to be typed; opening a copy replaces nothing, so it is a
// plain question.
export function RestoreDialog({ service, backup, mode, how, onSwitch, onClose, onStarted }: RestoreDialogProps) {
  const [error, setError] = useState<string | null>(null);
  const started = useRef(false);
  const when = backup.started_unix ? formatAbsolute(backup.started_unix) : backup.id;
  const facts = `${backup.bytes ? `${formatBytes(backup.bytes)}, ` : ''}${checkWords(backup).toLowerCase()}`;

  async function go() {
    if (started.current) return;
    started.current = true;
    setError(null);
    try {
      onStarted(await restoreBackup(service, backup.id, mode), mode);
      onClose();
    } catch (e) {
      started.current = false;
      setError(messageOf(e));
    }
  }

  const alert = error && (
    <div role="alert" className="nd-field-error" style={{ marginTop: 'var(--nd-space-3)' }}>
      {error}
    </div>
  );

  if (mode === 'copy') {
    return (
      <ConfirmDialog
        title={`Open the backup from ${when} as a copy?`}
        body={
          <>
            <p style={{ margin: 0 }}>It is restored into a new database beside the live one ({facts}). Nothing is replaced.</p>
            {alert}
          </>
        }
        confirmLabel="Open as a copy"
        tone="primary"
        onConfirm={() => void go()}
        onCancel={onClose}
      />
    );
  }

  return (
    <ConfirmDialog
      title={`Replace the database in ${service}?`}
      body={
        <>
          <p style={{ margin: '0 0 var(--nd-space-3)' }}>
            With the backup from {when} ({facts}).
          </p>
          <ul style={{ margin: '0 0 var(--nd-space-3)', paddingLeft: 18, display: 'grid', gap: 4 }}>
            <li>Everything written since then is removed, including tables created since.</li>
            <li>
              {how === 'window'
                ? 'The database is empty from the moment the swap starts until the restore ends; apps connected to it will see errors.'
                : 'Apps connected to it are disconnected for a moment.'}
            </li>
            <li>First, Nano Cloud backs up the database as it is now, so you can undo this.</li>
          </ul>
          <p style={{ margin: 0 }}>
            Not what you need?{' '}
            <button
              type="button"
              onClick={() => onSwitch('copy')}
              style={{ all: 'unset', cursor: 'pointer', color: 'var(--nd-accent)', textDecoration: 'underline' }}
            >
              Open this backup as a copy instead
            </button>
            . Nothing is replaced.
          </p>
          {alert}
        </>
      }
      confirmLabel="Replace database"
      confirmText={service}
      onConfirm={() => void go()}
      onCancel={onClose}
    />
  );
}
