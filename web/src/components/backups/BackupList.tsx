import { useState } from 'react';
import { checkWords, formatAbsolute, keptAs } from '../../backups';
import { formatBytes } from '../../design';
import type { BackupItem } from '../../types';
import { Button } from '../../ui/Button';
import { Menu } from '../../ui/Menu';

const SHOWN = 20;

// BackupList is a subject's backups, newest first: when, who asked for it,
// how big and what its test restore found. A backup this box cannot vouch for
// shows only its id and why, since nothing else about it can be believed.
export function BackupList({
  backups,
  onRestore,
}: {
  backups: BackupItem[];
  // When given, each backup that can be trusted offers Restore.
  onRestore?: (b: BackupItem, mode: 'replace' | 'copy') => void;
}) {
  const [all, setAll] = useState(false);
  const shown = all ? backups : backups.slice(0, SHOWN);
  return (
    <>
      <div role="table" aria-label="Backups">
        <div role="row" className={`nd-bk-row nd-bk-head${onRestore ? ' nd-bk-row-actions' : ''}`}>
          <span role="columnheader">When</span>
          <span role="columnheader">Kept as</span>
          <span role="columnheader">Size</span>
          <span role="columnheader">Check</span>
          {onRestore && <span role="columnheader" aria-label="Actions" />}
        </div>
        {shown.map(b =>
          b.trusted ? (
            <div role="row" className={`nd-bk-row${onRestore ? ' nd-bk-row-actions' : ''}`} key={`${b.destination}/${b.id}`}>
              <span role="cell" style={{ fontVariantNumeric: 'tabular-nums' }}>
                {b.started_unix ? formatAbsolute(b.started_unix) : b.id}
              </span>
              <span role="cell" className="nd-bk-meta">
                {keptAs(b.trigger)}
              </span>
              <span role="cell" className="nd-bk-meta" style={{ fontVariantNumeric: 'tabular-nums' }}>
                {b.bytes ? formatBytes(b.bytes) : '—'}
              </span>
              <span role="cell" className="nd-bk-meta" style={{ color: b.verify?.result === 'failed' ? 'var(--nd-danger)' : undefined }}>
                {checkWords(b)}
              </span>
              {onRestore && (
                <span role="cell">
                  <Menu
                    label="Restore"
                    ariaLabel={`Restore the backup from ${b.started_unix ? formatAbsolute(b.started_unix) : b.id}`}
                    align="end"
                    items={[
                      {
                        key: 'replace',
                        label: 'Replace the database…',
                        disabled: b.verify?.result === 'failed',
                        onSelect: () => onRestore(b, 'replace'),
                      },
                      { key: 'copy', label: 'Open as a copy…', onSelect: () => onRestore(b, 'copy') },
                    ]}
                  />
                </span>
              )}
            </div>
          ) : (
            <div role="row" className={`nd-bk-row${onRestore ? ' nd-bk-row-actions' : ''}`} key={`${b.destination}/${b.id}`}>
              <span role="cell" className="nd-bk-meta" style={{ fontFamily: 'var(--nd-font-mono)' }}>
                {b.id}
              </span>
              <span role="cell" style={{ color: 'var(--nd-alert)', fontSize: 13, gridColumn: 'span 2' }}>
                {b.problem}
              </span>
              <span role="cell" className="nd-bk-meta">
                {checkWords(b)}
              </span>
            </div>
          ),
        )}
      </div>
      {!all && backups.length > SHOWN && (
        <div style={{ marginTop: 'var(--nd-space-3)' }}>
          <Button size="sm" onClick={() => setAll(true)}>
            Show all {backups.length}
          </Button>
        </div>
      )}
    </>
  );
}
