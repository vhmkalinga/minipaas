import { useCallback, useEffect, useState } from "react";
import { api, ago, duration, inProgress, token, Unauthorized, type App as AppT, type Deploy } from "./api";
import { LogView } from "./LogView";

function useHash(): string {
  const [h, setH] = useState(location.hash.slice(1) || "/");
  useEffect(() => {
    const on = () => setH(location.hash.slice(1) || "/");
    addEventListener("hashchange", on);
    return () => removeEventListener("hashchange", on);
  }, []);
  return h;
}

export function App() {
  const [authed, setAuthed] = useState(!!token.get());
  const route = useHash();
  const logout = useCallback(() => {
    token.clear();
    setAuthed(false);
  }, []);

  if (!authed) return <Login onLogin={() => setAuthed(true)} />;
  const m = route.match(/^\/apps\/([a-z0-9-]+)/);
  return (
    <div className="shell">
      <header className="top">
        <a href="#/" className="brand">
          <span className="logo" aria-hidden />
          minipaas
        </a>
        <button className="ghost" onClick={logout}>
          Sign out
        </button>
      </header>
      <main>{m ? <AppDetail name={m[1]} onAuthError={logout} /> : <AppList onAuthError={logout} />}</main>
    </div>
  );
}

function Login({ onLogin }: { onLogin: () => void }) {
  const [t, setT] = useState("");
  const [err, setErr] = useState("");
  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    token.set(t.trim());
    try {
      await api.info();
      onLogin();
    } catch (e) {
      token.clear();
      setErr(e instanceof Unauthorized ? "That token is not right." : String((e as Error).message));
    }
  };
  return (
    <div className="login">
      <form onSubmit={submit} className="card">
        <div className="brand big">
          <span className="logo" aria-hidden />
          minipaas
        </div>
        <label htmlFor="tok">Admin token</label>
        <input id="tok" type="password" value={t} onChange={(e) => setT(e.target.value)} autoFocus placeholder="MINIPAAS_TOKEN" />
        {err && <p className="err-text">{err}</p>}
        <button className="primary" disabled={!t}>
          Sign in
        </button>
      </form>
    </div>
  );
}

function Badge({ status }: { status: Deploy["status"] }) {
  return <span className={`badge b-${status}`}>{status}</span>;
}

function Copy({ text }: { text: string }) {
  const [ok, setOk] = useState(false);
  return (
    <div className="copy">
      <code>{text}</code>
      <button
        className="ghost small"
        onClick={() => {
          navigator.clipboard.writeText(text);
          setOk(true);
          setTimeout(() => setOk(false), 1200);
        }}
      >
        {ok ? "Copied" : "Copy"}
      </button>
    </div>
  );
}

