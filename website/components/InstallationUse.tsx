import type { AccountUse } from "../lib/account";

export default function InstallationUse({
  use,
  setUse,
  confirmed,
  setConfirmed,
  editing,
  disabled,
}: {
  use: string;
  setUse: (use: AccountUse) => void;
  confirmed: boolean;
  setConfirmed: (confirmed: boolean) => void;
  editing?: boolean;
  disabled?: boolean;
}) {
  const confirmation = use === "noncommercial" && (
    <label className="checkbox">
      <input
        type="checkbox"
        checked={confirmed}
        disabled={disabled}
        onChange={(event) => setConfirmed(event.target.checked)}
      />
      I confirm this installation will be used only for non-commercial purposes.
    </label>
  );
  const radio = (value: AccountUse, label: string) => (
    <label className="checkbox">
      <input
        type="radio"
        name="installation-use"
        checked={use === value}
        onChange={() => {
          setUse(value);
          setConfirmed(false);
        }}
      />
      {label}
    </label>
  );
  return (
    <>
      <fieldset disabled={disabled}>
        <legend>
          {editing ? "License type" : "How will you use this installation?"}
        </legend>
        {radio(
          "commercial",
          `Commercial · $5 per licensed GitHub account / month after the ${editing ? "shared trial" : "trial"}`,
        )}
        {radio("noncommercial", "Non-commercial · Free")}
        {!editing && confirmation}
      </fieldset>
      {editing && confirmation}
    </>
  );
}
