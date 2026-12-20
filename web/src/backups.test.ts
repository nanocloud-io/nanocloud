import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  backupCommands,
  backupStatus,
  describeBackup,
  filterSubjects,
  idUnix,
  undoOffered,
  scheduleWords,
  spaceWords,
  whereWords,
  needsYou,
  protectionWord,
  type BackupChipInput,
} from './backups';
import { dest, overview, subject } from './test/backupFixtures';

const NOW = Date.UTC(2026, 11, 2, 12, 0, 0);
const ago = (seconds: number) => Math.floor(NOW / 1000) - seconds;

afterEach(() => vi.useRealTimers());

function at(input: Partial<BackupChipInput>) {
  vi.useFakeTimers();
  vi.setSystemTime(NOW);
  return describeBackup({ health: 'none', last_ok_unix: 0, failures: 0, ...input });
}

describe('describeBackup', () => {
  it.each<[string, Partial<BackupChipInput>, string, string]>([
    ['a verified backup', { health: 'ok', last_ok_unix: ago(4 * 3600), verified: 'verified' }, 'ok', 'Backed up 4h ago'],
    [
      'one nobody test-restored',
      { health: 'ok', last_ok_unix: ago(4 * 3600), verified: 'not_verified' },
      'unverified',
      'Backed up 4h ago · not verified',
    ],
    ['one with no record of a check', { health: 'ok', last_ok_unix: ago(4 * 3600) }, 'unverified', 'Backed up 4h ago · not verified'],
    [
      'on the same disk: the row stays short, the tooltip says it',
      { health: 'ok', last_ok_unix: ago(4 * 3600), verified: 'verified', level: 1 },
      'ok',
      'Backed up 4h ago',
    ],
    [
      'both caveats',
      { health: 'ok', last_ok_unix: ago(3 * 86400), verified: 'not_verified', level: 1 },
      'unverified',
      'Backed up 3d ago · not verified',
    ],
    ['stale', { health: 'stale', last_ok_unix: ago(3 * 86400) }, 'stale', 'Last backup 3d ago'],
    ['failing one night', { health: 'failing', last_ok_unix: ago(86400), failures: 1 }, 'failing', 'Backup failed'],
    ['failing three nights', { health: 'at_risk', last_ok_unix: ago(3 * 86400), failures: 3 }, 'failing', 'Backup failed 3 nights'],
    ['never backed up, no schedule', { health: 'none' }, 'none', 'No backups'],
    [
      'never backed up, nightly',
      { health: 'none', policy: { enabled: true, paused: false, when: { every: 'day', at: '04:00' } } },
      'first',
      'First backup at 04:00',
    ],
    [
      'never backed up, weekly',
      { health: 'none', policy: { enabled: true, paused: false, when: { every: 'week', at: '03:30', days: ['sun'] } } },
      'first',
      'First backup Sun 03:30',
    ],
    [
      'paused',
      { health: 'ok', last_ok_unix: ago(3600), policy: { enabled: true, paused: true, when: { every: 'day', at: '04:00' } } },
      'paused',
      'Backups paused',
    ],
    ['queued', { health: 'ok', last_ok_unix: ago(3600), job: { action: 'backup', state: 'queued', bytes: 0 } }, 'queued', 'Backup queued'],
    [
      'running with bytes',
      { health: 'ok', last_ok_unix: ago(3600), job: { action: 'backup', state: 'running', bytes: 1.3 * 1024 ** 3 } },
      'running',
      'Backing up · 1.3 GB',
    ],
    ['running with nothing yet', { health: 'none', job: { action: 'backup', state: 'running', bytes: 0 } }, 'running', 'Backing up'],
    [
      'restoring',
      {
        health: 'ok',
        last_ok_unix: ago(3600),
        job: { action: 'restore', state: 'running', bytes: 0, step: 'restore', steps: ['fetch', 'before', 'restore'] },
      },
      'restoring',
      'Restoring · step 3 of 3',
    ],
    [
      'a test restore is not a backup',
      { health: 'ok', last_ok_unix: ago(3600), verified: 'verified', job: { action: 'verify', state: 'running', bytes: 0 } },
      'ok',
      'Backed up 1h ago',
    ],
  ])('%s', (_, input, state, text) => {
    expect(at(input)).toMatchObject({ state, text });
  });

  it('a job that has finished does not show', () => {
    expect(
      at({ health: 'ok', last_ok_unix: ago(60), verified: 'verified', job: { action: 'backup', state: 'succeeded', bytes: 5 } }),
    ).toMatchObject({
      state: 'ok',
    });
  });

  it('an unknown health is "No backups", and says so on the console, never "Backed up"', () => {
    const err = vi.spyOn(console, 'error').mockImplementation(() => {});
    expect(at({ health: 'mystery' as never, last_ok_unix: ago(60) })).toMatchObject({ state: 'none', text: 'No backups' });
    expect(err).toHaveBeenCalled();
    err.mockRestore();
  });

  it('the tooltip carries the long form: the level in words and the reason a check was skipped', () => {
    const d = at({
      health: 'ok',
      last_ok_unix: ago(4 * 3600),
      verified: 'not_verified',
      verify_reason: 'there was not room in the VM',
      level: 1,
      level_word: 'Same disk only',
      destination: 'This disk',
    });
    expect(d.title).toContain('This disk (Same disk only)');
    expect(d.title).toContain('The test restore was skipped: there was not room in the VM');
    expect(d.title).toContain('Protects against mistakes, not a dead disk.');
  });

  it('an error line shows the first line of the detail and the last good time', () => {
    const d = at({ health: 'failing', last_ok_unix: ago(2 * 86400), failures: 1, last_error: 'not mounted: /mnt/nas\nsecond line' });
    expect(d.title).toContain('not mounted: /mnt/nas');
    expect(d.title).not.toContain('second line');
    expect(d.title).toMatch(/Last good/);
  });
});

