import { beforeEach, describe, expect, it, vi } from 'vitest';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { DestinationDialog } from './DestinationDialog';
import { addBackupDestination, editBackupDestination, testBackupDestination } from '../../api';
import { dest } from '../../test/backupFixtures';
import type { BackupTestResult } from '../../types';

vi.mock('../../api', () => ({
  testBackupDestination: vi.fn(),
  addBackupDestination: vi.fn(),
  editBackupDestination: vi.fn(),
}));

const pass = (over: Partial<BackupTestResult> = {}): BackupTestResult => ({
  ok: true,
  message: 'Writable and readable.',
  at_unix: 0,
  level: 2,
  level_word: 'Second disk',
  non_local: false,
  free_bytes: 400 * 1024 ** 3,
  total_bytes: 1024 ** 4,
  space_known: true,
  ...over,
});
const fail = (message: string, over: Partial<BackupTestResult> = {}): BackupTestResult =>
  pass({ ok: false, message, level: 0, level_word: 'Not backed up', ...over });

beforeEach(() => vi.resetAllMocks());

async function openFolder(onSaved = vi.fn(), onClose = vi.fn()) {
  const user = userEvent.setup();
  render(<DestinationDialog existing={[dest('this-disk', 1)]} onClose={onClose} onSaved={onSaved} />);
  await user.click(screen.getByRole('radio', { name: /A folder/ }));
  await user.click(screen.getByRole('button', { name: 'Next' }));
  return user;
}

