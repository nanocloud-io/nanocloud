import { useEffect, useId, useRef, useState, type KeyboardEvent, type ReactNode } from 'react';

export interface MenuItem {
  key: string;
  label: ReactNode;
  onSelect: () => void;
  disabled?: boolean;
  tone?: 'danger';
}

interface MenuProps {
  label: ReactNode;
  items: MenuItem[];
  // ariaLabel names the button when its visible label is only a glyph.
  ariaLabel?: string;
  align?: 'start' | 'end';
  className?: string;
}

// Menu is a button that opens a list of actions. It follows the ARIA menu
// pattern: arrows move, Home/End jump, Escape and Tab close, and focus goes
// back to the button whenever the menu closes.
export function Menu({ label, items, ariaLabel, align = 'start', className }: MenuProps) {
  const id = useId();
  const [open, setOpen] = useState(false);
  const root = useRef<HTMLDivElement>(null);
  const trigger = useRef<HTMLButtonElement>(null);
  const refs = useRef<(HTMLButtonElement | null)[]>([]);
  // Which item takes focus when the menu opens: 'first' or 'last'.
  const landing = useRef<'first' | 'last'>('first');

  const enabled = () => items.map((it, i) => (it.disabled ? -1 : i)).filter(i => i >= 0);

  useEffect(() => {
    if (!open) return;
    const order = enabled();
    refs.current[landing.current === 'first' ? order[0] : order[order.length - 1]]?.focus();
    function away(e: MouseEvent) {
      if (!root.current?.contains(e.target as Node)) setOpen(false);
    }
    document.addEventListener('mousedown', away);
    return () => document.removeEventListener('mousedown', away);
    // The items can change while open; focus moves only when it opens.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open]);

  function close(returnFocus: boolean) {
    setOpen(false);
    if (returnFocus) trigger.current?.focus();
  }

  function openAt(where: 'first' | 'last') {
    landing.current = where;
    setOpen(true);
  }

  function onTriggerKeyDown(e: KeyboardEvent) {
    if (e.key === 'ArrowDown') {
      e.preventDefault();
      openAt('first');
    } else if (e.key === 'ArrowUp') {
      e.preventDefault();
      openAt('last');
    }
  }

  function onMenuKeyDown(e: KeyboardEvent) {
    const order = enabled();
    const at = order.indexOf(refs.current.findIndex(r => r === document.activeElement));
    const go = (i: number) => {
      e.preventDefault();
      refs.current[order[(i + order.length) % order.length]]?.focus();
    };
    switch (e.key) {
      case 'ArrowDown':
        return go(at + 1);
      case 'ArrowUp':
        return go(at - 1);
      case 'Home':
        return go(0);
      case 'End':
        return go(order.length - 1);
      case 'Escape':
        e.preventDefault();
        e.stopPropagation(); // a Menu inside a Dialog must not close the Dialog too
        return close(true);
      case 'Tab':
        return close(false);
    }
  }

  return (
    <div ref={root} className={['nd-menu', className].filter(Boolean).join(' ')}>
      <button
        ref={trigger}
        type="button"
        className="nd-btn nd-btn-secondary nd-btn-sm nd-menu-trigger"
        aria-haspopup="menu"
        aria-expanded={open}
        aria-controls={open ? id : undefined}
        aria-label={ariaLabel}
        onClick={() => (open ? close(true) : openAt('first'))}
        onKeyDown={onTriggerKeyDown}
      >
        {label}
        <span aria-hidden="true" className="nd-menu-caret" />
      </button>
      {open && (
        <div id={id} role="menu" className="nd-menu-list" data-align={align} onKeyDown={onMenuKeyDown}>
          {items.map((it, i) => (
            <button
              key={it.key}
              ref={el => {
                refs.current[i] = el;
              }}
              type="button"
              role="menuitem"
              tabIndex={-1}
              disabled={it.disabled}
              data-tone={it.tone}
              className="nd-menu-item"
              onClick={() => {
                close(true);
                it.onSelect();
              }}
            >
              {it.label}
            </button>
          ))}
        </div>
      )}
    </div>
  );
}
