import type { ModelOption } from '../domain/runtime';

export function ModelOptions({
  models,
  label = (name) => name,
}: {
  models: ModelOption[];
  label?: (name: string) => string;
}) {
  const option = (entry: ModelOption) => (
    <option key={entry.id} value={entry.id} disabled={Boolean(entry.unavailable_reason)}>
      {label(entry.name || entry.id)}
      {entry.unavailable_reason ? ` (${entry.unavailable_reason})` : ''}
    </option>
  );
  const others = models.filter((entry) => entry.other_version);
  return (
    <>
      {models.filter((entry) => !entry.other_version).map(option)}
      {others.length > 0 && <optgroup label="Other versions">{others.map(option)}</optgroup>}
    </>
  );
}
