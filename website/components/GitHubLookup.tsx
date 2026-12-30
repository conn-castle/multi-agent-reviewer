import { useState, type ReactNode } from "react";

export default function GitHubLookup(props: {
  id: string;
  busy: boolean;
  label: string;
  onLookup: (login: string) => void;
  onEdit: () => void;
}) {
  const { id, busy } = props;
  const [login, setLogin] = useState("");
  return (
    <form
      className="lookup-form"
      onSubmit={(event) => {
        event.preventDefault();
        if (!busy) props.onLookup(login);
      }}
    >
      <label htmlFor={id}>GitHub username</label>
      <input
        id={id}
        type="text"
        maxLength={40}
        value={login}
        required
        autoComplete="off"
        onChange={(event) => {
          setLogin(event.target.value);
          props.onEdit();
        }}
        disabled={busy}
      />
      <button disabled={busy}>{busy ? "Checking…" : props.label}</button>
    </form>
  );
}

export function GitHubProfile({
  login,
  name,
  children,
}: {
  login: string;
  name: string | null;
  children: ReactNode;
}) {
  return (
    <div className="profile">
      <span className="avatar" aria-hidden="true">
        {login[0].toUpperCase()}
      </span>
      <div>
        <strong>{name ?? login}</strong>
        <p>
          @{login}
          {children}
        </p>
      </div>
    </div>
  );
}
