import { beforeEach, describe, expect, it, vi } from 'vitest';
import { render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { RestoreDialog } from './RestoreDialog';
import { restoreBackup } from '../../api';
import { formatAbsolute } from '../../backups';
import { item } from '../../test/backupFixtures';

vi.mock('../../api', () => ({ restoreBackup: vi.fn() }));

const backup = item('20261202T040200Z-ab12', { started_unix: 1_796_000_000 });

beforeEach(() => vi.resetAllMocks());

function open(over: Partial<React.ComponentProps<typeof RestoreDialog>> = {}) {
  const props = {
    service: 'db',
    backup,
    mode: 'replace' as const,
    how: 'swap' as const,
    onSwitch: vi.fn(),
    onClose: vi.fn(),
    onStarted: vi.fn(),
    ...over,
  };
  render(<RestoreDialog {...props} />);
  return { ...props, user: userEvent.setup() };
}

describe('RestoreDialog: replace', () => {
  it('says what will happen, with the backup it uses', () => {
    open();
    expect(screen.getByRole('dialog', { name: 'Replace the database in db?' })).toBeInTheDocument();
    expect(
      screen.getByText(new RegExp(`With the backup from ${formatAbsolute(1_796_000_000)} \\(2\\.1 MB, verified\\)`)),
    ).toBeInTheDocument();
    expect(screen.getByText(/Everything written since then is removed, including tables created since/)).toBeInTheDocument();
    expect(screen.getByText(/First, Nano Cloud backs up the database as it is now, so you can undo this/)).toBeInTheDocument();
  });

  it('where the old database is kept until the new is ready, apps are only cut off for a moment', () => {
    open({ how: 'swap' });
    expect(screen.getByText(/disconnected for a moment/)).toBeInTheDocument();
  });

  it('where it is not, says the database is empty while it restores', () => {
    open({ how: 'window' });
    expect(screen.getByText(/empty from the moment the swap starts until the restore ends/)).toBeInTheDocument();
    expect(screen.queryByText(/disconnected for a moment/)).toBeNull();
  });

  it('the button stays off until the service name is typed exactly', async () => {
    const { user } = open();
    const go = screen.getByRole('button', { name: 'Replace database' });
    expect(go).toBeDisabled();
    for (const wrong of ['d', 'DB', 'db ', 'dbb']) {
      await user.clear(screen.getByRole('textbox'));
      await user.type(screen.getByRole('textbox'), wrong);
      expect(go).toBeDisabled();
    }
    await user.clear(screen.getByRole('textbox'));
    await user.type(screen.getByRole('textbox'), 'db');
    expect(go).toBeEnabled();
  });

  it('replaces once the name is typed, and tells the page', async () => {
    vi.mocked(restoreBackup).mockResolvedValue({ job: 'j-1' });
    const { user, onStarted, onClose } = open();
    await user.type(screen.getByRole('textbox'), 'db');
    await user.click(screen.getByRole('button', { name: 'Replace database' }));
    await waitFor(() => expect(restoreBackup).toHaveBeenCalledWith('db', '20261202T040200Z-ab12', 'replace'));
    expect(onStarted).toHaveBeenCalledWith({ job: 'j-1' }, 'replace');
    expect(onClose).toHaveBeenCalled();
  });

  it('offers a copy instead, and says nothing is replaced', async () => {
    const { user, onSwitch } = open();
    await user.click(screen.getByRole('button', { name: /Open this backup as a copy instead/ }));
    expect(onSwitch).toHaveBeenCalledWith('copy');
  });

  it('a refusal is shown in the dialog, which stays open', async () => {
    vi.mocked(restoreBackup).mockRejectedValue(new Error('A backup or test restore of that is already queued or running.'));
    const { user, onStarted, onClose } = open();
    await user.type(screen.getByRole('textbox'), 'db');
    await user.click(screen.getByRole('button', { name: 'Replace database' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('already queued or running');
    expect(onStarted).not.toHaveBeenCalled();
    expect(onClose).not.toHaveBeenCalled();
  });

  it('one click is one restore', async () => {
    vi.mocked(restoreBackup).mockImplementation(() => new Promise(() => {}));
    const { user } = open();
    await user.type(screen.getByRole('textbox'), 'db');
    await user.dblClick(screen.getByRole('button', { name: 'Replace database' }));
    expect(restoreBackup).toHaveBeenCalledTimes(1);
  });
});

describe('RestoreDialog: copy', () => {
  it('needs no typed name: nothing is replaced', async () => {
    vi.mocked(restoreBackup).mockResolvedValue({ job: 'j-2', copy: 'app_restored_1202_ab12cd34ef56' });
    const { user, onStarted } = open({ mode: 'copy' });
    expect(screen.getByRole('dialog', { name: /as a copy/ })).toBeInTheDocument();
    expect(screen.queryByRole('textbox')).toBeNull();
    expect(screen.getByText(/Nothing is replaced/)).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: 'Open as a copy' }));
    await waitFor(() => expect(restoreBackup).toHaveBeenCalledWith('db', '20261202T040200Z-ab12', 'copy'));
    expect(onStarted).toHaveBeenCalledWith({ job: 'j-2', copy: 'app_restored_1202_ab12cd34ef56' }, 'copy');
  });

  it('a backup that is not verified is said to be', () => {
    open({
      mode: 'copy',
      backup: item('20261202T040200Z-ab12', { verify: { format: 1, result: 'not_verified', verified_unix: 1, duration_ms: 0 } }),
    });
    expect(within(screen.getByRole('dialog')).getByText(/not verified/)).toBeInTheDocument();
  });
});
