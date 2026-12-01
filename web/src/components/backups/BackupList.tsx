import { useState } from 'react';
import { checkWords, formatAbsolute, keptAs } from '../../backups';
import { formatBytes } from '../../design';
import type { BackupItem } from '../../types';
import { Button } from '../../ui/Button';

const SHOWN = 20;

// BackupList is a subject's backups, newest first: when, who asked for it,
// how big and what its test restore found. A backup this box cannot vouch for
// shows only its id and why, since nothing else about it can be believed.
export function BackupList({ backups }: { backups: BackupItem[] }) {
  const [all, setAll] = useState(false);
  const shown = all ? backups : backups.slice(0, SHOWN);
  return (
    <>
      <div role="table" aria-label="Backups">
        <div role="row" className="nd-bk-row nd-bk-head">
          <span role="columnheader">When</span>
          <span role="columnheader">Kept as</span>
          <span role="columnheader">Size</span>
          <span role="columnheader">Check</span>
        </div>
        {shown.map(b =>
          b.trusted ? (
            <div role="row" className="nd-bk-row" key={`${b.destination}/${b.id}`}>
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
            </div>
          ) : (
            <div role="row" className="nd-bk-row" key={`${b.destination}/${b.id}`}>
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
