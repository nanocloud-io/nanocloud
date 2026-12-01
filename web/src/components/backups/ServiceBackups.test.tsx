import { beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { ServiceBackups } from './ServiceBackups';
import {
  backUpNow,
  cancelBackupJob,
  dropRestoredCopy,
  fetchBackupsOf,
  pauseBackupPolicy,
  restoreBackup,
  undoRestoreBackup,
} from '../../api';
import { dest, item, overview, subject } from '../../test/backupFixtures';
import type { BackupItem, BackupList, BackupPolicy, BackupSubject } from '../../types';

vi.mock('../../api', () => ({
  fetchBackupsOf: vi.fn(),
  backUpNow: vi.fn(),
  pauseBackupPolicy: vi.fn(),
  cancelBackupJob: vi.fn(),
  restoreBackup: vi.fn(),
  undoRestoreBackup: vi.fn(),
  dropRestoredCopy: vi.fn(),
  previewBackupPolicy: vi.fn().mockResolvedValue({ sentence: 'Every night at 04:00', timezone: 'UTC', utc_offset_seconds: 0, runs: [] }),
  setBackupPolicy: vi.fn(),
}));

const policy: BackupPolicy = {
  subject: 'service/db',
  enabled: true,
  paused: false,
  when: { every: 'day', at: '04:00' },
  destination: 'this-disk',
  keep: { daily: 7, weekly: 4, monthly: 3 },
  sentence: 'Every night at 04:00, keep 7 daily, 4 weekly, 3 monthly',
};
const list = (backups: BackupItem[], over: Partial<BackupList> = {}): BackupList => ({
  backups,
  truncated: false,
  unreachable: [],
  replace: 'swap',
  undo: null,
  ...over,
});

beforeEach(() => {
  vi.resetAllMocks();
  vi.mocked(fetchBackupsOf).mockResolvedValue(list([]));
});

function open(s: BackupSubject, l: BackupList, onChanged = vi.fn()) {
  vi.mocked(fetchBackupsOf).mockResolvedValue(l);
  const o = overview([s], [dest('this-disk', 1), dest('usb', 2)]);
  render(<ServiceBackups subject={s} overview={o} onChanged={onChanged} />);
  return { onChanged, user: userEvent.setup() };
}

const three = [
  item('20261202T040000Z-aaaa'),
  item('20261201T154000Z-bbbb', { trigger: 'before-restore', verify: undefined }),
  item('20261130T040000Z-cccc', {
    trigger: 'manual',
    verify: { format: 1, result: 'not_verified', reason: 'there was not room in the VM', verified_unix: 1, duration_ms: 0 },
  }),
];

describe('ServiceBackups', () => {
  it('the header is facts: the last good backup, what its check found, where it is and the schedule', async () => {
    open(subject('db', { policy, last_good: three[0] }), list(three));
    const head = await screen.findByRole('region', { name: 'Last backup' });
    expect(within(head).getByText('Last good backup').nextSibling).toHaveTextContent(/2\.1 MB/);
    expect(within(head).getByText('Check').nextSibling).toHaveTextContent(
      'Verified: restored into a scratch copy, 14 tables, about 1.2 M rows',
    );
    expect(within(head).getByText('Where').nextSibling).toHaveTextContent('this-disk · Same disk only');
    expect(within(head).getByText('Schedule').nextSibling).toHaveTextContent('Every night at 04:00, keep 7 daily, 4 weekly, 3 monthly');
  });

  it('a check that was skipped says why; one that was never run says so', async () => {
    const s = subject('db', {
      policy,
      last_good: item('x', {
        verify: { format: 1, result: 'not_verified', reason: 'there was not room in the VM', verified_unix: 1, duration_ms: 0 },
      }),
    });
    open(s, list(three));
    const head = await screen.findByRole('region', { name: 'Last backup' });
    expect(within(head).getByText('Check').nextSibling).toHaveTextContent(
      'Not verified: the test restore was skipped, there was not room in the VM',
    );
  });

  it('lists every backup with who asked for it and what its check found', async () => {
    open(subject('db', { policy }), list(three));
    const rows = await screen.findAllByRole('row');
    const body = rows.filter(r => within(r).queryAllByRole('columnheader').length === 0);
    expect(body).toHaveLength(3);
    expect(within(body[0]).getByText('Scheduled')).toBeInTheDocument();
    expect(within(body[0]).getByText('Verified')).toBeInTheDocument();
    expect(within(body[1]).getByText('Before restore')).toBeInTheDocument();
    expect(within(body[2]).getByText('Manual')).toBeInTheDocument();
    expect(within(body[2]).getByText('Not verified')).toBeInTheDocument();
    expect(screen.getByRole('heading', { name: 'Backups (3)' })).toBeInTheDocument();
  });

  it('a backup this box cannot vouch for shows only why, and no figures', async () => {
    const bad = {
      id: '20261129T040000Z-dddd',
      destination: 'this-disk',
      trusted: false,
      good: false,
      problem: "This backup's record was not signed by this box, so it cannot be restored.",
    };
    open(subject('db', { policy }), list([three[0], bad]));
    const row = (await screen.findByText(/was not signed by this box/)).closest('[role="row"]') as HTMLElement;
    expect(within(row).getByText('Not trusted')).toBeInTheDocument();
    expect(within(row).queryByText(/MB/)).toBeNull();
  });

  it('shows the newest twenty of many, and the rest on request', async () => {
    const many = Array.from({ length: 99 }, (_, i) => item(`2026120${(i % 9) + 1}T040000Z-${i.toString(16).padStart(4, '0')}`));
    const { user } = open(subject('db', { policy }), list(many));
    await screen.findByRole('heading', { name: 'Backups (99)' });
    const count = () => screen.getAllByRole('row').filter(r => within(r).queryAllByRole('columnheader').length === 0).length;
    expect(count()).toBe(20);
    await user.click(screen.getByRole('button', { name: 'Show all 99' }));
    expect(count()).toBe(99);
  });

  it('with none yet: says so and offers the two ways to begin', async () => {
    open(subject('db', { policy: null, health: 'none', last_ok_unix: 0, last_good: null }), list([]));
    expect(await screen.findByText(/No backups of db yet/)).toBeInTheDocument();
    expect(screen.getAllByRole('button', { name: 'Set up a schedule' }).length).toBeGreaterThan(0);
    expect(screen.getAllByRole('button', { name: 'Back up now' }).length).toBeGreaterThan(0);
  });

  it('Back up now asks for a backup, then tells the page', async () => {
    vi.mocked(backUpNow).mockResolvedValue({ job: 'j-1' });
    const { user, onChanged } = open(subject('db', { policy }), list(three));
    await user.click(await screen.findByRole('button', { name: 'Back up now' }));
    expect(backUpNow).toHaveBeenCalledWith('service', 'db');
    await waitFor(() => expect(onChanged).toHaveBeenCalled());
  });

  it('while a job runs it shows its step and can be cancelled, and Back up now is off', async () => {
    vi.mocked(cancelBackupJob).mockResolvedValue();
    const job = {
      id: 'j-9',
      kind: 'service',
      action: 'backup' as const,
      subject: 'db',
      trigger: 'manual',
      state: 'running' as const,
      steps: ['dump', 'upload', 'sign', 'commit'],
      step: 'dump',
      bytes: 1.3 * 1024 ** 3,
      attempt: 1,
      queued_unix: 1,
      started_unix: 1,
    };
    const { user, onChanged } = open(subject('db', { policy, busy: true, job }), list(three));
    const row = await screen.findByRole('status', { name: 'Backup in progress' });
    expect(within(row).getByText(/Backing up · 1\.3 GB/)).toBeInTheDocument();
    expect(within(row).getByText('Copying the database')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Back up now' })).toBeDisabled();
    await user.click(within(row).getByRole('button', { name: 'Cancel' }));
    expect(cancelBackupJob).toHaveBeenCalledWith('j-9');
    await waitFor(() => expect(onChanged).toHaveBeenCalled());
  });

  it('pauses and resumes the schedule', async () => {
    vi.mocked(pauseBackupPolicy).mockResolvedValue({ ...policy, paused: true });
    const { user } = open(subject('db', { policy }), list(three));
    await user.click(await screen.findByRole('button', { name: 'Pause' }));
    expect(pauseBackupPolicy).toHaveBeenCalledWith('service', 'db', true);
  });

  it('a paused schedule offers Resume', async () => {
    vi.mocked(pauseBackupPolicy).mockResolvedValue(policy);
    const { user } = open(subject('db', { policy: { ...policy, paused: true } }), list(three));
    await user.click(await screen.findByRole('button', { name: 'Resume' }));
    expect(pauseBackupPolicy).toHaveBeenCalledWith('service', 'db', false);
  });

  it('Edit opens the schedule as it is', async () => {
    const { user } = open(
      subject('db', { policy: { ...policy, destination: 'usb', when: { every: 'week', at: '03:30', days: ['fri'] } } }),
      list(three),
    );
    await user.click(await screen.findByRole('button', { name: 'Edit schedule' }));
    expect(screen.getByRole('dialog', { name: 'Back up db' })).toBeInTheDocument();
    expect(screen.getByLabelText('Day')).toHaveValue('fri');
    expect(screen.getByLabelText('Where')).toHaveValue('usb');
  });

  it('what is in a backup is the text the manifest carries, kept folded until asked', async () => {
    const withText = [
      item('20261202T040000Z-aaaa', {
        includes: 'The app database, its tables and data.',
        excludes: 'Users and passwords, other databases.',
      }),
    ];
    const { user } = open(subject('db', { policy }), list(withText));
    const more = await screen.findByText("What's in this backup");
    const details = more.closest('details') as HTMLDetailsElement;
    expect(details.open).toBe(false);
    await user.click(more);
    expect(within(details).getByText('The app database, its tables and data.')).toBeInTheDocument();
    expect(within(details).getByText('Users and passwords, other databases.')).toBeInTheDocument();
  });

  it('names a destination that could not be read, and says the list is cut when it is', async () => {
    open(subject('db', { policy }), list(three, { unreachable: ['nas'], truncated: true }));
    expect(await screen.findByText(/Could not read nas/)).toBeInTheDocument();
    expect(screen.getByText(/Only the newest are listed/)).toBeInTheDocument();
  });

  describe('restoring', () => {
    const now = Math.floor(Date.now() / 1000);

    it('every backup has a Restore menu with Replace and Open as a copy; one this box cannot vouch for has none', async () => {
      const bad = { id: '20261129T040000Z-dddd', destination: 'this-disk', trusted: false, good: false, problem: 'not signed' };
      const { user } = open(subject('db', { policy }), list([three[0], bad]));
      const menus = await screen.findAllByRole('button', { name: /^Restore the backup from/ });
      expect(menus).toHaveLength(1);
      await user.click(menus[0]);
      expect(screen.getByRole('menuitem', { name: 'Replace the database…' })).toBeInTheDocument();
      expect(screen.getByRole('menuitem', { name: 'Open as a copy…' })).toBeInTheDocument();
    });

    it('Replace is not offered for a backup whose check failed', async () => {
      const failed = item('20261201T040000Z-eeee', { verify: { format: 1, result: 'failed', verified_unix: 1, duration_ms: 1 } });
      const { user } = open(subject('db', { policy }), list([failed]));
      await user.click(await screen.findByRole('button', { name: /^Restore the backup from/ }));
      expect(screen.getByRole('menuitem', { name: 'Replace the database…' })).toBeDisabled();
      expect(screen.getByRole('menuitem', { name: 'Open as a copy…' })).toBeEnabled();
    });

    it('Replace asks for the name, restores, and tells the page', async () => {
      vi.mocked(restoreBackup).mockResolvedValue({ job: 'j-1' });
      const { user, onChanged } = open(subject('db', { policy }), list(three));
      await user.click((await screen.findAllByRole('button', { name: /^Restore the backup from/ }))[0]);
      await user.click(screen.getByRole('menuitem', { name: 'Replace the database…' }));
      await user.type(screen.getByRole('textbox'), 'db');
      await user.click(screen.getByRole('button', { name: 'Replace database' }));
      await waitFor(() => expect(restoreBackup).toHaveBeenCalledWith('db', '20261202T040000Z-aaaa', 'replace'));
      expect(onChanged).toHaveBeenCalled();
    });

    it('while a restore runs the steps are shown, not the backup chip', async () => {
      const job = {
        id: 'j-r',
        kind: 'service',
        action: 'restore' as const,
        subject: 'db',
        trigger: 'manual',
        state: 'running' as const,
        steps: ['fetch', 'before', 'restore'],
        step: 'restore',
        mode: 'replace' as const,
        bytes: 0,
        attempt: 1,
        queued_unix: 1,
      };
      open(subject('db', { policy, busy: true, job }), list(three));
      const steps = await screen.findByRole('status', { name: 'Restore in progress' });
      expect(within(steps).getByText(/Backed up the database as it is now/)).toBeInTheDocument();
      expect(screen.queryByRole('status', { name: 'Backup in progress' })).toBeNull();
    });

    it('a restore leaves a banner to undo it, for a day', async () => {
      vi.mocked(undoRestoreBackup).mockResolvedValue({ job: 'j-u' });
      const undo = { backup_id: '20261202T094200Z-be0f', destination: 'this-disk', restored_id: three[0].id, at_unix: now - 3600 };
      const { user, onChanged } = open(subject('db', { policy, last_ok_unix: now - 7200 }), list(three, { undo }));
      const banner = await screen.findByRole('status', { name: 'Restore done' });
      expect(within(banner).getByText(/Restored from .* at .*\. Not right\?/)).toBeInTheDocument();
      await user.click(within(banner).getByRole('button', { name: 'Undo restore' }));
      await user.click(within(screen.getByRole('dialog', { name: 'Undo the restore?' })).getByRole('button', { name: 'Undo restore' }));
      await waitFor(() => expect(undoRestoreBackup).toHaveBeenCalledWith('db'));
      expect(onChanged).toHaveBeenCalled();
    });

    it('the banner is gone after a day, and once a good backup has been taken since', async () => {
      const old = { backup_id: 'x', destination: 'this-disk', restored_id: three[0].id, at_unix: now - 25 * 3600 };
      open(subject('db', { policy, last_ok_unix: now - 30 * 3600 }), list(three, { undo: old }));
      await screen.findByRole('heading', { name: 'Backups (3)' });
      expect(screen.queryByRole('status', { name: 'Restore done' })).toBeNull();
      cleanup();
      const fresh = { backup_id: 'x', destination: 'this-disk', restored_id: three[0].id, at_unix: now - 3600 };
      open(subject('db', { policy, last_ok_unix: now - 60 }), list(three, { undo: fresh }));
      await screen.findByRole('heading', { name: 'Backups (3)' });
      expect(screen.queryByRole('status', { name: 'Restore done' })).toBeNull();
    });

    it('an opened copy shows the command to bring a table across, with no password in it, and can be deleted', async () => {
      const copy = 'app_restored_1202_ab12cd34ef56';
      vi.mocked(restoreBackup).mockResolvedValue({
        job: 'j-c',
        copy,
        connect: `psql -h <host> -p <port> -U app ${copy}`,
        copy_back: `pg_dump -h <host> -p <port> -U app -t <table> ${copy} | psql -h <host> -p <port> -U app app`,
      });
      vi.mocked(dropRestoredCopy).mockResolvedValue();
      const { user } = open(subject('db', { policy }), list(three));
      await user.click((await screen.findAllByRole('button', { name: /^Restore the backup from/ }))[0]);
      await user.click(screen.getByRole('menuitem', { name: 'Open as a copy…' }));
      await user.click(screen.getByRole('button', { name: 'Open as a copy' }));
      const card = await screen.findByRole('region', { name: `A copy is open: ${copy}` });
      const cmd = within(card).getByText(/pg_dump -h <host>/);
      expect(cmd.textContent).not.toMatch(/password|PGPASSWORD|:\/\/[^@]*:[^@]*@/i);
      await user.click(within(card).getByRole('button', { name: 'Delete the copy' }));
      await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Delete the copy' }));
      await waitFor(() => expect(dropRestoredCopy).toHaveBeenCalledWith('db', copy));
      await waitFor(() => expect(screen.queryByRole('region', { name: `A copy is open: ${copy}` })).toBeNull());
    });
  });
});
