import { describe, expect, it, vi } from 'vitest';
import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { ServiceDeleteDialog } from './ServiceDeleteDialog';

function open(backups: { count: number; bytes: number } | null, props = {}) {
  const onConfirm = vi.fn();
  const onCancel = vi.fn();
  render(<ServiceDeleteDialog name="db" backups={backups} onConfirm={onConfirm} onCancel={onCancel} {...props} />);
  return { onConfirm, onCancel, user: userEvent.setup() };
}

describe('ServiceDeleteDialog', () => {
  it('a service with no backups is the plain question, with nothing to tick', async () => {
    const { user, onConfirm } = open(null);
    expect(screen.getByRole('dialog', { name: 'Delete db?' })).toBeInTheDocument();
    expect(screen.queryByRole('checkbox')).toBeNull();
    expect(screen.queryByRole('textbox')).toBeNull();
    await user.click(screen.getByRole('button', { name: 'Delete service' }));
    expect(onConfirm).toHaveBeenCalledWith(undefined);
  });

  it('with backups it says they stay, and offers to delete them too, unticked', () => {
    open({ count: 23, bytes: 2.1 * 1024 ** 3 });
    expect(screen.getByText(/Its 23 backups \(2\.1 GB\) stay where they are, so you can still restore from them/)).toBeInTheDocument();
    expect(screen.getByRole('checkbox', { name: /Also delete its 23 backups/ })).not.toBeChecked();
  });

  it('deleting just the service is not slowed by the backups', async () => {
    const { user, onConfirm } = open({ count: 23, bytes: 1 });
    await user.click(screen.getByRole('button', { name: 'Delete service' }));
    expect(onConfirm).toHaveBeenCalledWith(undefined);
  });

  it('ticking the box wants the name typed, and the button says what it will do', async () => {
    const { user, onConfirm } = open({ count: 23, bytes: 1 });
    await user.click(screen.getByRole('checkbox', { name: /Also delete its 23 backups/ }));
    const go = screen.getByRole('button', { name: 'Delete service and backups' });
    expect(go).toBeDisabled();
    for (const wrong of ['d', 'DB', 'db ']) {
      await user.clear(screen.getByRole('textbox'));
      await user.type(screen.getByRole('textbox'), wrong);
      expect(go).toBeDisabled();
    }
    await user.clear(screen.getByRole('textbox'));
    await user.type(screen.getByRole('textbox'), 'db');
    expect(go).toBeEnabled();
    await user.click(go);
    expect(onConfirm).toHaveBeenCalledWith({ deleteBackups: true, confirm: 'db' });
  });

  it('unticking goes back to the plain delete, and the backups are not deleted', async () => {
    const { user, onConfirm } = open({ count: 23, bytes: 1 });
    await user.click(screen.getByRole('checkbox'));
    await user.click(screen.getByRole('checkbox'));
    expect(screen.queryByRole('textbox')).toBeNull();
    await user.click(screen.getByRole('button', { name: 'Delete service' }));
    expect(onConfirm).toHaveBeenCalledWith(undefined);
  });

  it('opens on Cancel, so a reflexive Enter deletes nothing', async () => {
    const { user, onConfirm } = open({ count: 3, bytes: 1 });
    expect(screen.getByRole('button', { name: 'Cancel' })).toHaveFocus();
    await user.keyboard('{Enter}');
    expect(onConfirm).not.toHaveBeenCalled();
  });
});
