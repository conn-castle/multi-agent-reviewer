import type { AccountUse } from "../lib/account";

export function InstallationUseOptions({
  use,
  trial,
  onSelect,
}: {
  use: string;
  trial: "trial" | "shared trial";
  onSelect: (use: AccountUse) => void;
}) {
  const options = [
    [
      "commercial",
      `Commercial · $5 per licensed GitHub account / month after the ${trial}`,
    ],
    ["noncommercial", "Non-commercial · Free"],
  ] as const;
  return options.map(([value, label]) => (
    <label className="checkbox" key={value}>
      <input
        type="radio"
        name="installation-use"
        checked={use === value}
        onChange={() => onSelect(value)}
      />
      {label}
    </label>
  ));
}

export function NoncommercialConfirmation({
  confirmed,
  disabled,
  onChange,
}: {
  confirmed: boolean;
  disabled?: boolean;
  onChange: (confirmed: boolean) => void;
}) {
  return (
    <label className="checkbox">
      <input
        type="checkbox"
        checked={confirmed}
        disabled={disabled}
        onChange={(event) => onChange(event.target.checked)}
      />
      I confirm this installation will be used only for non-commercial purposes.
    </label>
  );
}
