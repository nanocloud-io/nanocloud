import type { BackupDestination, BackupOverview, BackupSubject } from '../types';

const NOW = 1_796_000_000;

export function subject(name: string, over: Partial<BackupSubject> = {}): BackupSubject {
  return {
    kind: 'service',
    name,
    policy: null,
    health: 'ok',
    last_ok_unix: NOW - 3600,
    last_ok_id: '',
    last_run_unix: 0,
    last_failed_unix: 0,
    last_error: '',
    failures: 0,
    last_good: {
      id: '20261201T040000Z-aaaa',
      destination: 'this-disk',
      trusted: true,
      good: true,
      verify: { format: 1, result: 'verified', verified_unix: NOW, duration_ms: 1 },
    },
    held: {},
    busy: false,
    job: null,
    recipe: 'postgres',
    backupable: true,
    deleted: false,
    ...over,
  };
}

export function dest(name: string, level: number, over: Partial<BackupDestination> = {}): BackupDestination {
  return {
    name,
    type: 'folder',
    path: `/mnt/${name}`,
    level,
    level_word: ['Not backed up', 'Same disk only', 'Second disk', 'Another device', 'Off-site'][level],
    non_local: level >= 3,
    free_bytes: 100,
    total_bytes: 200,
    space_known: true,
    used_by: [],
    secrets: {},
    ...over,
  };
}

export function overview(subjects: BackupSubject[], destinations: BackupDestination[] = [dest('this-disk', 1)]): BackupOverview {
  return {
    subjects,
    destinations,
    jobs: [],
    counts: { none: 0, ok: 0, stale: 0, failing: 0, at_risk: 0 },
    deleted_use: [],
  };
}
