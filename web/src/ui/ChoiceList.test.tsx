import { describe, expect, it, vi } from 'vitest';
import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { ChoiceList } from './ChoiceList';

const CHOICES = [
  { value: 'disk', title: 'This disk', hint: 'Protects against mistakes.', tag: 'Same disk only' },
  { value: 'folder', title: 'A folder', hint: 'A second disk or a NAS share.' },
  { value: 's3', title: 'My Nano Cloud S3', disabled: true },
];

describe('ChoiceList', () => {
  it('is a fieldset of native radios named by their titles, one checked', () => {
    render(<ChoiceList legend="Where" choices={CHOICES} value="folder" onChange={() => {}} />);
    expect(screen.getByRole('group', { name: 'Where' })).toBeInTheDocument();
    const radios = screen.getAllByRole('radio');
    expect(radios).toHaveLength(3);
    for (const r of radios) expect(r.tagName).toBe('INPUT');
    expect(screen.getByRole('radio', { name: /A folder/ })).toBeChecked();
    expect(screen.getByRole('radio', { name: /This disk/ })).not.toBeChecked();
  });

  it('shares one name, so the arrow keys move between them', async () => {
    const user = userEvent.setup();
    const onChange = vi.fn();
    render(<ChoiceList legend="Where" choices={CHOICES} value="disk" onChange={onChange} />);
    expect(new Set(screen.getAllByRole('radio').map(r => r.getAttribute('name'))).size).toBe(1);
    screen.getByRole('radio', { name: /This disk/ }).focus();
    await user.keyboard('{ArrowDown}');
    expect(onChange).toHaveBeenCalledWith('folder');
  });

  it('a disabled choice cannot be picked, and hints and tags are part of the name', async () => {
    const onChange = vi.fn();
    render(<ChoiceList legend="Where" choices={CHOICES} value="disk" onChange={onChange} />);
    await userEvent.click(screen.getByRole('radio', { name: /My Nano Cloud S3/ }));
    expect(onChange).not.toHaveBeenCalled();
    expect(screen.getByRole('radio', { name: /This disk.*Same disk only.*Protects against mistakes/ })).toBeInTheDocument();
  });

  it('the segmented form is a radiogroup named by an element elsewhere', async () => {
    const onChange = vi.fn();
    render(
      <>
        <div id="theme">Theme</div>
        <ChoiceList
          variant="segmented"
          labelledBy="theme"
          choices={[
            { value: 'dark', title: 'Dark' },
            { value: 'light', title: 'Light' },
          ]}
          value="dark"
          onChange={onChange}
        />
      </>,
    );
    expect(screen.getByRole('radiogroup', { name: 'Theme' })).toBeInTheDocument();
    await userEvent.click(screen.getByRole('radio', { name: 'Light' }));
    expect(onChange).toHaveBeenCalledWith('light');
  });
});
