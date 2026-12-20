import { describe, expect, it, vi } from 'vitest';
import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { Dialog } from './Dialog';
import { Menu } from './Menu';

function setup(onPick = vi.fn()) {
  render(
    <>
      <button>Before</button>
      <Menu
        label="Restore"
        items={[
          { key: 'replace', label: 'Replace the database…', onSelect: () => onPick('replace') },
          { key: 'copy', label: 'Open as a copy…', onSelect: () => onPick('copy'), disabled: true },
          { key: 'new', label: 'Restore into a new service…', onSelect: () => onPick('new') },
        ]}
      />
      <button>After</button>
    </>,
  );
  return { onPick, trigger: screen.getByRole('button', { name: 'Restore' }) };
}

describe('Menu', () => {
  it('is closed until asked, and says what it opens', async () => {
    const { trigger } = setup();
    expect(trigger).toHaveAttribute('aria-haspopup', 'menu');
    expect(trigger).toHaveAttribute('aria-expanded', 'false');
    expect(screen.queryByRole('menu')).toBeNull();
    await userEvent.click(trigger);
    expect(trigger).toHaveAttribute('aria-expanded', 'true');
    expect(screen.getByRole('menu')).toBeInTheDocument();
  });

  it('opens on ArrowDown at the first item and on ArrowUp at the last', async () => {
    const user = userEvent.setup();
    const { trigger } = setup();
    trigger.focus();
    await user.keyboard('{ArrowDown}');
    expect(screen.getByRole('menuitem', { name: 'Replace the database…' })).toHaveFocus();
    await user.keyboard('{Escape}');
    trigger.focus();
    await user.keyboard('{ArrowUp}');
    expect(screen.getByRole('menuitem', { name: 'Restore into a new service…' })).toHaveFocus();
  });

  it('moves with the arrows, wraps, skips what is disabled, and Home/End jump', async () => {
    const user = userEvent.setup();
    const { trigger } = setup();
    trigger.focus();
    await user.keyboard('{ArrowDown}{ArrowDown}');
    expect(screen.getByRole('menuitem', { name: 'Restore into a new service…' })).toHaveFocus();
    await user.keyboard('{ArrowDown}');
    expect(screen.getByRole('menuitem', { name: 'Replace the database…' })).toHaveFocus();
    await user.keyboard('{ArrowUp}');
    expect(screen.getByRole('menuitem', { name: 'Restore into a new service…' })).toHaveFocus();
    await user.keyboard('{Home}');
    expect(screen.getByRole('menuitem', { name: 'Replace the database…' })).toHaveFocus();
    await user.keyboard('{End}');
    expect(screen.getByRole('menuitem', { name: 'Restore into a new service…' })).toHaveFocus();
  });

  it('Escape closes it and hands focus back to the button', async () => {
    const user = userEvent.setup();
    const { trigger } = setup();
    await user.click(trigger);
    await user.keyboard('{Escape}');
    expect(screen.queryByRole('menu')).toBeNull();
    expect(trigger).toHaveFocus();
  });

  it('choosing an item runs it, closes the menu and returns focus', async () => {
    const user = userEvent.setup();
    const { trigger, onPick } = setup();
    trigger.focus();
    await user.keyboard('{ArrowDown}{Enter}');
    expect(onPick).toHaveBeenCalledWith('replace');
    expect(screen.queryByRole('menu')).toBeNull();
    expect(trigger).toHaveFocus();
  });

  it('a disabled item cannot be chosen', async () => {
    const user = userEvent.setup();
    const { trigger, onPick } = setup();
    await user.click(trigger);
    await user.click(screen.getByRole('menuitem', { name: 'Open as a copy…' }));
    expect(onPick).not.toHaveBeenCalled();
  });

  it('Tab and a click elsewhere close it without choosing anything', async () => {
    const user = userEvent.setup();
    const { trigger, onPick } = setup();
    await user.click(trigger);
    await user.tab();
    expect(screen.queryByRole('menu')).toBeNull();
    await user.click(trigger);
    await user.click(screen.getByRole('button', { name: 'After' }));
    expect(screen.queryByRole('menu')).toBeNull();
    expect(onPick).not.toHaveBeenCalled();
  });

  it('Escape closes only the menu when it sits inside a dialog', async () => {
    const user = userEvent.setup();
    const onClose = vi.fn();
    render(
      <Dialog title="Backups" onClose={onClose}>
        <Menu label="Restore" items={[{ key: 'a', label: 'Replace', onSelect: () => {} }]} />
      </Dialog>,
    );
    await user.click(screen.getByRole('button', { name: 'Restore' }));
    await user.keyboard('{Escape}');
    expect(screen.queryByRole('menu')).toBeNull();
    expect(onClose).not.toHaveBeenCalled();
    await user.keyboard('{Escape}');
    expect(onClose).toHaveBeenCalledTimes(1);
  });
});
