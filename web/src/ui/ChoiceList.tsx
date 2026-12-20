import { useId, type ReactNode } from 'react';
import '../components/create-vm/create-vm.css';

export interface Choice<V extends string> {
  value: V;
  title: ReactNode;
  hint?: ReactNode;
  // tag is a short word after the title, such as "Recommended".
  tag?: ReactNode;
  // tagTone neutral is for a tag that states a limit, not a recommendation:
  // green is kept for what is good.
  tagTone?: 'positive' | 'neutral';
  // aside sits at the end of the row, in the mono face, for a figure such as a size.
  aside?: ReactNode;
  disabled?: boolean;
}

interface ChoiceListProps<V extends string> {
  choices: Choice<V>[];
  value: V;
  onChange: (value: V) => void;
  // cards: a fieldset of cards with a legend. segmented: a compact row of
  // options named by an element elsewhere (labelledBy).
  variant?: 'cards' | 'segmented';
  legend?: ReactNode;
  labelledBy?: string;
  // ariaLabel names the segmented row when there is no element to point at.
  ariaLabel?: string;
  // columns 1 stacks the cards; the default fits as many as the width allows.
  columns?: 1;
  disabled?: boolean;
}

// ChoiceList is one choice out of a few, shown as native radio inputs, so
// arrows, Space and the screen reader's "1 of 3" come from the browser.
export function ChoiceList<V extends string>({
  choices,
  value,
  onChange,
  variant = 'cards',
  legend,
  labelledBy,
  ariaLabel,
  columns,
  disabled = false,
}: ChoiceListProps<V>) {
  const name = useId();

  if (variant === 'segmented') {
    return (
      <div role="radiogroup" aria-labelledby={labelledBy} aria-label={ariaLabel} className="nd-segmented">
        {choices.map(c => (
          <label key={c.value}>
            <input
              type="radio"
              name={name}
              value={c.value}
              checked={value === c.value}
              disabled={disabled || c.disabled}
              onChange={() => onChange(c.value)}
            />
            {c.title}
          </label>
        ))}
      </div>
    );
  }

  return (
    <fieldset className="cv-group">
      {legend && <legend>{legend}</legend>}
      <div className="cv-choices" data-columns={columns}>
        {choices.map(c => {
          const off = disabled || c.disabled;
          return (
            <label key={c.value} className="cv-choice" data-selected={value === c.value} data-disabled={off || undefined}>
              <input
                type="radio"
                name={name}
                value={c.value}
                checked={value === c.value}
                disabled={off}
                onChange={() => onChange(c.value)}
              />
              <span className="cv-choice-dot" aria-hidden="true" />
              <span className="cv-choice-body">
                <span className="cv-choice-title">
                  {c.title}
                  {c.tag && (
                    <span className="cv-choice-tag" data-tone={c.tagTone}>
                      {c.tag}
                    </span>
                  )}
                </span>
                {c.hint && <span className="cv-choice-hint">{c.hint}</span>}
              </span>
              {c.aside && <span className="cv-choice-aside">{c.aside}</span>}
            </label>
          );
        })}
      </div>
    </fieldset>
  );
}
