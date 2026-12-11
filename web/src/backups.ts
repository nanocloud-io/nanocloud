import { formatBytes, formatRelativeTime, type BackupKey } from './design';
import type { BackupDestination, BackupHealth, BackupJob, BackupOverview, BackupSubject, BackupVerifyResult } from './types';

// What describeBackup needs to know about one machine or service. It is the
// subset of a BackupSubject the chip reads, so a service's own listing, which
// carries less, can feed it too.
export interface BackupChipInput {
  health: BackupHealth;
  last_ok_unix: number;
  failures: number;
  last_error?: string;
  policy?: { enabled: boolean; paused: boolean; when: { every: string; at: string; days?: string[] } } | null;
  job?: (Pick<BackupJob, 'action' | 'state' | 'bytes'> & Partial<Pick<BackupJob, 'step' | 'steps' | 'started_unix'>>) | null;
  // What the last good backup's test restore found; absent when it has none.
  verified?: BackupVerifyResult;
  verify_reason?: string;
  // The destination it went to, and that destination's protection level.
  destination?: string;
  level?: number;
  level_word?: string;
}

export interface BackupChipView {
  state: BackupKey;
  text: string;
  // The long form, for the tooltip.
  title: string;
}

const SAME_DISK = 'Protects against mistakes, not a dead disk.';

export const STEP_WORDS: Record<string, string> = {
  fetch: 'fetching the backup',
  before: 'taking a backup of what is there now',
  restore: 'restoring',
  dump: 'copying the database',
  upload: 'writing it to the destination',
  sign: 'signing it',
  commit: 'finishing',
  verify: 'checking it',
  prune: 'removing old backups',
};

// formatAbsolute is "Tue 2 Dec 04:02", in the host's zone when it is given.
export function formatAbsolute(unix: number, timeZone?: string): string {
  const parts = new Intl.DateTimeFormat('en-GB', {
    weekday: 'short',
    day: 'numeric',
    month: 'short',
    hour: '2-digit',
    minute: '2-digit',
    hourCycle: 'h23',
    timeZone,
  }).formatToParts(new Date(unix * 1000));
  const get = (t: string) => parts.find(p => p.type === t)?.value ?? '';
  return `${get('weekday')} ${get('day')} ${get('month')} ${get('hour')}:${get('minute')}`;
}

const ago = (unix: number) => formatRelativeTime(new Date(unix * 1000).toISOString());
const capital = (s: string) => s.charAt(0).toUpperCase() + s.slice(1);
const firstLine = (s: string) => s.split('\n')[0].trim();

// chipInputOf reads what the chip needs from a subject, and from the
// destination its last good backup is in when the caller has the list.
export function chipInputOf(s: BackupSubject, destinations: BackupDestination[] = []): BackupChipInput {
  const dest = destinations.find(d => d.name === (s.last_good?.destination ?? s.policy?.destination));
  return {
    health: s.health,
    last_ok_unix: s.last_ok_unix,
    failures: s.failures,
    last_error: s.last_error,
    policy: s.policy,
    job: s.job,
    verified: s.last_good?.verify?.result,
    verify_reason: s.last_good?.verify?.reason,
    destination: dest?.name,
    level: dest?.level,
    level_word: dest?.level_word,
  };
}

