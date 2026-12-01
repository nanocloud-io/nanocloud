import { useState } from 'react';
import { chipInputOf, describeBackup, filterSubjects, scheduleWords, whereWords, type SubjectFilter } from '../../backups';
import type { BackupOverview } from '../../types';
import { ChoiceList } from '../../ui/ChoiceList';
import { Select } from '../../ui/Field';
import { BackupChip } from './BackupChip';
import { Section } from './Section';

const FILTERS: [SubjectFilter, string][] = [
  ['all', 'All'],
  ['failing', 'Failing'],
  ['none', 'None'],
  ['deleted', 'Deleted'],
];

// SubjectTable is every machine and service with its backup state, where and
// when. Deleted things are kept apart under their own filter. On a phone the
// filter is a select and each row is two lines.
export function SubjectTable({ overview }: { overview: BackupOverview }) {
  const [filter, setFilter] = useState<SubjectFilter>('all');
  const rows = filterSubjects(overview, filter);
  const choices = FILTERS.map(([value, label]) => ({ value, title: `${label} ${filterSubjects(overview, value).length}` }));

  return (
    <Section title="Everything">
      <div className="nd-bk-filter">
        <div className="nd-bk-filter-wide">
          <ChoiceList variant="segmented" ariaLabel="Show" value={filter} onChange={setFilter} choices={choices} />
        </div>
        <div className="nd-bk-filter-narrow">
          <Select aria-label="Show" value={filter} onChange={e => setFilter(e.target.value as SubjectFilter)}>
            {choices.map(c => (
              <option key={c.value} value={c.value}>
                {c.title}
              </option>
            ))}
          </Select>
        </div>
      </div>
      <div role="table" aria-label="Everything" style={{ marginTop: 'var(--nd-space-3)' }}>
        <div role="row" className="nd-bk-row nd-bk-head">
          <span role="columnheader">Name</span>
          <span role="columnheader">Backup</span>
          <span role="columnheader">Schedule</span>
          <span role="columnheader">Where</span>
        </div>
        {rows.length === 0 && <p className="nd-card-text">Nothing here.</p>}
        {rows.map(s => {
          const v = describeBackup(chipInputOf(s, overview.destinations));
          return (
            <div role="row" className="nd-bk-row" key={`${s.kind}/${s.name}`}>
              <span role="cell" style={{ fontWeight: 600, overflowWrap: 'anywhere', minWidth: 0 }}>
                {s.name}
              </span>
              <span role="cell">
                <BackupChip state={v.state} text={v.text} title={v.title} />
              </span>
              <span role="cell" className="nd-bk-meta">
                {scheduleWords(s.policy)}
              </span>
              <span role="cell" className="nd-bk-meta">
                {whereWords(s, overview.destinations)}
              </span>
            </div>
          );
        })}
      </div>
    </Section>
  );
}
