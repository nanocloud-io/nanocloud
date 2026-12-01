import { formatBytes, formatRelativeTime, type BackupKey } from './design';
import type { BackupDestination, BackupHealth, BackupJob, BackupSubject, BackupVerifyResult } from './types';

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

const STEP_WORDS: Record<string, string> = {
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
