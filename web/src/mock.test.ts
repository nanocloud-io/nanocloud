import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  MOCK_SNAPSHOTS,
  MOCK_VMS,
  mockBackupOverview,
  mockBackupsOf,
  mockCreateVM,
  mockDeleteVM,
  mockSetPower,
  mockSnapshotChange,
} from './mock';
import { chipInputOf, describeBackup } from './backups';
import { BACKUP_META } from './design';

// The public demo has no daemon, so these are what make its actions stick.
describe('mock VM actions', () => {
  afterEach(() => vi.useRealTimers());

  it('lists a created VM, booting until it has an address', () => {
    vi.useFakeTimers();
    mockCreateVM({
      name: 'new-one',
      image_id: 'c1',
      vcpus: 2,
      memory_mb: 2048,
      disk_gb: 20,
      pool_name: 'local-ssd',
      network_mode: 'nat',
      username: 'me',
    });
    const vm = MOCK_VMS.find(v => v.name === 'new-one')!;
    expect(vm).toMatchObject({ status: 'running', phase: 'booting', os: 'ubuntu', pool_path: '/var/lib/nano/images' });
    vi.runAllTimers();
    expect(vm.phase).toBe('ready');
    expect(vm.ip).toMatch(/^192\.168\.122\./);
    expect(() =>
      mockCreateVM({ ...vm, image_id: 'c1', vcpus: 2, disk_gb: 20, pool_name: 'local-ssd', network_mode: 'nat', username: 'me' }),
    ).toThrow(/already exists/);
  });

  it('keeps a stopped VM stopped, and a deleted one gone', () => {
    mockSetPower('vm1', false);
    expect(MOCK_VMS.find(v => v.id === 'vm1')).toMatchObject({ status: 'stopped', phase: 'stopped' });
    mockDeleteVM('vm1');
    expect(MOCK_VMS.some(v => v.id === 'vm1')).toBe(false);
  });

  it('a VM that stops while booting does not come up ready', () => {
    vi.useFakeTimers();
    mockSetPower('vm3', true);
    mockSetPower('vm3', false);
    vi.runAllTimers();
    expect(MOCK_VMS.find(v => v.id === 'vm3')!.phase).toBe('stopped');
  });

  it('adds and removes snapshots', () => {
    mockSnapshotChange('vm4', 'create', 'before-upgrade');
    expect(MOCK_SNAPSHOTS.vm4[0].name).toBe('before-upgrade');
    mockSnapshotChange('vm4', 'delete', 'before-upgrade');
    expect(MOCK_SNAPSHOTS.vm4.map(s => s.name)).toEqual(['base']);
  });
});

describe('mock backups', () => {
  it('shows every chip state, so the design can be judged without a daemon', () => {
    const states = new Set(mockBackupOverview().subjects.map(s => describeBackup(chipInputOf(s)).state));
    for (const key of Object.keys(BACKUP_META)) expect(states, key).toContain(key);
  });

  it('includes the ugly cases: a 60-character name, a destination with no room, an unreachable one, deleted subjects', () => {
    const o = mockBackupOverview();
    expect(o.subjects.some(s => s.name.length >= 60)).toBe(true);
    expect(o.subjects.some(s => s.kind === 'service' && s.name.length === 40)).toBe(true);
    expect(o.destinations.some(d => d.space_known && d.free_bytes === 0)).toBe(true);
    expect(o.destinations.some(d => d.problem)).toBe(true);
    expect(o.subjects.filter(s => s.deleted).length).toBeGreaterThanOrEqual(2);
    expect(o.deleted_use.length).toBeGreaterThan(0);
  });

  it('counts subjects by health', () => {
    const o = mockBackupOverview();
    const total = Object.values(o.counts).reduce((a, b) => a + b, 0);
    expect(total).toBe(o.subjects.length);
  });

  it('lists 99 backups for one subject, and none for a subject nobody has backed up', () => {
    expect(mockBackupsOf('service', 'pg-dev').backups).toHaveLength(99);
    expect(mockBackupsOf('service', 'never-backed-up').backups).toHaveLength(0);
  });

  it('every backup is a distinct id on a known destination', () => {
    const l = mockBackupsOf('service', 'pg-dev');
    expect(new Set(l.backups.map(b => b.id)).size).toBe(l.backups.length);
    const names = new Set(mockBackupOverview().destinations.map(d => d.name));
    for (const b of l.backups) expect(names.has(b.destination)).toBe(true);
  });
});
