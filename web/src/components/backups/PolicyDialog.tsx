import { useEffect, useState } from 'react';
import { previewBackupPolicy, setBackupPolicy } from '../../api';
import { formatAbsolute, protectionWord } from '../../backups';
import type { BackupDestination, BackupKeep, BackupPolicyBody, BackupPreview, BackupWhen } from '../../types';
import { Button } from '../../ui/Button';
import { ChoiceList } from '../../ui/ChoiceList';
import { Dialog, DialogActions, DialogBody } from '../../ui/Dialog';
import { Field, Input, Select } from '../../ui/Field';

const DAYS: [string, string][] = [
  ['mon', 'Monday'],
  ['tue', 'Tuesday'],
  ['wed', 'Wednesday'],
  ['thu', 'Thursday'],
  ['fri', 'Friday'],
  ['sat', 'Saturday'],
  ['sun', 'Sunday'],
];

interface PolicyDialogProps {
  // What the schedule is for. More than one writes the same schedule for each.
  subjects: { kind: 'service' | 'vm'; name: string }[];
  destinations: BackupDestination[];
  // The schedule being edited, if there is one.
  current?: BackupPolicyBody | null;
  onClose: () => void;
  onSaved: () => void;
}

const messageOf = (e: unknown) => (e instanceof Error ? e.message : String(e));
const count = (s: string) => (s.trim() === '' ? 0 : Number(s));

// PolicyDialog sets when a database is backed up, where to, and how many to
// keep. What the schedule means, and its next runs, come from the daemon's own
// scheduler: the browser works out no dates, so a night the clocks change is
// shown as it will happen. The check after each backup is a sentence, not an
// option: it is always done.
export function PolicyDialog({ subjects, destinations, current, onClose, onSaved }: PolicyDialogProps) {
  const usable = destinations.filter(d => !d.problem);
  const [every, setEvery] = useState<'day' | 'week'>(current?.when.every ?? 'day');
  const [day, setDay] = useState(current?.when.days?.[0] ?? 'sun');
  const [at, setAt] = useState(current?.when.at ?? '04:00');
  const [keep, setKeep] = useState({
    daily: String(current?.keep.daily ?? 7),
    weekly: String(current?.keep.weekly ?? 4),
    monthly: String(current?.keep.monthly ?? 3),
  });
  const [destination, setDestination] = useState(
    current && usable.some(d => d.name === current.destination)
      ? current.destination
      : ((usable.find(d => d.name === 'this-disk') ?? usable[0])?.name ?? ''),
  );
  const [preview, setPreview] = useState<BackupPreview | null>(null);
  const [problem, setProblem] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const when: BackupWhen = every === 'week' ? { every, at, days: [day] } : { every, at };
  const keeps: BackupKeep = { daily: count(keep.daily), weekly: count(keep.weekly), monthly: count(keep.monthly) };
  const key = JSON.stringify([when, keeps]);

  // Ask the daemon, a moment after the last change. An answer that arrives
  // after a newer question was sent is ignored.
  useEffect(() => {
    let current = true;
    setPreview(null);
    setProblem(null);
    const t = setTimeout(() => {
      previewBackupPolicy(when, keeps).then(
        p => current && setPreview(p),
        e => current && setProblem(messageOf(e)),
      );
    }, 250);
    return () => {
      current = false;
      clearTimeout(t);
    };
    // when and keeps are rebuilt every render; key says when they changed.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [key]);

  async function save() {
    setSaving(true);
    setError(null);
    const body: BackupPolicyBody = { enabled: true, when, destination, keep: keeps, paused: current?.paused ?? false };
    let done = 0;
    try {
      for (const s of subjects) {
        await setBackupPolicy(s.kind, s.name, body);
        done++;
      }
      onSaved();
      onClose();
    } catch (e) {
      const at = subjects[done];
      setError(
        subjects.length > 1 ? `${at.name}: ${messageOf(e)}${done > 0 ? ` (${done} of ${subjects.length} were saved)` : ''}` : messageOf(e),
      );
      setSaving(false);
    }
  }

  const title = subjects.length === 1 ? `Back up ${subjects[0].name}` : `Back up ${subjects.length} things`;
  const ready = preview !== null && !problem && destination !== '' && !saving;

  return (
    <Dialog title={title} onClose={onClose} locked={saving} width={540}>
      <DialogBody>
        <div style={{ display: 'grid', gap: 'var(--nd-space-4)' }}>
          <div>
            <ChoiceList
              variant="segmented"
              ariaLabel="How often"
              value={every}
              onChange={setEvery}
              choices={[
                { value: 'day', title: 'Every night' },
                { value: 'week', title: 'Once a week' },
              ]}
            />
          </div>
          <div style={{ display: 'grid', gridTemplateColumns: every === 'week' ? '1fr 1fr' : '1fr', gap: 'var(--nd-space-3)' }}>
            {every === 'week' && (
              <Field label="Day">
                <Select value={day} onChange={e => setDay(e.target.value)}>
                  {DAYS.map(([v, label]) => (
                    <option key={v} value={v}>
                      {label}
                    </option>
                  ))}
                </Select>
              </Field>
            )}
            <Field label="Time" hint={`host time${preview ? ` (${preview.timezone})` : ''}`}>
              <Input type="time" value={at} onChange={e => setAt(e.target.value)} />
            </Field>
          </div>
          <Field label="Where">
            <Select value={destination} onChange={e => setDestination(e.target.value)}>
              {usable.map(d => (
                <option key={d.name} value={d.name}>
                  {d.name} · {protectionWord(d.level)}
                </option>
              ))}
            </Select>
          </Field>
          <div style={{ display: 'grid', gridTemplateColumns: 'repeat(3, 1fr)', gap: 'var(--nd-space-3)' }}>
            {(['daily', 'weekly', 'monthly'] as const).map(k => (
              <Field key={k} label={k[0].toUpperCase() + k.slice(1)}>
                <Input type="number" min={0} step={1} value={keep[k]} onChange={e => setKeep({ ...keep, [k]: e.target.value })} />
              </Field>
            ))}
          </div>
          {problem && (
            <div role="alert" className="nd-field-error">
              {problem}
            </div>
          )}
          {preview && (
            <div style={{ display: 'grid', gap: 6 }}>
              <div style={{ fontWeight: 600 }}>{preview.sentence}</div>
              <ul className="nd-card-text" style={{ margin: 0, paddingLeft: 18, fontVariantNumeric: 'tabular-nums' }}>
                {preview.runs.map(r => (
                  <li key={r.unix}>
                    {formatAbsolute(r.unix, preview.timezone)}
                    {r.note ? `, ${r.note}` : ''}
                  </li>
                ))}
              </ul>
            </div>
          )}
          <p className="nd-card-text" style={{ margin: 0 }}>
            Each backup is restored into a scratch copy and counted.
          </p>
          {error && (
            <div role="alert" className="nd-field-error">
              {error}
            </div>
          )}
        </div>
      </DialogBody>
      <DialogActions>
        <Button onClick={onClose} disabled={saving}>
          Cancel
        </Button>
        <Button variant="primary" onClick={save} busy={saving} disabled={!ready}>
          Save schedule
        </Button>
      </DialogActions>
    </Dialog>
  );
}
