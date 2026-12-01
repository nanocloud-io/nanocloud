import { beforeEach, describe, expect, it, vi } from 'vitest';
import { render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { PolicyDialog } from './PolicyDialog';
import { previewBackupPolicy, setBackupPolicy } from '../../api';
import { formatAbsolute } from '../../backups';
import { dest } from '../../test/backupFixtures';
import type { BackupPreview } from '../../types';

vi.mock('../../api', () => ({
  previewBackupPolicy: vi.fn(),
  setBackupPolicy: vi.fn(),
}));

// Dates the browser could not have worked out for itself: a run on a night
// the clocks change, in a zone that is not the browser's.
const T = 1_774_753_200; // Sun 29 Mar 2026 04:00 in Europe/Bucharest
const preview = (over: Partial<BackupPreview> = {}): BackupPreview => ({
  sentence: 'Every night at 04:00, keep 7 daily, 4 weekly, 3 monthly',
  timezone: 'Europe/Bucharest',
  utc_offset_seconds: 7200,
  runs: [
    { at: '2026-03-28T04:00:00+02:00', unix: T - 86400 },
    { at: '2026-03-29T04:00:00+03:00', unix: T, note: 'clocks change that night; it still runs once' },
  ],
  ...over,
});
const SENTENCE = 'Every night at 04:00, keep 7 daily, 4 weekly, 3 monthly';
const destinations = [dest('this-disk', 1), dest('usb', 2), dest('nas', 3, { problem: 'Not mounted' })];
const subject = { kind: 'service' as const, name: 'db' };

beforeEach(() => {
  vi.resetAllMocks();
  vi.mocked(previewBackupPolicy).mockResolvedValue(preview());
  vi.mocked(setBackupPolicy).mockImplementation(async (kind, name, body) => ({ subject: `${kind}/${name}`, ...body, sentence: '' }));
});

function open(props: Partial<React.ComponentProps<typeof PolicyDialog>> = {}) {
  const onSaved = vi.fn();
  const onClose = vi.fn();
  render(<PolicyDialog subjects={[subject]} destinations={destinations} onClose={onClose} onSaved={onSaved} {...props} />);
  return { onSaved, onClose, user: userEvent.setup() };
}

describe('PolicyDialog', () => {
  it('starts from the database defaults: every night at 04:00, keep 7, 4 and 3, to This disk', async () => {
    open();
    expect(screen.getByRole('dialog', { name: 'Back up db' })).toBeInTheDocument();
    expect(screen.getByLabelText('Time')).toHaveValue('04:00');
    expect(screen.getByLabelText('Daily')).toHaveValue(7);
    expect(screen.getByLabelText('Weekly')).toHaveValue(4);
    expect(screen.getByLabelText('Monthly')).toHaveValue(3);
    expect(screen.getByLabelText('Where')).toHaveValue('this-disk');
    await waitFor(() =>
      expect(previewBackupPolicy).toHaveBeenCalledWith({ every: 'day', at: '04:00' }, { daily: 7, weekly: 4, monthly: 3 }),
    );
  });

  it("the sentence and the runs are the daemon's, shown in the host's zone, not worked out here", async () => {
    open();
    expect(await screen.findByText('Every night at 04:00, keep 7 daily, 4 weekly, 3 monthly')).toBeInTheDocument();
    for (const run of preview().runs)
      expect(screen.getByText(new RegExp(formatAbsolute(run.unix, 'Europe/Bucharest')))).toBeInTheDocument();
    expect(screen.getByText(/clocks change that night; it still runs once/)).toBeInTheDocument();
    expect(screen.getByText(/host time \(Europe\/Bucharest\)/)).toBeInTheDocument();
  });

  it('asks again when the time, the days or the keep counts change', async () => {
    const { user } = open();
    await screen.findByText(SENTENCE);
    await user.clear(screen.getByLabelText('Time'));
    await user.type(screen.getByLabelText('Time'), '02:30');
    await waitFor(() =>
      expect(previewBackupPolicy).toHaveBeenLastCalledWith({ every: 'day', at: '02:30' }, { daily: 7, weekly: 4, monthly: 3 }),
    );
    await user.clear(screen.getByLabelText('Daily'));
    await user.type(screen.getByLabelText('Daily'), '14');
    await waitFor(() =>
      expect(previewBackupPolicy).toHaveBeenLastCalledWith({ every: 'day', at: '02:30' }, { daily: 14, weekly: 4, monthly: 3 }),
    );
    await user.click(screen.getByRole('radio', { name: /Once a week/ }));
    await waitFor(() =>
      expect(previewBackupPolicy).toHaveBeenLastCalledWith(
        { every: 'week', at: '02:30', days: ['sun'] },
        { daily: 14, weekly: 4, monthly: 3 },
      ),
    );
    await user.selectOptions(screen.getByLabelText('Day'), 'wed');
    await waitFor(() =>
      expect(previewBackupPolicy).toHaveBeenLastCalledWith({ every: 'week', at: '02:30', days: ['wed'] }, expect.anything()),
    );
  });

  it('the check is a sentence, not a switch', () => {
    open();
    expect(screen.getByText(/Each backup is restored into a scratch copy and counted/)).toBeInTheDocument();
    expect(screen.queryByRole('checkbox')).toBeNull();
    expect(screen.queryByRole('switch')).toBeNull();
  });

  it('offers only destinations that can be used, each with how far it protects', () => {
    open();
    const where = screen.getByLabelText('Where');
    expect(
      within(where)
        .getAllByRole('option')
        .map(o => o.textContent),
    ).toEqual(['this-disk · Same disk only', 'usb · Second disk']);
  });

  it('saves the whole schedule and tells the page', async () => {
    const { user, onSaved, onClose } = open();
    await screen.findByText(SENTENCE);
    await user.selectOptions(screen.getByLabelText('Where'), 'usb');
    await user.click(screen.getByRole('button', { name: 'Save schedule' }));
    await waitFor(() =>
      expect(setBackupPolicy).toHaveBeenCalledWith('service', 'db', {
        enabled: true,
        when: { every: 'day', at: '04:00' },
        destination: 'usb',
        keep: { daily: 7, weekly: 4, monthly: 3 },
        paused: false,
      }),
    );
    expect(onSaved).toHaveBeenCalled();
    expect(onClose).toHaveBeenCalled();
  });

  it('bulk: one schedule is written for each, and the title says how many', async () => {
    const { user } = open({ subjects: [subject, { kind: 'service', name: 'shop-db' }, { kind: 'service', name: 'cache' }] });
    expect(screen.getByRole('dialog', { name: 'Back up 3 things' })).toBeInTheDocument();
    await screen.findByText(SENTENCE);
    await user.click(screen.getByRole('button', { name: 'Save schedule' }));
    await waitFor(() => expect(setBackupPolicy).toHaveBeenCalledTimes(3));
    expect(vi.mocked(setBackupPolicy).mock.calls.map(c => c[1])).toEqual(['db', 'shop-db', 'cache']);
  });

  it('bulk: when one fails it says which, and how many were saved before it', async () => {
    vi.mocked(setBackupPolicy)
      .mockResolvedValueOnce({ subject: 'service/db', sentence: '' } as never)
      .mockRejectedValueOnce(new Error('There is no destination with that name.'));
    const { user } = open({ subjects: [subject, { kind: 'service', name: 'shop-db' }] });
    await screen.findByText(SENTENCE);
    await user.click(screen.getByRole('button', { name: 'Save schedule' }));
    expect(await screen.findByText('shop-db: There is no destination with that name. (1 of 2 were saved)')).toBeInTheDocument();
  });

  it('a schedule the daemon refuses says why, and cannot be saved', async () => {
    vi.mocked(previewBackupPolicy).mockRejectedValue(new Error('At least one of daily, weekly or monthly must be above zero.'));
    open();
    expect(await screen.findByRole('alert')).toHaveTextContent('At least one of daily, weekly or monthly must be above zero.');
    expect(screen.getByRole('button', { name: 'Save schedule' })).toBeDisabled();
  });

  it('a refusal on save is shown and the dialog stays', async () => {
    vi.mocked(setBackupPolicy).mockRejectedValue(new Error('this needs a browser session, not an API token'));
    const { user, onSaved, onClose } = open();
    await screen.findByText(SENTENCE);
    await user.click(screen.getByRole('button', { name: 'Save schedule' }));
    expect(await screen.findByText(/needs a browser session/)).toBeInTheDocument();
    expect(onSaved).not.toHaveBeenCalled();
    expect(onClose).not.toHaveBeenCalled();
  });

  it('editing starts from what the subject has', async () => {
    open({
      current: {
        enabled: true,
        paused: false,
        destination: 'usb',
        when: { every: 'week', at: '03:30', days: ['fri'] },
        keep: { daily: 0, weekly: 6, monthly: 0 },
      },
    });
    expect(screen.getByRole('radio', { name: /Once a week/ })).toBeChecked();
    expect(screen.getByLabelText('Day')).toHaveValue('fri');
    expect(screen.getByLabelText('Time')).toHaveValue('03:30');
    expect(screen.getByLabelText('Where')).toHaveValue('usb');
    expect(screen.getByLabelText('Weekly')).toHaveValue(6);
  });
});
