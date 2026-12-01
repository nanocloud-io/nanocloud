import { describe, expect, it } from 'vitest';
import { render, screen, within } from '@testing-library/react';
import { BackupsPage } from './BackupsPage';
import { dest, overview, subject } from '../../test/backupFixtures';
import type { Service } from '../../types';

function svc(name: string, recipe_name: string): Service {
  return { name, recipe: recipe_name.toLowerCase(), recipe_name } as Service;
}

describe('BackupsPage', () => {
  it('opens with the facts about how safe everything is', () => {
    render(<BackupsPage overview={overview([subject('db'), subject('shop')])} error={null} services={[]} />);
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
    render(<BackupsPage overview={o} error={null} services={[]} />);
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
    render(<BackupsPage overview={o} error={null} services={[svc('db', 'PostgreSQL'), svc('shop-db', 'MySQL')]} />);
    expect(screen.getByRole('heading', { name: 'Nothing is backed up yet' })).toBeInTheDocument();
    expect(screen.getByText(/db \(PostgreSQL\) and shop-db \(MySQL\) hold data that can't be rebuilt/)).toBeInTheDocument();
    expect(screen.getByText('Choose where they go')).toBeInTheDocument();
    expect(screen.getByText('Check the first one')).toBeInTheDocument();
  });

  it('a service the list does not know is named without guessing its kind', () => {
    const o = overview([subject('db', { health: 'none', last_ok_unix: 0, last_good: null })]);
    render(<BackupsPage overview={o} error={null} services={[]} />);
    expect(screen.getByText(/^db holds data that can't be rebuilt/)).toBeInTheDocument();
  });

  it('nothing set up and no database service: still says what backups can cover', () => {
    render(<BackupsPage overview={overview([])} error={null} services={[]} />);
    expect(screen.getByRole('heading', { name: 'Nothing is backed up yet' })).toBeInTheDocument();
    expect(screen.getByText(/Databases you launch from Services appear here/)).toBeInTheDocument();
  });

  it('never calls anything Off-site as a level, even for a destination that claims it', () => {
    const o = overview([subject('db', { last_good: { ...subject('db').last_good!, destination: 'far' } })], [dest('far', 4)]);
    const { container } = render(<BackupsPage overview={o} error={null} services={[]} />);
    expect(container.textContent!.replace('Nothing is off-site yet.', '')).not.toMatch(/off-site/i);
  });

  it('a failed read says so and keeps the heading', () => {
    render(<BackupsPage overview={null} error="HTTP 500" services={[]} />);
    expect(screen.getByRole('alert')).toHaveTextContent("Couldn't load backups: HTTP 500");
    expect(screen.getByRole('heading', { level: 1, name: 'Backups' })).toBeInTheDocument();
  });

  it('while it loads, says so instead of claiming nothing is backed up', () => {
    render(<BackupsPage overview={null} error={null} services={[]} />);
    expect(screen.getByText('Loading backups…')).toBeInTheDocument();
    expect(screen.queryByText(/Nothing is backed up/)).toBeNull();
  });
});
