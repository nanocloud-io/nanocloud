import { describe, expect, it } from 'vitest';
import { render, screen, within } from '@testing-library/react';
import { RestoreProgress } from './RestoreProgress';

const job = (over = {}) => ({
  steps: ['fetch', 'before', 'restore'],
  step: 'before',
  mode: 'replace' as const,
  started_unix: 1_796_000_000,
  ...over,
});

describe('RestoreProgress', () => {
  it('shows what is done, what is happening and what is waiting', () => {
    render(<RestoreProgress job={job()} />);
    const items = within(screen.getByRole('list')).getAllByRole('listitem');
    expect(items.map(i => i.getAttribute('data-state'))).toEqual(['done', 'now', 'waiting', 'waiting']);
    expect(items[0]).toHaveTextContent('Checked the backup (signature and checksums)');
    expect(items[1]).toHaveTextContent('Backing up the database as it is now');
    expect(items[2]).toHaveTextContent('Restoring');
    expect(items[3]).toHaveTextContent('Done');
  });

  it('says each state in words as well as by mark', () => {
    render(<RestoreProgress job={job()} />);
    const items = screen.getAllByRole('listitem');
    expect(items[0]).toHaveTextContent('(done)');
    expect(items[1]).toHaveTextContent('(now)');
  });

  it('a copy has no step that backs up what is there, and says it restores into a copy', () => {
    render(<RestoreProgress job={job({ steps: ['fetch', 'restore'], step: 'restore', mode: 'copy' })} />);
    const items = screen.getAllByRole('listitem');
    expect(items).toHaveLength(3);
    expect(items[1]).toHaveTextContent('Restoring into a copy');
    expect(screen.queryByText(/Backing up the database/)).toBeNull();
  });

  it('an undo says what it puts back', () => {
    render(<RestoreProgress job={job({ mode: 'undo' })} />);
    expect(screen.getByRole('heading')).toHaveTextContent('Undoing the restore');
  });
});