// describeBackup decides which chip a subject gets, and what it says. A job in
// progress outranks everything, since it is what is happening now; a test
// restore is not shown, because the backup it checks is already there.
export function describeBackup(i: BackupChipInput): BackupChipView {
  const lastGood = i.last_ok_unix ? `Last good backup ${formatAbsolute(i.last_ok_unix)}` : '';
  const job = i.job && (i.job.state === 'queued' || i.job.state === 'running') && i.job.action !== 'verify' ? i.job : null;

  if (job?.action === 'restore' && job.state === 'running') {
    const n = job.steps && job.step ? job.steps.indexOf(job.step) + 1 : 0;
    return {
      state: 'restoring',
      text: n > 0 ? `Restoring · step ${n} of ${job.steps!.length}` : 'Restoring',
      title: job.step ? capital(STEP_WORDS[job.step] ?? job.step) : '',
    };
  }
  if (job?.state === 'running') {
    return {
      state: 'running',
      text: job.bytes > 0 ? `Backing up · ${formatBytes(job.bytes)}` : 'Backing up',
      title: [
        job.started_unix ? `Started ${formatAbsolute(job.started_unix)}` : '',
        job.step ? capital(STEP_WORDS[job.step] ?? job.step) : '',
      ]
        .filter(Boolean)
        .join(' · '),
    };
  }
  if (job) return { state: 'queued', text: 'Backup queued', title: lastGood };

  if (i.policy?.paused)
    return { state: 'paused', text: 'Backups paused', title: [lastGood, 'The schedule is paused.'].filter(Boolean).join(' · ') };

  switch (i.health) {
    case 'failing':
    case 'at_risk': {
      const nights = i.failures >= 2 ? ` ${i.failures} nights` : '';
      const why = i.last_error ? `Last attempt failed: ${firstLine(i.last_error)}` : 'Last attempt failed';
      return { state: 'failing', text: `Backup failed${nights}`, title: [why, lastGood].filter(Boolean).join('. ') };
    }
    case 'stale':
      return {
        state: 'stale',
        text: `Last backup ${ago(i.last_ok_unix)}`,
        title: `The host was off or the schedule did not run. ${lastGood}.`,
      };
    case 'ok': {
      const verified = i.verified === 'verified';
      const where = i.destination ? `${i.destination}${i.level_word ? ` (${i.level_word})` : ''}` : '';
      const check = verified
        ? 'Verified'
        : i.verify_reason
          ? `The test restore was skipped: ${i.verify_reason}`
          : 'Not verified: no test restore has been run on it';
      const lines = [
        [lastGood, where, verified ? check : ''].filter(Boolean).join(' · '),
        verified ? '' : check,
        i.level === 1 ? SAME_DISK : '',
      ]
        .filter(Boolean)
        .join('\n');
      let text = `Backed up ${ago(i.last_ok_unix)}`;
      if (!verified) text += ' · not verified';
      return { state: verified ? 'ok' : 'unverified', text, title: lines };
    }
    case 'none':
      break;
    default:
      console.error(`unknown backup health ${JSON.stringify(i.health)}`);
      return { state: 'none', text: 'No backups', title: '' };
  }

  if (i.policy?.enabled) {
    const { every, at, days } = i.policy.when;
    const when = every === 'week' && days?.length ? `${capital(days[0])} ${at}` : `at ${at}`;
    return { state: 'first', text: `First backup ${when}`, title: 'Scheduled; nothing taken yet.' };
  }
  return { state: 'none', text: 'No backups', title: 'Not scheduled.' };
}

const LEVEL_WORDS = ['Not backed up', 'Same disk only', 'Second disk', 'Another device'];

// protectionWord is how far a destination protects, in words. The word for
// "Off-site" is deliberately missing: no destination this version can write to
// reaches it, so a level the daemon should never send reads as the highest
// word that is true.
export function protectionWord(level: number): string {
  return LEVEL_WORDS[Math.min(Math.max(Math.trunc(level) || 0, 0), LEVEL_WORDS.length - 1)];
}

// inScope is what the page counts: what exists and can be backed up. A deleted
// service's backups are kept but are not "a thing that needs backing up", and
// a VM cannot be backed up in this version.
const inScope = (s: BackupSubject) => !s.deleted && s.backupable;

export interface BackupStatus {
  total: number;
  backedUp: number;
  failing: number;
  stale: number;
  never: number;
  // How far the best backup is from being lost with this machine, in words;
  // empty while nothing has been backed up.
  protection: string;
  // What to do about it, and the gap that is always there.
  note: string;
}

