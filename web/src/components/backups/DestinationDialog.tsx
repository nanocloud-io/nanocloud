import { useEffect, useState } from 'react';
import { addBackupDestination, editBackupDestination, testBackupDestination } from '../../api';
import { DESTINATION_NAME_PATTERN, sandboxPath, spaceWords } from '../../backups';
import type { BackupDestination, BackupTestResult } from '../../types';
import { Button } from '../../ui/Button';
import { ChoiceList } from '../../ui/ChoiceList';
import { CopyField } from '../../ui/CopyField';
import { Dialog, DialogActions, DialogBody } from '../../ui/Dialog';
import { Field, Input } from '../../ui/Field';

interface DestinationDialogProps {
  // Moving an existing folder; absent when adding.
  edit?: BackupDestination;
  // The destinations that exist, for a name that is already taken.
  existing: BackupDestination[];
  // Which choice starts selected when adding.
  initial?: 'this-disk' | 'folder';
  onClose: () => void;
  onSaved: () => void;
}

const messageOf = (e: unknown) => (e instanceof Error ? e.message : String(e));

// DestinationDialog adds a place for backups to go, or moves a folder. A
// folder is tested before it can be saved, and the test is of the path as it
// is now: change the path and Save is off again until it passes.
export function DestinationDialog({ edit, existing, initial = 'folder', onClose, onSaved }: DestinationDialogProps) {
  const [choice, setChoice] = useState<'this-disk' | 'folder'>(edit ? 'folder' : initial);
  const [step, setStep] = useState<'choose' | 'go'>(edit ? 'go' : 'choose');

  return (
    <Dialog title={edit ? `Edit ${edit.name}` : 'Add a destination'} onClose={onClose} width={540}>
      {step === 'choose' ? (
        <>
          <DialogBody>
            <ChoiceList
              legend="Where should backups go?"
              columns={1}
              value={choice}
              onChange={setChoice}
              choices={[
                {
                  value: 'this-disk',
                  title: 'This disk',
                  tag: 'Same disk only',
                  tagTone: 'neutral',
                  hint: 'Protects against mistakes, not a dead disk.',
                },
                {
                  value: 'folder',
                  title: 'A folder',
                  hint: 'A second disk or a USB disk mounted on this host. Nano Cloud tells you how far it protects once it has tested it.',
                },
              ]}
            />
          </DialogBody>
          <DialogActions>
            <Button onClick={onClose}>Cancel</Button>
            <Button variant="primary" onClick={() => setStep('go')}>
              Next
            </Button>
          </DialogActions>
        </>
      ) : choice === 'this-disk' ? (
        <ThisDisk onClose={onClose} />
      ) : (
        <FolderForm edit={edit} existing={existing} onClose={onClose} onSaved={onSaved} />
      )}
    </Dialog>
  );
}

// ThisDisk has nothing to save: the folder is built in. It is tested so the
// person sees it works, and how far it protects.
function ThisDisk({ onClose }: { onClose: () => void }) {
  const [result, setResult] = useState<BackupTestResult | null>(null);
  const [error, setError] = useState<string | null>(null);
  useEffect(() => {
    testBackupDestination({ name: 'this-disk' }).then(setResult, e => setError(messageOf(e)));
  }, []);
  return (
    <>
      <DialogBody>
        {!result && !error && <p className="nd-card-text">Testing This disk…</p>}
        {error && (
          <div role="alert" className="nd-field-error">
            {error}
          </div>
        )}
        {result && <TestOutcome result={result} />}
      </DialogBody>
      <DialogActions>
        <Button variant="primary" onClick={onClose}>
          Done
        </Button>
      </DialogActions>
    </>
  );
}

function FolderForm({ edit, existing, onClose, onSaved }: Pick<DestinationDialogProps, 'edit' | 'existing' | 'onClose' | 'onSaved'>) {
  const [name, setName] = useState(edit?.name ?? '');
  const [path, setPath] = useState(edit?.path ?? '');
  const [tested, setTested] = useState<{ path: string; result: BackupTestResult } | null>(null);
  const [testing, setTesting] = useState(false);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const folder = path.trim();
  const nameProblem = edit
    ? null
    : name && !DESTINATION_NAME_PATTERN.test(name)
      ? "A name is lowercase letters, digits and '-', starting with a letter, up to 32 long."
      : existing.some(d => d.name === name)
        ? `There is already a destination called ${name}.`
        : null;
  const ready = (edit || (name !== '' && !nameProblem)) && folder !== '';
  const passed = tested !== null && tested.path === folder && tested.result.ok;

  async function test() {
    setTesting(true);
    setError(null);
    try {
      setTested({ path: folder, result: await testBackupDestination({ path: folder }) });
    } catch (e) {
      setTested(null);
      setError(messageOf(e));
    } finally {
      setTesting(false);
    }
  }

  async function save() {
    setSaving(true);
    setError(null);
    try {
      if (edit) await editBackupDestination(edit.name, folder);
      else await addBackupDestination(name, folder);
      onSaved();
      onClose();
    } catch (e) {
      setError(messageOf(e));
      setSaving(false);
    }
  }

  return (
    <>
      <DialogBody>
        <div style={{ display: 'grid', gap: 'var(--nd-space-4)' }}>
          {!edit && (
            <Field label="Name" error={nameProblem ?? undefined} hint="What the schedules will call it.">
              <Input value={name} onChange={e => setName(e.target.value)} autoComplete="off" spellCheck={false} />
            </Field>
          )}
          <Field label="Folder" hint="The full path of a folder on this host, such as /mnt/usb/backups. It is created if it is not there.">
            <Input
              value={path}
              onChange={e => setPath(e.target.value)}
              autoComplete="off"
              spellCheck={false}
              style={{ fontFamily: 'var(--nd-font-mono)' }}
            />
          </Field>
          <div>
            <Button onClick={test} busy={testing} disabled={!ready}>
              Test
            </Button>
          </div>
          {tested && tested.path === folder && <TestOutcome result={tested.result} />}
          {error && (
            <div role="alert" className="nd-field-error">
              {error}
            </div>
          )}
        </div>
      </DialogBody>
      <DialogActions>
        <Button onClick={onClose}>Cancel</Button>
        <Button variant="primary" onClick={save} busy={saving} disabled={!passed}>
          Save destination
        </Button>
      </DialogActions>
    </>
  );
}

// TestOutcome is what a test found, in words: how far the place protects and
// how much room it has when it passed; why not, and what to do, when it did not.
function TestOutcome({ result }: { result: BackupTestResult }) {
  if (result.ok) {
    return (
      <div role="status" style={{ display: 'grid', gap: 2 }}>
        <div style={{ fontWeight: 600 }}>{result.level_word}</div>
        <div className="nd-card-text">Writable and readable. {spaceWords(result)}</div>
      </div>
    );
  }
  const allow = sandboxPath(result.message);
  return (
    <div role="status" style={{ display: 'grid', gap: 'var(--nd-space-3)' }}>
      {allow ? (
        <>
          <div style={{ color: 'var(--nd-alert)', fontSize: 14 }}>
            Nano Cloud cannot write to this folder: its service is sandboxed to its own data directory. Allow the folder, then test again.
          </div>
          <CopyField label="1. Open the override" value="sudo systemctl edit nanocloud" />
          <CopyField label="2. Add these under [Service]" value={`ReadWritePaths=${allow}`} />
          <CopyField label="3. Restart it" value="sudo systemctl restart nanocloud" />
        </>
      ) : (
        <div style={{ color: 'var(--nd-alert)', fontSize: 14 }}>{result.message}</div>
      )}
    </div>
  );
}
