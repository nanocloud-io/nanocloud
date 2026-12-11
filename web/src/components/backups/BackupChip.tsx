import { getBackupMeta } from '../../design';
import { Pill } from '../StatusBadge';

interface BackupChipProps {
  // A BACKUP_META key; one it does not know reads "No backups".
  state: string;
  // text replaces the label with the words for this subject ("Backed up 4h ago").
  text?: string;
  // title is the long form, shown on hover.
  title?: string;
}

// BackupChip says whether something is backed up. It sits beside the status
// badge and never replaces it: a machine can be running and backed up. Only a
// state that needs the person is a filled pill; the rest are plain words with
// a dot, so a list of them stays calm.
export function BackupChip({ state, text, title }: BackupChipProps) {
  const meta = getBackupMeta(state);
  const label = text ?? meta.label;
  if (meta.filled) {
    return (
      <span title={title || undefined} style={{ display: 'inline-flex' }}>
        <Pill s={{ ...meta, label }} />
      </span>
    );
  }
  return (
    <span title={title || undefined} style={{ display: 'inline-flex', alignItems: 'center', gap: 6, fontSize: 12, color: meta.color }}>
      {meta.dot !== 'none' && (
        <span
          aria-hidden="true"
          style={{
            width: 7,
            height: 7,
            borderRadius: '50%',
            background: meta.dot,
            flexShrink: 0,
            animation: meta.pulse ? 'ncpulse 1.6s ease-in-out infinite' : 'none',
          }}
        />
      )}
      {label}
    </span>
  );
}
