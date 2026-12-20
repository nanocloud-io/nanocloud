import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { BackupNudge } from './BackupNudge';
import { dest, overview, subject } from '../../test/backupFixtures';

vi.mock('../../api', () => ({
  previewBackupPolicy: vi.fn().mockResolvedValue({ sentence: 'Every night at 04:00', timezone: 'UTC', utc_offset_seconds: 0, runs: [] }),
  setBackupPolicy: vi.fn(),
}));

const bare = (name: string, over = {}) => subject(name, { health: 'none', last_ok_unix: 0, last_good: null, policy: null, ...over });
const policy = {
  subject: 'service/x',
  enabled: true,
  when: { every: 'day' as const, at: '04:00' },
  destination: 'this-disk',
  keep: { daily: 7, weekly: 4, monthly: 3 },
  paused: false,
  sentence: '',
};

beforeEach(() => localStorage.clear());
afterEach(() => vi.restoreAllMocks());

const show = (o = overview([bare('db')], [dest('this-disk', 1)])) => render(<BackupNudge overview={o} onChanged={vi.fn()} />);

describe('BackupNudge', () => {
  it('says which database has no backups and offers to schedule it', async () => {
    show();
    expect(screen.getByText('db has no backups.')).toBeInTheDocument();
    await userEvent.setup().click(screen.getByRole('button', { name: 'Back it up nightly' }));
    expect(screen.getByRole('dialog', { name: 'Back up db' })).toBeInTheDocument();
  });

  it.each([
    ['a schedule', bare('db', { policy })],
    ['a backup', subject('db')],
    ['a service that cannot be backed up', bare('db', { backupable: false })],
    ['one that is gone', bare('db', { deleted: true, backupable: false })],
    ['a VM', bare('db', { kind: 'vm', backupable: false })],
  ])('says nothing for %s', (_, s) => {
    show(overview([s]));
    expect(screen.queryByText(/has no backups/)).toBeNull();
  });

  it('says nothing before the overview is known', () => {
    render(<BackupNudge overview={null} onChanged={vi.fn()} />);
    expect(screen.queryByText(/has no backups/)).toBeNull();
  });

  it('can be dismissed, and stays dismissed on the next visit', async () => {
    const { unmount } = show();
    await userEvent.setup().click(screen.getByRole('button', { name: 'Dismiss' }));
    expect(screen.queryByText(/has no backups/)).toBeNull();
    unmount();
    show();
    expect(screen.queryByText(/has no backups/)).toBeNull();
  });

  it('a dismissed one does not hide another database that has none', async () => {
    show(overview([bare('db'), bare('shop')], [dest('this-disk', 1)]));
    await userEvent.setup().click(screen.getByRole('button', { name: 'Dismiss' }));
    expect(screen.getByText('shop has no backups.')).toBeInTheDocument();
  });

  it('storage that refuses to be written still lets it be dismissed, for this visit', async () => {
    vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => {
      throw new Error('quota');
    });
    show();
    await userEvent.setup().click(screen.getByRole('button', { name: 'Dismiss' }));
    expect(screen.queryByText(/has no backups/)).toBeNull();
  });

  it('storage that refuses to be read still shows it', () => {
    vi.spyOn(Storage.prototype, 'getItem').mockImplementation(() => {
      throw new Error('denied');
    });
    show();
    expect(screen.getByText('db has no backups.')).toBeInTheDocument();
  });
});