describe('backupStatus', () => {
  const onNas = (name: string) => subject(name, { last_good: { ...subject(name).last_good!, destination: 'nas' } });
  const both = [dest('this-disk', 1), dest('nas', 3)];
  const bare = (name: string) => subject(name, { health: 'none', last_ok_unix: 0, last_good: null });

  it('everything fine, all on the same disk: says so and what would help', () => {
    expect(backupStatus(overview([subject('db'), subject('shop')]))).toEqual({
      total: 2,
      backedUp: 2,
      failing: 0,
      stale: 0,
      never: 0,
      protection: 'Same disk only',
      note: 'All of it is on the same disk as your VMs. Add a second disk or a NAS to survive a dead disk. Nothing is off-site yet.',
    });
  });

  it('everything fine with a NAS: names the best protection and the destination', () => {
    expect(backupStatus(overview([subject('db'), onNas('shop')], both))).toMatchObject({
      backedUp: 2,
      protection: 'Another device (nas)',
      note: 'Nothing is off-site yet.',
    });
  });

  it('mixed: each kind of trouble is counted on its own', () => {
    const o = overview(
      [
        subject('a'),
        subject('b'),
        onNas('c'),
        subject('d', { health: 'at_risk', failures: 3 }),
        subject('e', { health: 'stale' }),
        bare('f'),
        bare('g'),
      ],
      both,
    );
    expect(backupStatus(o)).toMatchObject({ total: 7, backedUp: 3, failing: 1, stale: 1, never: 2, protection: 'Another device (nas)' });
  });

  it('does not advise a second disk while something is still failing', () => {
    const o = overview([subject('a'), subject('b', { health: 'failing', failures: 1 })]);
    expect(backupStatus(o)?.note).toBe('Nothing is off-site yet.');
  });

  it('counts only what can be backed up and still exists', () => {
    const o = overview([
      subject('db'),
      subject('gone', { deleted: true, health: 'ok' }),
      subject('vm', { kind: 'vm', backupable: false, health: 'none', last_ok_unix: 0, last_good: null }),
    ]);
    expect(backupStatus(o)).toMatchObject({ total: 1, backedUp: 1, never: 0 });
  });

  it('says nothing when there is nothing it could back up', () => {
    expect(backupStatus(overview([]))).toBeNull();
    expect(backupStatus(overview([subject('vm', { kind: 'vm', backupable: false })]))).toBeNull();
  });

  it('with nothing backed up yet there is no protection to name', () => {
    expect(backupStatus(overview([bare('db')]))?.protection).toBe('');
  });
});

