import { useId } from 'react';
import { useThemeChoice, type ThemeChoice } from '../../theme';
import { ChoiceList } from '../../ui/ChoiceList';
import { SettingsCard } from './common';

const CHOICES: [ThemeChoice, string][] = [
  ['dark', 'Dark'],
  ['light', 'Light'],
  ['system', 'Match system'],
];

export function GeneralSection() {
  const [choice, choose] = useThemeChoice();
  const id = useId();
  return (
    <SettingsCard title="Appearance">
      <div className="nd-setting-row" style={{ alignItems: 'center', flexWrap: 'wrap' }}>
        <div>
          <div id={id} style={{ fontWeight: 600, fontSize: 'var(--nd-text-md)' }}>
            Theme
          </div>
          <div className="nd-card-text">Remembered by this browser only.</div>
        </div>
        <ChoiceList
          variant="segmented"
          labelledBy={id}
          value={choice}
          onChange={choose}
          choices={CHOICES.map(([value, title]) => ({ value, title }))}
        />
      </div>
    </SettingsCard>
  );
}
