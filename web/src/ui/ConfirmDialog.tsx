import { useCallback, useId, useRef, useState, type ReactNode } from 'react';
import { Button } from './Button';
import { Input } from './Field';
import { Dialog, DialogActions, DialogBody } from './Dialog';

export interface ConfirmOptions {
  title: ReactNode;
  body?: ReactNode;
  // confirmLabel names the action ("Delete snapshot"), never "OK".
  confirmLabel: string;
  cancelLabel?: string;
  tone?: 'danger' | 'primary';
  // confirmText is a word the person must type exactly before the action is
  // enabled, for what cannot be undone and takes more than a click to regret.
  confirmText?: string;
}

interface ConfirmDialogProps extends ConfirmOptions {
  onConfirm: () => void;
  onCancel: () => void;
}

// ConfirmDialog asks before an action. A destructive one opens with focus on
// Cancel, so a reflexive Enter does not delete anything; one that wants a
// typed word opens in that field instead, where Enter does nothing until the
// word is right.
export function ConfirmDialog({
  title,
  body,
  confirmLabel,
  cancelLabel = 'Cancel',
  tone = 'danger',
  confirmText,
  onConfirm,
  onCancel,
}: ConfirmDialogProps) {
  const cancel = useRef<HTMLButtonElement>(null);
  const confirm = useRef<HTMLButtonElement>(null);
  const typed = useRef<HTMLInputElement>(null);
  const fieldId = useId();
  const [word, setWord] = useState('');
  const ready = confirmText === undefined || word === confirmText;
  const initialFocus = confirmText !== undefined ? typed : tone === 'danger' ? cancel : confirm;
  return (
    <Dialog
      title={title}
      onClose={onCancel}
      initialFocus={initialFocus}
      width={460}
      onSubmit={
        confirmText === undefined
          ? undefined
          : e => {
              e.preventDefault();
              onConfirm();
            }
      }
    >
      {(body || confirmText !== undefined) && (
        <DialogBody>
          {body}
          {confirmText !== undefined && (
            <div className="nd-field" style={{ marginTop: 'var(--nd-space-3)' }}>
              <label className="nd-field-label" htmlFor={fieldId}>
                Type <strong>{confirmText}</strong> to confirm
              </label>
              <Input
                ref={typed}
                id={fieldId}
                value={word}
                onChange={e => setWord(e.target.value)}
                autoComplete="off"
                autoCapitalize="off"
                spellCheck={false}
              />
            </div>
          )}
        </DialogBody>
      )}
      <DialogActions>
        <Button ref={cancel} onClick={onCancel}>
          {cancelLabel}
        </Button>
        <Button
          ref={confirm}
          variant={tone}
          disabled={!ready}
          {...(confirmText === undefined ? { onClick: onConfirm } : { type: 'submit' as const })}
        >
          {confirmLabel}
        </Button>
      </DialogActions>
    </Dialog>
  );
}

// useConfirm is the in-app replacement for window.confirm: await confirm()
// for a yes or no, and render the element it returns somewhere in the tree.
export function useConfirm(): [(opts: ConfirmOptions) => Promise<boolean>, ReactNode] {
  const [pending, setPending] = useState<{ opts: ConfirmOptions; resolve: (ok: boolean) => void } | null>(null);

  const ask = useCallback(
    (opts: ConfirmOptions) =>
      new Promise<boolean>(resolve => {
        setPending({ opts, resolve });
      }),
    [],
  );

  const settle = (ok: boolean) => {
    pending?.resolve(ok);
    setPending(null);
  };

  const element = pending ? <ConfirmDialog {...pending.opts} onConfirm={() => settle(true)} onCancel={() => settle(false)} /> : null;
  return [ask, element];
}