describe('protectionWord', () => {
  it.each([
    [0, 'Not backed up'],
    [1, 'Same disk only'],
    [2, 'Second disk'],
    [3, 'Another device'],
  ])('level %i is %s', (level, word) => expect(protectionWord(level)).toBe(word));

  it('never says Off-site: no destination Phase A can write to reaches it', () => {
    expect(protectionWord(4)).not.toMatch(/off-site/i);
    const st = backupStatus(
      overview([subject('db', { last_good: { ...subject('db').last_good!, destination: 'far' } })], [dest('far', 4)]),
    );
    expect(`${st?.protection} ${st?.note}`.replace('Nothing is off-site yet.', '')).not.toMatch(/off-site/i);
  });
});

describe('needsYou', () => {
  it('lists failing, out of date, unscheduled and unreachable, worst first, and nothing else', () => {
    const o = overview(
      [
        subject('fine'),
        subject('old', { health: 'stale' }),
        subject('bad', { health: 'at_risk', failures: 3, last_error: 'Not mounted' }),
        subject('bare', { health: 'none', last_ok_unix: 0, last_good: null, policy: null }),
        subject('soon', {
          health: 'none',
          last_ok_unix: 0,
          last_good: null,
          policy: {
            subject: 'service/soon',
            enabled: true,
            when: { every: 'day', at: '04:00' },
            destination: 'this-disk',
            keep: { daily: 7, weekly: 4, monthly: 3 },
            paused: false,
            sentence: '',
          },
        }),
        subject('gone', { deleted: true, health: 'failing' }),
      ],
      [dest('this-disk', 1), dest('nas', 3, { problem: 'Not mounted' })],
    );
    expect(needsYou(o).map(n => `${n.kind}:${n.name}`)).toEqual(['failing:bad', 'stale:old', 'none:bare', 'unreachable:nas']);
  });

  it('is empty when everything is fine', () => {
    expect(needsYou(overview([subject('db')]))).toEqual([]);
  });
});

describe('scheduleWords', () => {
  it.each([
    [{ every: 'day' as const, at: '04:00' }, 'Nightly at 04:00'],
    [{ every: 'week' as const, at: '03:30', days: ['sun'] }, 'Weekly on Sun at 03:30'],
    [{ every: 'week' as const, at: '03:30' }, 'Weekly at 03:30'],
  ])('%o is %s', (when, words) => expect(scheduleWords({ enabled: true, when })).toBe(words));

  it('no schedule is a dash, not a guess', () => {
    expect(scheduleWords(null)).toBe('None');
  });
});

describe('whereWords', () => {
  it('names the destination and says how far it protects, in words', () => {
    const o = overview([subject('db')], [dest('this-disk', 1), dest('nas', 3)]);
    expect(whereWords(o.subjects[0], o.destinations)).toBe('this-disk · Same disk only');
    const onNas = subject('db', { last_good: { ...subject('db').last_good!, destination: 'nas' } });
    expect(whereWords(onNas, o.destinations)).toBe('nas · Another device');
  });

  it('falls back to where the schedule sends it, then to a dash', () => {
    const o = overview([], [dest('nas', 3)]);
    const planned = subject('db', {
      last_good: null,
      policy: {
        subject: 'service/db',
        enabled: true,
        when: { every: 'day', at: '04:00' },
        destination: 'nas',
        keep: { daily: 1, weekly: 0, monthly: 0 },
        paused: false,
        sentence: '',
      },
    });
    expect(whereWords(planned, o.destinations)).toBe('nas · Another device');
    expect(whereWords(subject('x', { last_good: null }), o.destinations)).toBe('—');
  });

  it('a destination the daemon sent as Off-site is not called that', () => {
    const o = overview([], [dest('far', 4)]);
    expect(whereWords(subject('db', { last_good: { ...subject('db').last_good!, destination: 'far' } }), o.destinations)).not.toMatch(
      /off-site/i,
    );
  });
});

