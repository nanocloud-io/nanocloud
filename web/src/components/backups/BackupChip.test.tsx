import { afterEach, describe, expect, it, vi } from 'vitest';
import { render, screen } from '@testing-library/react';
import { BackupChip } from './BackupChip';
import { BACKUP_META } from '../../design';

afterEach(() => vi.restoreAllMocks());

describe('BackupChip', () => {
  it.each(Object.entries(BACKUP_META))('renders %s with its own words', (key, meta) => {
    render(<BackupChip state={key} />);
    expect(screen.getByText(meta.label)).toBeInTheDocument();
  });

  it('shows the text it is given in place of the label, and the long form as a tooltip', () => {
    render(<BackupChip state="ok" text="Backed up 4h ago" title="Last good backup Tue 2 Dec 04:02" />);
    expect(screen.getByText('Backed up 4h ago').closest('[title]')).toHaveAttribute('title', 'Last good backup Tue 2 Dec 04:02');
  });

  it('an unknown state reads "No backups", logs, and is never "Backed up"', () => {
    const err = vi.spyOn(console, 'error').mockImplementation(() => {});
    render(<BackupChip state="bogus" />);
    expect(screen.getByText('No backups')).toBeInTheDocument();
    expect(screen.queryByText(/Backed up/)).toBeNull();
    expect(err).toHaveBeenCalled();
  });

  it('green is only for a backup a restore proved', () => {
    const green = Object.entries(BACKUP_META)
      .filter(([, m]) => `${m.color}${m.bg}${m.dot}`.includes('--nd-ready'))
      .map(([k]) => k);
    expect(green).toEqual(['ok']);
  });

  it('only progress pulses', () => {
    const pulsing = Object.entries(BACKUP_META)
      .filter(([, m]) => m.pulse)
      .map(([k]) => k)
      .sort();
    expect(pulsing).toEqual(['restoring', 'running']);
  });

  it('"No backups" has no dot, since there is nothing to signal', () => {
    const none = render(<BackupChip state="none" />).container;
    const ok = render(<BackupChip state="ok" />).container;
    expect(none.querySelector('[aria-hidden]')).toBeNull();
    expect(ok.querySelector('[aria-hidden]')).not.toBeNull();
  });

  it('only what needs the person is a filled pill; the rest are plain words', () => {
    const filled = Object.entries(BACKUP_META)
      .filter(([, m]) => m.filled)
      .map(([k]) => k)
      .sort();
    expect(filled).toEqual(['failing', 'stale']);
    for (const [, m] of Object.entries(BACKUP_META)) expect(m.filled || m.bg === 'transparent').toBe(true);
  });
});