// backupStatus is the facts at the top of the Backups page: how many things
// are backed up, what is wrong with the rest, and how far the best backup is
// from being lost with this machine. Null when there is nothing it could back
// up.
export function backupStatus(o: BackupOverview): BackupStatus | null {
  const things = o.subjects.filter(inScope);
  if (things.length === 0) return null;
  const count = (f: (s: BackupSubject) => boolean) => things.filter(f).length;
  const backedUp = count(s => s.health === 'ok');

  let best: BackupDestination | undefined;
  for (const s of things) {
    const d = s.last_good && o.destinations.find(x => x.name === s.last_good!.destination);
    if (d && (!best || d.level > best.level)) best = d;
  }
  const protection = best ? (best.level <= 1 ? 'Same disk only' : `${protectionWord(best.level)} (${best.name})`) : '';
  const offsite = 'Nothing is off-site yet.';
  const note =
    best && best.level <= 1 && backedUp === things.length
      ? `All of it is on the same disk as your VMs. Add a second disk or a NAS to survive a dead disk. ${offsite}`
      : offsite;

  return {
    total: things.length,
    backedUp,
    failing: count(s => s.health === 'failing' || s.health === 'at_risk'),
    stale: count(s => s.health === 'stale'),
    never: count(s => s.health === 'none'),
    protection,
    note,
  };
}

export type NeedKind = 'failing' | 'stale' | 'none' | 'unreachable';

export interface NeedsYouItem {
  kind: NeedKind;
  name: string;
  // The daemon's own words for what is wrong, when it gave any.
  reason?: string;
}

// needsYou is what the page puts at the top and the sidebar counts: backups
// that are failing or out of date, things nobody has scheduled, and
// destinations that cannot be reached. Worst first.
export function needsYou(o: BackupOverview): NeedsYouItem[] {
  const things = o.subjects.filter(inScope);
  const of = (kind: NeedKind, f: (s: BackupSubject) => boolean, reason?: (s: BackupSubject) => string | undefined) =>
    things.filter(f).map(s => ({ kind, name: s.name, reason: reason?.(s) || undefined }));
  return [
    ...of(
      'failing',
      s => s.health === 'failing' || s.health === 'at_risk',
      s => s.last_error,
    ),
    ...of('stale', s => s.health === 'stale'),
    ...of('none', s => s.health === 'none' && !s.policy),
    ...o.destinations.filter(d => d.problem).map(d => ({ kind: 'unreachable' as const, name: d.name, reason: d.problem })),
  ];
}

// scheduleWords is when a subject is backed up, in the page's words.
export function scheduleWords(
  policy: { enabled: boolean; when: { every: string; at: string; days?: string[] } } | null | undefined,
): string {
  if (!policy) return 'None';
  const { every, at, days } = policy.when;
  if (every === 'week') return `Weekly${days?.length ? ` on ${days.map(capital).join(', ')}` : ''} at ${at}`;
  return `Nightly at ${at}`;
}

// whereWords is where a subject's backups are and how far that protects.
export function whereWords(s: BackupSubject, destinations: BackupDestination[]): string {
  const name = s.last_good?.destination ?? s.policy?.destination;
  if (!name) return '—';
  const d = destinations.find(x => x.name === name);
  return d ? `${name} · ${protectionWord(d.level)}` : name;
}

// spaceWords is a destination's room. A full one says how full, in bytes, so
// "0 free" is never read as a missing figure.
export function spaceWords(d: Pick<BackupDestination, 'space_known' | 'free_bytes' | 'total_bytes'>): string {
  if (!d.space_known) return 'Free space unknown';
  if (d.free_bytes === 0) return `Full: 0 bytes free of ${formatBytes(d.total_bytes, 0)}`;
  return `${formatBytes(d.free_bytes, 0)} free of ${formatBytes(d.total_bytes, 0)}`;
}

export type SubjectFilter = 'all' | 'failing' | 'none' | 'deleted';