describe('DestinationDialog', () => {
  it('offers This disk and a folder, and nothing it cannot do yet', () => {
    render(<DestinationDialog existing={[]} onClose={vi.fn()} onSaved={vi.fn()} />);
    expect(screen.getAllByRole('radio').map(r => r.closest('label')?.querySelector('.cv-choice-title')?.textContent)).toEqual([
      'This diskSame disk only',
      'A folder',
    ]);
    expect(screen.queryByText(/S3|NAS|SFTP|Off-site/i)).toBeNull();
  });

  it('Save stays off until the test passes for the path as it is now', async () => {
    vi.mocked(testBackupDestination).mockResolvedValue(pass());
    const user = await openFolder();
    await user.type(screen.getByLabelText('Name'), 'usb');
    await user.type(screen.getByLabelText('Folder'), '/mnt/usb/backups');
    const save = screen.getByRole('button', { name: 'Save destination' });
    expect(save).toBeDisabled();

    await user.click(screen.getByRole('button', { name: 'Test' }));
    await screen.findByText(/Second disk/);
    expect(testBackupDestination).toHaveBeenCalledWith({ path: '/mnt/usb/backups' });
    expect(save).toBeEnabled();

    await user.type(screen.getByLabelText('Folder'), 'x');
    expect(save).toBeDisabled();
  });

  it("a failed test says why, with the daemon's words, and cannot be saved", async () => {
    vi.mocked(testBackupDestination).mockResolvedValue(
      fail("The folder is there but the disk behind it isn't mounted. Nothing was written."),
    );
    const user = await openFolder();
    await user.type(screen.getByLabelText('Name'), 'usb');
    await user.type(screen.getByLabelText('Folder'), '/mnt/unmounted');
    await user.click(screen.getByRole('button', { name: 'Test' }));
    expect(await screen.findByText(/disk behind it isn't mounted/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Save destination' })).toBeDisabled();
    expect(addBackupDestination).not.toHaveBeenCalled();
  });

  it('a sandbox refusal shows the drop-in to add, with a copy button', async () => {
    const message =
      "nano-cloud cannot write to /srv/backups: permission denied. If the directory is fine, the service's sandbox is refusing it; allow it with:\n  sudo systemctl edit nanocloud   # add the two lines:\n  [Service]\n  ReadWritePaths=/srv/backups\nthen: sudo systemctl restart nanocloud";
    vi.mocked(testBackupDestination).mockResolvedValue(fail(message));
    const user = await openFolder();
    await user.type(screen.getByLabelText('Name'), 'srv');
    await user.type(screen.getByLabelText('Folder'), '/srv/backups');
    await user.click(screen.getByRole('button', { name: 'Test' }));
    expect(await screen.findByText('ReadWritePaths=/srv/backups')).toBeInTheDocument();
    expect(screen.getAllByRole('button', { name: /^Copy/ }).length).toBeGreaterThan(0);
    expect(screen.getByText(/sudo systemctl restart nanocloud/)).toBeInTheDocument();
  });

  it("a folder that can leave this box is refused in the daemon's words", async () => {
    const msg =
      "This disk can be carried away or is shared over the network, so its backups must be encrypted. Nano Cloud can't encrypt backups yet in this version.";
    vi.mocked(testBackupDestination).mockResolvedValue(fail(msg, { non_local: true, level: 3, level_word: 'Another device' }));
    const user = await openFolder();
    await user.type(screen.getByLabelText('Name'), 'nas');
    await user.type(screen.getByLabelText('Folder'), '/mnt/nas');
    await user.click(screen.getByRole('button', { name: 'Test' }));
    expect(await screen.findByText(/must be encrypted/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Save destination' })).toBeDisabled();
  });

  it('saves the name and path, then tells the page', async () => {
    vi.mocked(testBackupDestination).mockResolvedValue(pass());
    vi.mocked(addBackupDestination).mockResolvedValue(dest('usb', 2));
    const onSaved = vi.fn();
    const user = await openFolder(onSaved);
    await user.type(screen.getByLabelText('Name'), 'usb');
    await user.type(screen.getByLabelText('Folder'), '/mnt/usb');
    await user.click(screen.getByRole('button', { name: 'Test' }));
    await screen.findByText(/Second disk/);
    await user.click(screen.getByRole('button', { name: 'Save destination' }));
    await waitFor(() => expect(addBackupDestination).toHaveBeenCalledWith('usb', '/mnt/usb'));
    expect(onSaved).toHaveBeenCalled();
  });

  it('refuses a name the daemon would, before testing anything', async () => {
    const user = await openFolder();
    await user.type(screen.getByLabelText('Name'), 'My Disk');
    await user.type(screen.getByLabelText('Folder'), '/mnt/x');
    expect(screen.getByRole('button', { name: 'Test' })).toBeDisabled();
    expect(screen.getByText(/lowercase letters, digits and '-'/)).toBeInTheDocument();
  });

  it('a name already taken is refused', async () => {
    const user = userEvent.setup();
    render(<DestinationDialog existing={[dest('this-disk', 1), dest('usb', 2)]} onClose={vi.fn()} onSaved={vi.fn()} />);
    await user.click(screen.getByRole('radio', { name: /A folder/ }));
    await user.click(screen.getByRole('button', { name: 'Next' }));
    await user.type(screen.getByLabelText('Name'), 'usb');
    expect(screen.getByText(/already a destination called usb/)).toBeInTheDocument();
  });

  it('This disk has nothing to save: it is tested, and the result is the answer', async () => {
    vi.mocked(testBackupDestination).mockResolvedValue(pass({ level: 1, level_word: 'Same disk only' }));
    const onClose = vi.fn();
    const user = userEvent.setup();
    render(<DestinationDialog existing={[]} initial="this-disk" onClose={onClose} onSaved={vi.fn()} />);
    await user.click(screen.getByRole('button', { name: 'Next' }));
    expect(await screen.findByText(/Same disk only/)).toBeInTheDocument();
    expect(testBackupDestination).toHaveBeenCalledWith({ name: 'this-disk' });
    expect(addBackupDestination).not.toHaveBeenCalled();
    await user.click(screen.getByRole('button', { name: 'Done' }));
    expect(onClose).toHaveBeenCalled();
  });

  it('editing moves the folder: the name is fixed and the path is tested again', async () => {
    vi.mocked(testBackupDestination).mockResolvedValue(pass());
    vi.mocked(editBackupDestination).mockResolvedValue(dest('usb', 2));
    const onSaved = vi.fn();
    const user = userEvent.setup();
    render(
      <DestinationDialog edit={dest('usb', 2, { path: '/mnt/usb' })} existing={[dest('usb', 2)]} onClose={vi.fn()} onSaved={onSaved} />,
    );
    expect(screen.queryByLabelText('Name')).toBeNull();
    expect(screen.getByLabelText('Folder')).toHaveValue('/mnt/usb');
    expect(screen.getByRole('button', { name: 'Save destination' })).toBeDisabled();
    await user.click(screen.getByRole('button', { name: 'Test' }));
    await screen.findByText(/Second disk/);
    await user.click(screen.getByRole('button', { name: 'Save destination' }));
    await waitFor(() => expect(editBackupDestination).toHaveBeenCalledWith('usb', '/mnt/usb'));
    expect(onSaved).toHaveBeenCalled();
  });

  it('a refusal on save is shown and the dialog stays open', async () => {
    vi.mocked(testBackupDestination).mockResolvedValue(pass());
    vi.mocked(addBackupDestination).mockRejectedValue(new Error('this needs a browser session, not an API token'));
    const onSaved = vi.fn();
    const user = await openFolder(onSaved);
    await user.type(screen.getByLabelText('Name'), 'usb');
    await user.type(screen.getByLabelText('Folder'), '/mnt/usb');
    await user.click(screen.getByRole('button', { name: 'Test' }));
    await screen.findByText(/Second disk/);
    await user.click(screen.getByRole('button', { name: 'Save destination' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('this needs a browser session');
    expect(onSaved).not.toHaveBeenCalled();
  });
});