describe('spaceWords', () => {
  it.each([
    [dest('a', 1, { free_bytes: 179 * 1024 ** 3, total_bytes: 220 * 1024 ** 3 }), '179 GB free of 220 GB'],
    [dest('a', 1, { free_bytes: 0, total_bytes: 500 * 1024 ** 3 }), 'Full: 0 bytes free of 500 GB'],
    [dest('a', 3, { space_known: false, free_bytes: 0, total_bytes: 0 }), 'Free space unknown'],
  ])('%#', (d, words) => expect(spaceWords(d)).toBe(words));
});

describe('filterSubjects', () => {
  const o = overview([
    subject('fine'),
    subject('bad', { health: 'failing', failures: 1 }),
    subject('worse', { health: 'at_risk', failures: 3 }),
    subject('bare', { health: 'none', last_ok_unix: 0, last_good: null }),
    subject('gone', { deleted: true, backupable: false }),
    subject('vm', { kind: 'vm', backupable: false, health: 'none', last_ok_unix: 0, last_good: null }),
  ]);
  const names = (f: Parameters<typeof filterSubjects>[1]) => filterSubjects(o, f).map(s => s.name);

  it('"all" is what exists; deleted things are only under Deleted', () => {
    expect(names('all')).toEqual(['fine', 'bad', 'worse', 'bare', 'vm']);
    expect(names('deleted')).toEqual(['gone']);
  });

  it('failing includes the ones at risk; none is what has no backup', () => {
    expect(names('failing')).toEqual(['bad', 'worse']);
    expect(names('none')).toEqual(['bare', 'vm']);
  });
});

describe('idUnix', () => {
  it('reads the time a backup was started from its id', () => {
    expect(idUnix('20261202T040200Z-ab12')).toBe(Date.UTC(2026, 11, 2, 4, 2, 0) / 1000);
  });
  it('is zero for what is not an id', () => {
    expect(idUnix('nonsense')).toBe(0);
  });
});

describe('undoOffered', () => {
  const at = 1_800_000_000;
  const undo = { at_unix: at };
  it('is there for a day after a restore', () => {
    expect(undoOffered(undo, at - 5000, at + 3600)).toBe(true);
    expect(undoOffered(undo, at - 5000, at + 24 * 3600 - 1)).toBe(true);
  });
  it('is gone after a day', () => {
    expect(undoOffered(undo, at - 5000, at + 24 * 3600)).toBe(false);
  });
  it('is gone once a good backup has been taken since', () => {
    expect(undoOffered(undo, at + 1, at + 3600)).toBe(false);
  });
  it('is not there when there was no restore', () => {
    expect(undoOffered(null, 0, at)).toBe(false);
  });
});

describe('backupCommands', () => {
  const ran: string[] = [];
  const handlers = { goToBackups: () => ran.push('go'), backUp: (n: string) => ran.push(`back up ${n}`) };

  it('always offers the way to the Backups page', () => {
    const cmds = backupCommands(null, handlers);
    expect(cmds.map(c => c.label)).toEqual(['Go to Backups']);
  });

  it('offers a backup now for each service that can be backed up and is not busy', () => {
    const o = overview([
      subject('db'),
      subject('busy', { busy: true }),
      subject('gone', { deleted: true, backupable: false }),
      subject('vm', { kind: 'vm', backupable: false }),
    ]);
    expect(backupCommands(o, handlers).map(c => c.label)).toEqual(['Go to Backups', 'Back up db now']);
  });

  it('runs what it says', () => {
    ran.length = 0;
    const o = overview([subject('db')]);
    for (const c of backupCommands(o, handlers)) c.run();
    expect(ran).toEqual(['go', 'back up db']);
  });
});