function usePoll<T>(load: () => Promise<T>, ms: number, onAuthError: () => void, deps: unknown[]) {
  const [data, setData] = useState<T>();
  const [err, setErr] = useState("");
  const refresh = useCallback(async () => {
    try {
      setData(await load());
      setErr("");
    } catch (e) {
      if (e instanceof Unauthorized) onAuthError();
      else setErr((e as Error).message);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, deps);
  useEffect(() => {
    refresh();
    const t = setInterval(refresh, ms);
    return () => clearInterval(t);
  }, [refresh, ms]);
  return { data, err, refresh };
}

function AppList({ onAuthError }: { onAuthError: () => void }) {
  const { data: apps, err, refresh } = usePoll(api.apps, 4000, onAuthError, []);
  const [name, setName] = useState("");
  const [createErr, setCreateErr] = useState("");

  const create = async (e: React.FormEvent) => {
    e.preventDefault();
    try {
      await api.create(name.trim());
      location.hash = `/apps/${name.trim()}`;
    } catch (e) {
      setCreateErr((e as Error).message);
      refresh();
    }
  };

  return (
    <>
      <div className="page-head">
        <h1>Apps</h1>
        <form onSubmit={create} className="inline-form">
          <input
            value={name}
            onChange={(e) => {
              setName(e.target.value.toLowerCase());
              setCreateErr("");
            }}
            placeholder="new-app-name"
            aria-label="New app name"
          />
          <button className="primary" disabled={!name}>
            Create app
          </button>
        </form>
      </div>
      {createErr && <p className="err-text">{createErr}</p>}
      {err && <p className="err-text">{err}</p>}
      {apps && apps.length === 0 && (
        <div className="card empty">
          <h2>No apps yet</h2>
          <p>Create one above, or just push: a push to a new name creates the app.</p>
          <Copy text={`git remote add paas ${location.protocol}//${location.host}/git/my-app.git`} />
          <Copy text="git push paas main" />
          <p className="muted">Use your admin token as the password when git asks.</p>
        </div>
      )}
      {apps && apps.length > 0 && (
        <div className="card table">
          <div className="row head">
            <span>App</span>
            <span>Latest deploy</span>
            <span>Live</span>
            <span>URL</span>
          </div>
          {apps.map((a) => {
            const last = a.deploys?.[0];
            return (
              <a key={a.name} className="row" href={`#/apps/${a.name}`}>
                <span className="strong">{a.name}</span>
                <span>
                  {last ? (
                    <>
                      <Badge status={last.status} /> <span className="muted">v{last.release} · {ago(last.createdAt)}</span>
                    </>
                  ) : (
                    <span className="muted">never deployed</span>
                  )}
                </span>
                <span>{a.live ? `v${a.live.release}` : <span className="muted">—</span>}</span>
                <span className="mono muted ellipsis">{a.live ? a.url.replace(/^https?:\/\//, "") : ""}</span>
              </a>
            );
          })}
        </div>
      )}
    </>
  );
}

type Tab = "deploys" | "logs" | "settings";

function AppDetail({ name, onAuthError }: { name: string; onAuthError: () => void }) {
  const [fast, setFast] = useState(false);
  const { data: app, err, refresh } = usePoll(() => api.app(name), fast ? 1500 : 5000, onAuthError, [name]);
  const [tab, setTab] = useState<Tab>("deploys");
  const [selected, setSelected] = useState<string>();
  const [actionErr, setActionErr] = useState("");

  const deploys = app?.deploys ?? [];
  const busy = deploys.some((d) => inProgress(d.status));
  useEffect(() => setFast(busy), [busy]);
  // Follow the newest deploy unless the user picked one.
  const sel = deploys.find((d) => d.id === selected) ?? deploys[0];

  const act = async (fn: () => Promise<Deploy>) => {
    setActionErr("");
    try {
      const d = await fn();
      setSelected(d.id);
      setTab("deploys");
      refresh();
    } catch (e) {
      setActionErr((e as Error).message);
    }
  };

  if (err && !app) return <p className="err-text">{err}</p>;
  if (!app) return <p className="muted">Loading…</p>;

  return (
    <>
      <div className="page-head">
        <div>
          <a href="#/" className="crumb">
            Apps /
          </a>
          <h1>{app.name}</h1>
          {app.live ? (
            <a className="url" href={app.url} target="_blank" rel="noreferrer">
              {app.url} ↗
            </a>
          ) : (
            <span className="muted">Not live yet</span>
          )}
        </div>
        <div className="head-actions">
          {app.live && <span className="muted">live: v{app.live.release} ({app.live.rev.slice(0, 7)})</span>}
          <button onClick={() => act(() => api.restart(name))} disabled={!app.live}>
            Restart
          </button>
        </div>
      </div>
      {actionErr && <p className="err-text">{actionErr}</p>}

      <nav className="tabs">
        {(["deploys", "logs", "settings"] as Tab[]).map((t) => (
          <button key={t} className={t === tab ? "tab on" : "tab"} onClick={() => setTab(t)}>
            {t === "deploys" ? "Deploys" : t === "logs" ? "Runtime logs" : "Settings"}
          </button>
        ))}
      </nav>

      {tab === "deploys" &&
        (deploys.length === 0 ? (
          <div className="card empty">
            <h2>Push to deploy</h2>
            <Copy text={`git remote add paas ${app.gitUrl}`} />
            <Copy text="git push paas main" />
            <p className="muted">
              Apps need to listen on <code>$PORT</code> (default {app.port}). A Dockerfile is used if present; otherwise Nixpacks
              detects the stack.
            </p>
          </div>
        ) : (
          <div className="split">
            <div className="card list">
              {deploys.map((d) => (
                <div
                  key={d.id}
                  className={d.id === sel?.id ? "deploy on" : "deploy"}
                  onClick={() => setSelected(d.id)}
                  role="button"
                  tabIndex={0}
                  onKeyDown={(e) => e.key === "Enter" && setSelected(d.id)}
                >
                  <div className="deploy-top">
                    <span className="strong">v{d.release}</span>
                    <Badge status={d.status} />
                    {d.id === app.current && <span className="tag">current</span>}
                  </div>
                  <div className="muted small-text">
                    {d.kind === "push" ? `push ${d.rev.slice(0, 7)}` : `${d.kind} of ${d.sourceId?.replace(`${name}-`, "")}`} ·{" "}
                    {ago(d.createdAt)}
                    {duration(d.createdAt, d.finishedAt) && ` · ${duration(d.createdAt, d.finishedAt)}`}
                  </div>
                  {d.error && <div className="err-text small-text">{d.error}</div>}
                  {d.canRollback && (
                    <button
                      className="small"
                      onClick={(e) => {
                        e.stopPropagation();
                        if (confirm(`Roll ${name} back to v${d.release}? This releases its image as a new version.`))
                          act(() => api.rollback(name, d.id));
                      }}
                    >
                      Roll back to v{d.release}
                    </button>
                  )}
                </div>
              ))}
            </div>
            {sel && (
              <div className="card log-card">
                <div className="log-head">
                  Build log · v{sel.release} <Badge status={sel.status} />
                </div>
                <LogView path={`/api/deploys/${sel.id}/logs`} empty="This deploy wrote no log." onDone={() => refresh()} />
              </div>
            )}
          </div>
        ))}

      {tab === "logs" &&
        (app.live ? (
          <div className="card log-card">
            <div className="log-head">
              {app.live.container} · stdout and stderr
            </div>
            <LogView key={app.live.container} path={`/api/apps/${name}/logs`} empty="No output yet." />
          </div>
        ) : (
          <p className="muted">Nothing is running yet.</p>
        ))}

      {tab === "settings" && <Settings app={app} onSaved={refresh} onDeleted={() => (location.hash = "/")} />}
    </>
  );
}

function Settings({ app, onSaved, onDeleted }: { app: AppT; onSaved: () => void; onDeleted: () => void }) {
  const [rows, setRows] = useState(() => Object.entries(app.env).map(([k, v]) => ({ k, v })));
  const [port, setPort] = useState(String(app.port));
  const [health, setHealth] = useState(app.healthPath);
  const [msg, setMsg] = useState("");
  const [err, setErr] = useState("");

  const save = async () => {
    setErr("");
    setMsg("");
    try {
      const env: Record<string, string> = {};
      for (const r of rows) if (r.k.trim()) env[r.k.trim()] = r.v;
      await api.setEnv(app.name, env);
      await api.setSettings(app.name, Number(port), health);
      setMsg(app.live ? "Saved. Restart the app to apply." : "Saved. Applies on the first deploy.");
      onSaved();
    } catch (e) {
      setErr((e as Error).message);
    }
  };

  return (
    <div className="settings">
      <section className="card">
        <h2>Environment variables</h2>
        <p className="muted">
          Passed to the container at runtime and to Nixpacks at build time. <code>PORT</code> is set for you.
        </p>
        {rows.map((r, i) => (
          <div className="env-row" key={i}>
            <input
              className="mono"
              value={r.k}
              placeholder="KEY"
              aria-label="Variable name"
              onChange={(e) => setRows(rows.map((x, j) => (j === i ? { ...x, k: e.target.value } : x)))}
            />
            <input
              className="mono"
              value={r.v}
              placeholder="value"
              aria-label="Variable value"
              onChange={(e) => setRows(rows.map((x, j) => (j === i ? { ...x, v: e.target.value } : x)))}
            />
            <button className="ghost small" onClick={() => setRows(rows.filter((_, j) => j !== i))} aria-label="Remove variable">
              ✕
            </button>
          </div>
        ))}
        <button className="small" onClick={() => setRows([...rows, { k: "", v: "" }])}>
          Add variable
        </button>
      </section>

      <section className="card">
        <h2>Routing and health check</h2>
        <div className="field-row">
          <label>
            Port the app listens on
            <input value={port} onChange={(e) => setPort(e.target.value.replace(/\D/g, ""))} inputMode="numeric" />
          </label>
          <label>
            Health check path
            <input value={health} onChange={(e) => setHealth(e.target.value)} className="mono" />
          </label>
        </div>
        <p className="muted">A new release only takes traffic once this path answers with a status below 500.</p>
      </section>

      <div className="save-bar">
        <button className="primary" onClick={save}>
          Save
        </button>
        {msg && <span className="ok-text">{msg}</span>}
        {err && <span className="err-text">{err}</span>}
      </div>

      <section className="card danger">
        <h2>Delete app</h2>
        <p className="muted">Stops the container and removes the repository, images and logs.</p>
        <button
          className="danger-btn"
          onClick={async () => {
            if (prompt(`Type ${app.name} to delete it`) !== app.name) return;
            try {
              await api.remove(app.name);
              onDeleted();
            } catch (e) {
              setErr((e as Error).message);
            }
          }}
        >
          Delete {app.name}
        </button>
      </section>
    </div>
  );
}
