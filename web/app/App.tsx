import { useCallback, useState, type FormEvent } from "react";
import type {
  BoardCard,
  BoardColumn,
} from "../../proto/selamy/factory/v1/board_service_pb.js";
import { PortfolioView } from "./PortfolioView.js";
import { useBoard } from "./useBoard.js";

function WorkCard({ card }: { card: BoardCard }) {
  return (
    <article className="work-card">
      {card.url ? (
        <a href={card.url} rel="noreferrer">
          {card.title}
        </a>
      ) : (
        <h3>{card.title}</h3>
      )}
      <p className="card-status">{card.status}</p>
      {card.workerStatus && (
        <p className="worker-status">{card.workerStatus}</p>
      )}
    </article>
  );
}

function WorkColumn({ column }: { column: BoardColumn }) {
  return (
    <section className="work-column" aria-label={column.title}>
      <header className="column-heading">
        <h2>{column.title}</h2>
        <span>{column.cards.length}</span>
      </header>
      <div className="card-list">
        {column.cards.map((card) => (
          <WorkCard key={card.key} card={card} />
        ))}
      </div>
      {column.cards.length === 0 && <p className="empty">No observed work</p>}
    </section>
  );
}

function Board({
  token,
  signOut,
  rejected,
}: {
  token: string;
  signOut: () => void;
  rejected: () => void;
}) {
  const { view, error } = useBoard(token, rejected);
  return (
    <>
      <header className="masthead">
        <div>
          <p className="eyebrow">Factory / Operations</p>
          <h1>Operating board</h1>
        </div>
        <button className="quiet-button" onClick={signOut}>
          Sign out
        </button>
      </header>
      <div className="operating-strip">
        <p className="mode" data-testid="operating-mode">
          {view?.mode ?? "Waiting for operating state"}
        </p>
        <span>Observation only</span>
      </div>
      {error && (
        <div role="alert" className="failure">
          <strong>{error}</strong>
          {view && (
            <p>
              Showing the last received view. Its observations may be stale.
            </p>
          )}
        </div>
      )}
      {view?.error && (
        <p role="alert" className="failure">
          {view.error}
        </p>
      )}
      {!view && !error && (
        <p role="status" className="loading">
          Loading observations…
        </p>
      )}
      {view && (
        <>
          <aside className="sources" aria-label="Source observations">
            {view.sources.map((source) => (
              <p key={source.repository}>
                <strong>{source.repository}</strong>
                <span>{source.status}</span>
              </p>
            ))}
          </aside>
          <PortfolioView projects={view.projects} />
          <main className="board-grid">
            {view.columns.map((column) => (
              <WorkColumn key={column.title} column={column} />
            ))}
          </main>
          <footer>
            Display refresh: {Number(view.refreshInterval?.seconds ?? 60n)}{" "}
            seconds · Read-only observations.
          </footer>
        </>
      )}
    </>
  );
}

function SignIn({
  open,
  error,
}: {
  open: (token: string) => void;
  error: string;
}) {
  const [value, setValue] = useState("");
  function submit(event: FormEvent) {
    event.preventDefault();
    open(value.trim());
    setValue("");
  }
  return (
    <main className="signin">
      <p className="eyebrow">Factory / Operations</p>
      <h1>Operating board</h1>
      <p className="intro">
        One view of the work. Its evidence, its owners, and what is still
        waiting.
      </p>
      {error && (
        <p role="alert" className="failure">
          {error}
        </p>
      )}
      <form onSubmit={submit}>
        <label htmlFor="access-token">Operator access token</label>
        <input
          id="access-token"
          type="password"
          autoComplete="off"
          spellCheck={false}
          value={value}
          onChange={(event) => setValue(event.target.value)}
          required
        />
        <p className="hint">
          Kept in memory for this tab. Reloading or signing out clears access.
        </p>
        <button type="submit" disabled={!value.trim()}>
          Open board
        </button>
      </form>
      <p className="signin-note">
        Read-only access. This board cannot start workers or release the fleet.
      </p>
    </main>
  );
}

export function App() {
  const [token, setToken] = useState("");
  const [error, setError] = useState("");
  const rejected = useCallback(() => {
    setToken("");
    setError(
      "Access was not accepted or has expired. Enter your current operator token.",
    );
  }, []);
  if (!token)
    return (
      <SignIn
        error={error}
        open={(value) => {
          setError("");
          setToken(value);
        }}
      />
    );
  return (
    <Board
      key={token}
      token={token}
      rejected={rejected}
      signOut={() => {
        setError("");
        setToken("");
      }}
    />
  );
}
