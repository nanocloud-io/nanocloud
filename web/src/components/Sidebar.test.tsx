import { describe, it, expect, vi } from 'vitest';
import { render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { Sidebar } from './Sidebar';
import type { Service } from '../types';

function svc(name: string, state: Service['state']): Service {
  return {
    name,
    recipe: 'postgres',
    recipe_name: 'PostgreSQL',
    category: 'database',
    size: { id: 'medium', label: 'Medium', vcpus: 2, memory_mb: 2048, disk_gb: 20 },
    state,
    vms: [name],
    created_at_unix: 0,
    outputs: [],
    files: [],
    endpoints: [],
    shared: false,
    vm_user: 'nanocloud',
    vm_password: 'pw',
  };
}

describe('Sidebar services', () => {
  it('lists the services, says which need a look, and opens one', async () => {
    const onOpenService = vi.fn();
    render(
      <Sidebar
        view="service"
        onNavigate={vi.fn()}
        onNewVM={vi.fn()}
        cpuPercent={0}
        memUsedGb={0}
        memTotalGb={0}
        hostname="h"
        services={[svc('pg-dev', 'ready'), svc('cluster-2', 'installing'), svc('broken', 'failed')]}
        currentService="pg-dev"
        onOpenService={onOpenService}
      />,
    );
    const list = screen.getByRole('navigation', { name: 'Your services' });
    expect(within(list).getByRole('button', { name: 'pg-dev' })).toHaveAttribute('aria-current', 'page');
    expect(within(list).getByRole('button', { name: 'cluster-2 installing' })).toBeInTheDocument();
    expect(within(list).getByRole('button', { name: 'broken failed' })).toBeInTheDocument();
    await userEvent.setup().click(within(list).getByRole('button', { name: 'cluster-2 installing' }));
    expect(onOpenService).toHaveBeenCalledWith('cluster-2');
  });

  it('says when an alert fires about a service', () => {
    const alerting = {
      ...svc('pg-dev', 'ready'),
      alerts: [{ name: 'DiskFillingUp', title: 'Disk filling up', summary: 'full', severity: 'warning' }],
    };
    render(
      <Sidebar
        view="dashboard"
        onNavigate={vi.fn()}
        onNewVM={vi.fn()}
        cpuPercent={0}
        memUsedGb={0}
        memTotalGb={0}
        hostname="h"
        services={[alerting, svc('quiet', 'ready')]}
        onOpenService={vi.fn()}
      />,
    );
    const list = screen.getByRole('navigation', { name: 'Your services' });
    expect(within(list).getByRole('button', { name: 'pg-dev alert' })).toBeInTheDocument();
    expect(within(list).getByRole('button', { name: 'quiet' })).toBeInTheDocument();
  });

  it('lists nothing without services', () => {
    render(
      <Sidebar
        view="dashboard"
        onNavigate={vi.fn()}
        onNewVM={vi.fn()}
        cpuPercent={0}
        memUsedGb={0}
        memTotalGb={0}
        hostname="h"
        services={[]}
        onOpenService={vi.fn()}
      />,
    );
    expect(screen.queryByRole('navigation', { name: 'Your services' })).not.toBeInTheDocument();
  });
});

describe('Sidebar backups', () => {
  const base = {
    view: 'dashboard' as const,
    onNavigate: vi.fn(),
    onNewVM: vi.fn(),
    cpuPercent: 0,
    memUsedGb: 0,
    memTotalGb: 0,
    hostname: 'h',
  };

  it('has a Backups link between Images and Settings, and no count when nothing needs you', async () => {
    const onNavigate = vi.fn();
    render(<Sidebar {...base} onNavigate={onNavigate} />);
    const nav = screen.getByRole('navigation', { name: 'Main' });
    expect(
      within(nav)
        .getAllByRole('button')
        .map(b => b.getAttribute('aria-label') ?? b.textContent),
    ).toEqual(['Services', 'Virtual machines', 'Images', 'Backups', 'Settings']);
    expect(within(nav).getByRole('button', { name: 'Backups' })).not.toHaveTextContent(/\d/);
    await userEvent.setup().click(within(nav).getByRole('button', { name: 'Backups' }));
    expect(onNavigate).toHaveBeenCalledWith('backups');
  });

  it('a count of zero is no badge at all', () => {
    render(<Sidebar {...base} backupsNeedYou={{ count: 0, failing: false }} />);
    expect(screen.getByRole('button', { name: 'Backups' })).not.toHaveTextContent(/\d/);
  });

  it('shows how many things need you, in words for a screen reader, red when one is failing', () => {
    const { rerender } = render(<Sidebar {...base} backupsNeedYou={{ count: 3, failing: true }} />);
    const link = screen.getByRole('button', { name: /Backups/ });
    expect(link).toHaveTextContent('3');
    expect(link).toHaveAccessibleName('Backups, 3 need you');
    expect(within(link).getByText('3')).toHaveAttribute('data-tone', 'danger');
    rerender(<Sidebar {...base} backupsNeedYou={{ count: 1, failing: false }} />);
    expect(screen.getByRole('button', { name: /Backups/ })).toHaveAccessibleName('Backups, 1 needs you');
    expect(screen.getByText('1')).toHaveAttribute('data-tone', 'alert');
  });
});
