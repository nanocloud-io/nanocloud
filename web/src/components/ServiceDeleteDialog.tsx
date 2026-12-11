import { useRef, useState } from 'react';
import { formatBytes } from '../design';
import { Button } from '../ui/Button';
import { Dialog, DialogActions, DialogBody } from '../ui/Dialog';
import { Input } from '../ui/Field';

interface ServiceDeleteDialogProps {
  name: string;
  // What its backups amount to, when it has any.
  backups: { count: number; bytes: number } | null;
  // undefined is the plain delete; with backups it also names the service.
  onConfirm: (opts: { deleteBackups: boolean; confirm: string } | undefined) => void;
  onCancel: () => void;
}

// ServiceDeleteDialog asks before a service goes. Its backups stay unless the
// box is ticked, and ticking it asks for the name, since that part cannot be
// brought back from anywhere.
export function ServiceDeleteDialog({ name, backups, onConfirm, onCancel }: ServiceDeleteDialogProps) {
  const [also, setAlso] = useState(false);
  const [typed, setTyped] = useState('');
  const cancel = useRef<HTMLButtonElement>(null);
  const ready = !also || typed === name;

  return (
    <Dialog
      title={`Delete ${name}?`}
      onClose={onCancel}
      initialFocus={cancel}
      width={480}
      onSubmit={e => {
        e.preventDefault();
        if (ready) onConfirm(also ? { deleteBackups: true, confirm: typed } : undefined);
      }}
    >
      <DialogBody>
        <p style={{ margin: 0 }}>Its VMs and everything stored on them are deleted too. This cannot be undone.</p>
        {backups && backups.count > 0 && (
          <div style={{ display: 'grid', gap: 'var(--nd-space-3)', marginTop: 'var(--nd-space-3)' }}>
            <p style={{ margin: 0 }}>
              Its {backups.count} backups ({formatBytes(backups.bytes)}) stay where they are, so you can still restore from them.
            </p>
            <label style={{ display: 'flex', gap: 8, alignItems: 'center', fontSize: 14 }}>
              <input
                type="checkbox"
                checked={also}
                onChange={e => {
                  setAlso(e.target.checked);
                  setTyped('');
                }}
              />
              Also delete its {backups.count} backups
            </label>
            {also && (
              <div className="nd-field">
                <label className="nd-field-label" htmlFor="delete-confirm">
                  Type <strong>{name}</strong> to confirm
                </label>
                <Input id="delete-confirm" value={typed} onChange={e => setTyped(e.target.value)} autoComplete="off" spellCheck={false} />
              </div>
            )}
          </div>
        )}
      </DialogBody>
      <DialogActions>
        <Button ref={cancel} onClick={onCancel}>
          Cancel
        </Button>
        <Button type="submit" variant="danger" disabled={!ready}>
          {also ? 'Delete service and backups' : 'Delete service'}
        </Button>
      </DialogActions>
    </Dialog>
  );
}