// filterSubjects is the rows the table shows. Things that no longer exist are
// only under Deleted, where their backups are still listed.
export function filterSubjects(o: BackupOverview, f: SubjectFilter): BackupSubject[] {
  switch (f) {
    case 'deleted':
      return o.subjects.filter(s => s.deleted);
    case 'failing':
      return o.subjects.filter(s => !s.deleted && (s.health === 'failing' || s.health === 'at_risk'));
    case 'none':
      return o.subjects.filter(s => !s.deleted && s.health === 'none');
    default:
      return o.subjects.filter(s => !s.deleted);
  }
}

// A destination's name: what the daemon accepts, mirrored here so a bad one is
// refused before anything is tested.
export const DESTINATION_NAME_PATTERN = /^[a-z]([a-z0-9-]{0,30}[a-z0-9])?$/;

// sandboxPath is the folder the daemon's service sandbox refused, when that is
// why a destination failed its test: the message then names it as the line to
// allow in a systemd drop-in. null for any other failure.
export function sandboxPath(message: string): string | null {
  return /ReadWritePaths=(\S+)/.exec(message)?.[1] ?? null;
}

// keptAs is why a backup exists: who asked for it. The daemon does not say
// which retention slot keeps an old one, so this is the trigger, in words.
export function keptAs(trigger: string | undefined): string {
  switch (trigger) {
    case 'schedule':
      return 'Scheduled';
    case 'manual':
      return 'Manual';
    case 'before-restore':
      return 'Before restore';
    default:
      return trigger ? capital(trigger.replace(/-/g, ' ')) : '—';
  }
}

// roughCount is a row count the way a person says it, for what is an estimate.
export function roughCount(n: number): string {
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(1)} M`;
  if (n >= 1_000) return `${Math.round(n / 1_000)} k`;
  return String(n);
}

// checkWords is what a backup's test restore found, in one or two words.
export function checkWords(b: { trusted: boolean; verify?: { result: BackupVerifyResult } }): string {
  if (!b.trusted) return 'Not trusted';
  switch (b.verify?.result) {
    case 'verified':
      return 'Verified';
    case 'not_verified':
      return 'Not verified';
    case 'failed':
      return 'Check failed';
    default:
      return '—';
  }
}

// stepSentence is what a job is doing now, as a short capitalised line.
export function stepSentence(step: string): string {
  return capital(STEP_WORDS[step] ?? step);
}

// idUnix is when a backup was started, read from its id (20261202T040000Z-ab12),
// for one the list does not carry a time for.
export function idUnix(id: string): number {
  const m = /^(\d{4})(\d{2})(\d{2})T(\d{2})(\d{2})(\d{2})Z/.exec(id);
  return m ? Math.floor(Date.UTC(+m[1], +m[2] - 1, +m[3], +m[4], +m[5], +m[6]) / 1000) : 0;
}

const UNDO_FOR = 24 * 3600;

// undoOffered is whether the banner after a restore is still there: for a day,
// or until the next good scheduled backup, whichever comes first. After that
// the database has moved on and putting the old one back would lose more.
export function undoOffered(undo: { at_unix: number } | null | undefined, lastOkUnix: number, nowUnix: number): boolean {
  return !!undo && nowUnix - undo.at_unix < UNDO_FOR && lastOkUnix <= undo.at_unix;
}

// backupCommands are what the command palette offers for backups: the page,
// and a backup now for each service that can be backed up and is not already
// being worked on.
export function backupCommands(
  o: BackupOverview | null,
  h: { goToBackups: () => void; backUp: (name: string) => void },
): { id: string; label: string; hint?: string; run: () => void }[] {
  return [
    { id: 'go-backups', label: 'Go to Backups', run: h.goToBackups },
    ...(o?.subjects ?? [])
      .filter(s => s.kind === 'service' && s.backupable && !s.deleted && !s.busy)
      .map(s => ({ id: `backup-${s.name}`, label: `Back up ${s.name} now`, hint: 'Backups', run: () => h.backUp(s.name) })),
  ];
}
