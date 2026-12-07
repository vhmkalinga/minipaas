export type DeployStatus = "queued" | "building" | "deploying" | "live" | "superseded" | "failed";

export interface Deploy {
  id: string;
  app: string;
  release: number;
  kind: "push" | "rollback" | "restart";
  rev: string;
  sourceId?: string;
  status: DeployStatus;
  image: string;
  container: string;
  port: number;
  error?: string;
  imagePruned: boolean;
  createdAt: string;
  finishedAt?: string;
  canRollback?: boolean;
}

export interface App {
  name: string;
  port: number;
  healthPath: string;
  env: Record<string, string>;
  current: string;
  createdAt: string;
  url: string;
  gitUrl: string;
  live?: Deploy;
  deploys?: Deploy[];
}

const TOKEN_KEY = "minipaas.token";

export const token = {
  get: () => localStorage.getItem(TOKEN_KEY) ?? "",
  set: (t: string) => localStorage.setItem(TOKEN_KEY, t),
  clear: () => localStorage.removeItem(TOKEN_KEY),
};

export class Unauthorized extends Error {}

async function req<T>(method: string, path: string, body?: unknown): Promise<T> {
  const res = await fetch(path, {
    method,
    headers: {
      Authorization: `Bearer ${token.get()}`,
      ...(body !== undefined ? { "Content-Type": "application/json" } : {}),
    },
    body: body !== undefined ? JSON.stringify(body) : undefined,
  });
  if (res.status === 401) throw new Unauthorized("Invalid token");
  if (res.status === 204) return undefined as T;
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error ?? `${res.status} ${res.statusText}`);
  return data as T;
}

export const api = {
  info: () => req<{ domain: string; scheme: string; tls: string }>("GET", "/api/info"),
  apps: () => req<App[]>("GET", "/api/apps"),
  app: (name: string) => req<App>("GET", `/api/apps/${name}`),
  create: (name: string) => req<App>("POST", "/api/apps", { name }),
  remove: (name: string) => req<void>("DELETE", `/api/apps/${name}`),
  setEnv: (name: string, env: Record<string, string>) => req<App>("PUT", `/api/apps/${name}/env`, { env }),
  setSettings: (name: string, port: number, healthPath: string) =>
    req<App>("PUT", `/api/apps/${name}/settings`, { port, healthPath }),
  restart: (name: string) => req<Deploy>("POST", `/api/apps/${name}/restart`),
  rollback: (name: string, deployId: string) => req<Deploy>("POST", `/api/apps/${name}/rollback`, { deployId }),
};

/**
 * Reads a Server-Sent Events stream with fetch, so the token travels in a
 * header rather than the URL (EventSource cannot set headers).
 */
export async function stream(
  path: string,
  onLine: (line: string) => void,
  onDone: (status: string) => void,
  signal: AbortSignal,
): Promise<void> {
  const res = await fetch(path, { headers: { Authorization: `Bearer ${token.get()}` }, signal });
  if (!res.ok || !res.body) {
    const data = await res.json().catch(() => ({}));
    throw new Error(data.error ?? `${res.status} ${res.statusText}`);
  }
  const reader = res.body.pipeThrough(new TextDecoderStream()).getReader();
  let buf = "";
  for (;;) {
    const { value, done } = await reader.read();
    if (done) return;
    buf += value;
    let i: number;
    while ((i = buf.indexOf("\n\n")) >= 0) {
      const frame = buf.slice(0, i);
      buf = buf.slice(i + 2);
      let event = "";
      const data: string[] = [];
      for (const l of frame.split("\n")) {
        if (l.startsWith("event: ")) event = l.slice(7);
        else if (l.startsWith("data: ")) data.push(l.slice(6));
        else if (l === "data:") data.push("");
      }
      if (event === "done") onDone(data.join("\n"));
      else onLine(data.join("\n"));
    }
  }
}

export const inProgress = (s: DeployStatus) => s === "queued" || s === "building" || s === "deploying";

export function ago(iso?: string): string {
  if (!iso) return "";
  const s = Math.max(0, (Date.now() - new Date(iso).getTime()) / 1000);
  if (s < 60) return `${Math.floor(s)}s ago`;
  if (s < 3600) return `${Math.floor(s / 60)}m ago`;
  if (s < 86400) return `${Math.floor(s / 3600)}h ago`;
  return `${Math.floor(s / 86400)}d ago`;
}

export function duration(from: string, to?: string): string {
  if (!to || to.startsWith("0001")) return "";
  const s = Math.round((new Date(to).getTime() - new Date(from).getTime()) / 1000);
  return s < 60 ? `${s}s` : `${Math.floor(s / 60)}m ${s % 60}s`;
}
