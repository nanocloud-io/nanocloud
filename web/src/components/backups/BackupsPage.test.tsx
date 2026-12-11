import { beforeEach, describe, expect, it, vi } from 'vitest';
import { render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { BackupsPage } from './BackupsPage';
import { dest, overview, subject } from '../../test/backupFixtures';
import { previewBackupPolicy, removeBackupDestination, testBackupDestination } from '../../api';
import type { NanoEvent, Service } from '../../types';

vi.mock('../../api', () => ({
  testBackupDestination: vi.fn(),
  addBackupDestination: vi.fn(),
  editBackupDestination: vi.fn(),
  removeBackupDestination: vi.fn(),
  previewBackupPolicy: vi.fn().mockResolvedValue({ sentence: 'Every night at 04:00', timezone: 'UTC', utc_offset_seconds: 0, runs: [] }),
  setBackupPolicy: vi.fn(),
}));

beforeEach(() => {
  vi.resetAllMocks();
  vi.mocked(previewBackupPolicy).mockResolvedValue({ sentence: 'Every night at 04:00', timezone: 'UTC', utc_offset_seconds: 0, runs: [] });
});

function svc(name: string, recipe_name: string): Service {
  return { name, recipe: recipe_name.toLowerCase(), recipe_name } as Service;
}

describe('BackupsPage', () => {
  it('opens with the facts about how safe everything is', () => {
    render(
      <BackupsPage overview={overview([subject('db'), subject('shop')])} error={null} services={[]} events={[]} onChanged={() => {}} />,
    );
    expect(screen.getByRole('heading', { level: 1, name: 'Backups' })).toBeInTheDocument();
    const status = screen.getByRole('region', { name: 'Status' });
    expect(within(status).getByText('Backed up').nextSibling).toHaveTextContent('2 of 2');
    expect(within(status).getByText('Best protection').nextSibling).toHaveTextContent('Same disk only');
    expect(within(status).getByText(/Add a second disk or a NAS to survive a dead disk/)).toBeInTheDocument();
    expect(within(status).queryByText('Failing')).toBeNull();
  });

  it('a row for a kind of trouble appears only when there is some, and failing is red', () => {
    const o = overview([
      subject('a'),
      subject('b', { health: 'failing', failures: 1 }),
      subject('c', { health: 'stale' }),
      subject('d', { health: 'none', last_ok_unix: 0, last_good: null }),
    ]);
    render(<BackupsPage overview={o} error={null} services={[]} events={[]} onChanged={() => {}} />);
    const status = screen.getByRole('region', { name: 'Status' });
    expect(within(status).getByText('Failing').nextSibling).toHaveStyle({ color: 'var(--nd-danger)' });
    expect(within(status).getByText('Out of date').nextSibling).toHaveTextContent('1');
    expect(within(status).getByText('Never backed up').nextSibling).toHaveTextContent('1');
  });

  it('nothing set up: says so, and lists the database services first', () => {
    const o = overview([
      subject('db', { health: 'none', last_ok_unix: 0, last_good: null }),
      subject('shop-db', { health: 'none', last_ok_unix: 0, last_good: null, recipe: 'mysql' }),
    ]);
    render(
      <BackupsPage
        overview={o}
        error={null}
        services={[svc('db', 'PostgreSQL'), svc('shop-db', 'MySQL')]}
        events={[]}
        onChanged={() => {}}
      />,
    );
    expect(screen.getByRole('heading', { name: 'Nothing is backed up yet' })).toBeInTheDocument();
    expect(screen.getByText(/db \(PostgreSQL\) and shop-db \(MySQL\) hold data that can't be rebuilt/)).toBeInTheDocument();
    expect(screen.getByText('Choose where they go')).toBeInTheDocument();
    expect(screen.getByText('Check the first one')).toBeInTheDocument();
  });

  it('a service the list does not know is named without guessing its kind', () => {
    const o = overview([subject('db', { health: 'none', last_ok_unix: 0, last_good: null })]);
    render(<BackupsPage overview={o} error={null} services={[]} events={[]} onChanged={() => {}} />);
    expect(screen.getByText(/^db holds data that can't be rebuilt/)).toBeInTheDocument();
  });

  it('nothing set up and no database service: still says what backups can cover', () => {
    render(<BackupsPage overview={overview([])} error={null} services={[]} events={[]} onChanged={() => {}} />);
    expect(screen.getByRole('heading', { name: 'Nothing is backed up yet' })).toBeInTheDocument();
    expect(screen.getByText(/Databases you launch from Services appear here/)).toBeInTheDocument();
  });

  it('never calls anything Off-site as a level, even for a destination that claims it', () => {
    const o = overview([subject('db', { last_good: { ...subject('db').last_good!, destination: 'far' } })], [dest('far', 4)]);
    const { container } = render(<BackupsPage overview={o} error={null} services={[]} events={[]} onChanged={() => {}} />);
    expect(container.textContent!.replace('Nothing is off-site yet.', '')).not.toMatch(/off-site/i);
  });

  it('a failed read says so and keeps the heading', () => {
    render(<BackupsPage overview={null} error="HTTP 500" services={[]} events={[]} onChanged={() => {}} />);
    expect(screen.getByRole('alert')).toHaveTextContent("Couldn't load backups: HTTP 500");
    expect(screen.getByRole('heading', { level: 1, name: 'Backups' })).toBeInTheDocument();
  });

  it('while it loads, says so instead of claiming nothing is backed up', () => {
    render(<BackupsPage overview={null} error={null} services={[]} events={[]} onChanged={() => {}} />);
    expect(screen.getByText('Loading backups…')).toBeInTheDocument();
    expect(screen.queryByText(/Nothing is backed up/)).toBeNull();
  });

  describe('below the status', () => {
    const policy = {
      subject: 'service/x',
      enabled: true,
      when: { every: 'day' as const, at: '04:00' },
      destination: 'this-disk',
      keep: { daily: 7, weekly: 4, monthly: 3 },
      paused: false,
      sentence: '',
    };
    const mixed = overview(
      [
        subject('fine', { policy }),
        subject('bad', {
          health: 'at_risk',
          failures: 3,
          last_error: "Not mounted: /mnt/nas is there but the disk behind it isn't.",
          policy,
        }),
        subject('bare', { health: 'none', last_ok_unix: 0, last_good: null }),
        subject('gone', { deleted: true, backupable: false, policy: null }),
      ],
      [dest('this-disk', 1), dest('nas', 3, { problem: 'Not mounted', used_by: ['bad'] })],
    );
    const show = (o = mixed, events: NanoEvent[] = []) =>
      render(<BackupsPage overview={o} error={null} services={[]} events={events} onChanged={() => {}} />);

    it('"Needs you" lists what is wrong, with the daemon\'s own reason, and is absent when nothing is', () => {
      const { unmount } = show();
      const needs = screen.getByRole('region', { name: 'Needs you' });
      expect(within(needs).getByText('bad')).toBeInTheDocument();
      expect(within(needs).getByText(/Not mounted: \/mnt\/nas is there/)).toBeInTheDocument();
      expect(within(needs).getByText('bare')).toBeInTheDocument();
      expect(within(needs).queryByText('fine')).toBeNull();
      unmount();
      show(overview([subject('fine', { policy })]));
      expect(screen.queryByRole('region', { name: 'Needs you' })).toBeNull();
    });

    it('"Everything" shows each thing with its state in words, when it runs, and where it goes', () => {
      show();
      const row = screen.getByText('fine').closest('[role="row"]') as HTMLElement;
      expect(within(row).getByText(/Backed up/)).toBeInTheDocument();
      expect(within(row).getByText('Nightly at 04:00')).toBeInTheDocument();
      expect(within(row).getByText('this-disk · Same disk only')).toBeInTheDocument();
      expect(within(screen.getByRole('region', { name: 'Everything' })).queryByText('gone')).toBeNull();
    });

    it('the filter narrows the rows, and Deleted shows only what no longer exists', async () => {
      show();
      const everything = screen.getByRole('region', { name: 'Everything' });
      await userEvent.setup().click(within(everything).getByRole('radio', { name: /Deleted/ }));
      expect(within(everything).getByText('gone')).toBeInTheDocument();
      expect(within(everything).queryByText('fine')).toBeNull();
      await userEvent.setup().click(within(everything).getByRole('radio', { name: /Failing/ }));
      expect(within(everything).getByText('bad')).toBeInTheDocument();
      expect(within(everything).queryByText('fine')).toBeNull();
    });

    it('destinations are shown with the protection word, the room, and why one cannot be used', () => {
      show();
      const dests = screen.getByRole('region', { name: 'Destinations' });
      expect(within(dests).getByText('Same disk only')).toBeInTheDocument();
      expect(within(dests).getByText('Another device')).toBeInTheDocument();
      expect(within(dests).getByText('Not mounted')).toBeInTheDocument();
      expect(within(dests).getByText('Used by bad')).toBeInTheDocument();
    });

    it('a destination the daemon calls Off-site is not shown as one', () => {
      show(overview([subject('db')], [dest('far', 4)]));
      expect(within(screen.getByRole('region', { name: 'Destinations' })).queryByText(/off-site/i)).toBeNull();
    });

    it('activity is only the backup events', () => {
      const ev = (seq: number, kind: string, message: string): NanoEvent => ({
        seq,
        at: new Date().toISOString(),
        level: 'info',
        kind,
        message,
      });
      // The feed shows its newest line, so the one that must not appear is the newer.
      show(mixed, [ev(1, 'backup.succeeded', 'backup finished'), ev(2, 'vm.restarted', 'restarted')]);
      const act = screen.getByRole('region', { name: 'Activity' });
      expect(within(act).getByText(/backup finished/)).toBeInTheDocument();
      expect(within(act).queryByText(/restarted/)).toBeNull();
    });
  });

  describe('destinations can be added, tested, moved and removed', () => {
    const withUsed = overview(
      [subject('db', { held: { nas: { backups: 23, bytes: 1, oldest_unix: 1 } } })],
      [dest('this-disk', 1), dest('nas', 2, { used_by: ['db', 'web-01', 'cache'] }), dest('usb', 2)],
    );
    const show = (o = withUsed, onChanged = vi.fn()) => {
      render(<BackupsPage overview={o} error={null} services={[]} events={[]} onChanged={onChanged} />);
      return { onChanged, dests: screen.getByRole('region', { name: 'Destinations' }), user: userEvent.setup() };
    };

    it('Add destination opens the dialog', async () => {
      const { dests, user } = show();
      await user.click(within(dests).getByRole('button', { name: 'Add destination' }));
      expect(screen.getByRole('dialog', { name: 'Add a destination' })).toBeInTheDocument();
    });

    it('Edit and Remove are not offered for This disk, which is built in', () => {
      const { dests } = show();
      expect(within(dests).queryByRole('button', { name: 'Edit this-disk' })).toBeNull();
      expect(within(dests).queryByRole('button', { name: 'Remove this-disk' })).toBeNull();
      expect(within(dests).getByRole('button', { name: 'Test this-disk' })).toBeInTheDocument();
    });

    it('Remove is refused while a schedule uses it, and says which', async () => {
      const { dests, user } = show();
      await user.click(within(dests).getByRole('button', { name: 'Remove nas' }));
      expect(within(dests).getByText('Used by 3 schedules: db, web-01, cache. Move them first.')).toBeInTheDocument();
      expect(removeBackupDestination).not.toHaveBeenCalled();
      expect(screen.queryByRole('dialog')).toBeNull();
    });

    it('Remove asks first, says the backups stay, and then removes it', async () => {
      vi.mocked(removeBackupDestination).mockResolvedValue();
      const { dests, user, onChanged } = show(
        overview([subject('db', { held: { usb: { backups: 23, bytes: 1, oldest_unix: 1 } } })], [dest('this-disk', 1), dest('usb', 2)]),
      );
      await user.click(within(dests).getByRole('button', { name: 'Remove usb' }));
      const ask = screen.getByRole('dialog', { name: 'Remove usb?' });
      expect(within(ask).getByText(/The 23 backups in it stay where they are/)).toBeInTheDocument();
      await user.click(within(ask).getByRole('button', { name: 'Remove destination' }));
      expect(removeBackupDestination).toHaveBeenCalledWith('usb');
      expect(onChanged).toHaveBeenCalled();
    });

    it('Cancel at the question removes nothing', async () => {
      const { dests, user } = show();
      await user.click(within(dests).getByRole('button', { name: 'Remove usb' }));
      await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Cancel' }));
      expect(removeBackupDestination).not.toHaveBeenCalled();
    });

    it('Test says what it found beside the destination', async () => {
      vi.mocked(testBackupDestination).mockResolvedValue({
        ok: false,
        message: "Not mounted: /mnt/usb is there but the disk behind it isn't.",
        at_unix: 0,
        level: 0,
        level_word: '',
        non_local: false,
        free_bytes: 0,
        total_bytes: 0,
        space_known: false,
      });
      const { dests, user } = show();
      await user.click(within(dests).getByRole('button', { name: 'Test usb' }));
      expect(await within(dests).findByText(/Not mounted: \/mnt\/usb is there/)).toBeInTheDocument();
      expect(testBackupDestination).toHaveBeenCalledWith({ name: 'usb' });
    });
  });

  it('the empty state lets you use this disk or add a folder', async () => {
    const o = overview([subject('db', { health: 'none', last_ok_unix: 0, last_good: null })]);
    render(<BackupsPage overview={o} error={null} services={[]} events={[]} onChanged={() => {}} />);
    await userEvent.setup().click(screen.getByRole('button', { name: 'Add a folder' }));
    expect(screen.getByRole('dialog', { name: 'Add a destination' })).toBeInTheDocument();
    expect(screen.getByRole('radio', { name: /A folder/ })).toBeChecked();
  });

  it('"Use this disk" opens the dialog with This disk chosen', async () => {
    const o = overview([subject('db', { health: 'none', last_ok_unix: 0, last_good: null })]);
    render(<BackupsPage overview={o} error={null} services={[]} events={[]} onChanged={() => {}} />);
    await userEvent.setup().click(screen.getByRole('button', { name: 'Use this disk' }));
    expect(screen.getByRole('radio', { name: /This disk/ })).toBeChecked();
  });

  it('an unscheduled thing in "Needs you" can be given a schedule from there', async () => {
    const o = overview([subject('bare', { health: 'none', last_ok_unix: 0, last_good: null }), subject('fine')]);
    // nothing is set up for "bare", but "fine" has been backed up, so this is not the empty state
    render(<BackupsPage overview={o} error={null} services={[]} events={[]} onChanged={() => {}} />);
    await userEvent.setup().click(screen.getByRole('button', { name: 'Set up a schedule for bare' }));
    expect(screen.getByRole('dialog', { name: 'Back up bare' })).toBeInTheDocument();
  });

  it('the empty state backs up every database at once', async () => {
    const bare = (n: string) => subject(n, { health: 'none', last_ok_unix: 0, last_good: null });
    render(<BackupsPage overview={overview([bare('db'), bare('shop-db')])} error={null} services={[]} events={[]} onChanged={() => {}} />);
    await userEvent.setup().click(screen.getByRole('button', { name: 'Back up all 2 nightly' }));
    expect(screen.getByRole('dialog', { name: 'Back up 2 things' })).toBeInTheDocument();
  });
});
