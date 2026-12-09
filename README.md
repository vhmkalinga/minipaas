# minipaas

A small Heroku/Vercel clone for one cheap VPS. You `git push`, it detects the
stack, builds a container image, starts it, health-checks it, routes
`https://<app>.<your-domain>` to it with an automatic certificate, and
streams the build log to your terminal and to a web dashboard.

```text
$ git push paas main
remote: -----> minipaas: deploying hello as v3
remote: -----> Building hello v3 from 9f2c1ab
remote: -----> No Dockerfile: detecting the stack with Nixpacks
remote: ...
remote: -----> Health check passed (HTTP 200)
remote: -----> Released v3: https://hello.paas.example.com
```

The control plane is one Go binary with **no third-party Go dependencies**. It
talks to the Docker Engine API over the unix socket and to Caddy over its admin
API directly, so the code shows what those tools do rather than hiding it
behind SDKs.

## How it works

```text
 git push ──https──▶ Caddy ──▶ minipaas (Go)
                       │         ├─ git http-backend (CGI) ─▶ bare repo
                       │         │                              └─ post-receive hook ─┐
                       │         ├─ deploy pipeline ◀─────────────────────────────────┘
                       │         │    git archive → nixpacks / docker build → image
                       │         │    start container → health check → swap route
                       │         ├─ Docker Engine API (unix socket)
                       │         └─ Caddy admin API  (POST /load)
                       │
 browser ──https──▶ Caddy ──▶ <app>.domain ──▶ mp-<app>-v<N>:<PORT>  (docker network "minipaas")
```

| Piece | Where |
|---|---|
| Git over smart HTTP, auto-creating apps on first push | [internal/gitserver/git.go](internal/gitserver/git.go) |
| Post-receive hook that starts the deploy and streams the log back to `git push` | [internal/gitserver/hook.go](internal/gitserver/hook.go) |
| Build: clean source export, Dockerfile or Nixpacks, build slots, timeout | [internal/deploy/build.go](internal/deploy/build.go) |
| Release: start, health check, route swap, drain, prune, rollback | [internal/deploy/deploy.go](internal/deploy/deploy.go) |
| Hand-rolled Docker Engine API client, incl. log stream demuxing | [internal/docker/client.go](internal/docker/client.go) |
| Caddy config rendering and atomic reload | [internal/caddy/caddy.go](internal/caddy/caddy.go) |
| Build log fan-out to many live readers | [internal/logs/logs.go](internal/logs/logs.go) |
| JSON API, SSE streams, dashboard hosting | [internal/api/api.go](internal/api/api.go) |
| React dashboard | [web/src](web/src) |

### The hard parts

**Build isolation.** Each build starts from `git archive` of the pushed commit
into an empty directory, so nothing leaks in from `.git` or from earlier
builds. Archive entries that would escape the directory (absolute paths, `..`,
paths through a symlink) are refused. The build itself runs inside BuildKit,
not on the host. A semaphore caps concurrent builds (`MINIPAAS_MAX_BUILDS`) and
each build has a timeout. Running containers get memory, CPU and PID limits,
`no-new-privileges`, no `NET_RAW`, and rotated log files.

**Zero-downtime deploys.** The new release starts *next to* the old one. Only
once it answers HTTP on its port (any status below 500 on the health path) does
minipaas load a new Caddy config pointing at it. Caddy's config reload is
graceful: requests in flight finish on the old upstream. After a drain period
the old container gets `SIGTERM`, then `SIGKILL` 10 s later. If anything fails
before the route switch, the new container is removed and the old release keeps
serving, untouched. Caddy is updated *before* the store, so a refused config
never leaves the two disagreeing.

**Log streaming.** A deploy's log is an `io.Writer` that the build process
writes to. Each line is appended to a file and to an in-memory list; every
reader keeps its own index and waits on a channel that is closed and replaced
on each append, so any number of readers (the `git push` terminal, several
dashboard tabs) see every line exactly once, whether they join at the start or
half way. Finished logs are replayed from the file. The dashboard reads SSE
with `fetch` rather than `EventSource` so the token goes in a header, not the
URL. Runtime logs come from Docker's multiplexed log stream, demuxed by hand.

**Rollbacks.** Every release is a numbered, immutable image
(`minipaas/<app>:v<N>`). A rollback creates a *new* release (v7 = rollback of
v4) that reuses v4's image and goes through the same health-checked swap, so
history only ever moves forward. The newest `MINIPAAS_KEEP_RELEASES` images are
kept; pruning goes by image, so an image shared by a build and its rollbacks
is never removed while one of them is live.

**Restarts of minipaas itself.** On start it fails deploys that were
interrupted, removes stray containers, starts the live ones if they are
stopped, and reloads Caddy (retrying until Caddy is up).

## Run it locally

Needs Docker Desktop (or any Docker engine).

```bash
cp .env.example .env    # then set MINIPAAS_TOKEN to something long
```

```bash
docker compose up -d --build
```

Open <http://localhost> and sign in with the token. Then deploy the example:

```bash
cd examples/hello-node && git init -q && git add -A && git commit -qm init
```

```bash
git push http://localhost/git/hello.git main
```

Use the token as the password. The app is then live at <http://hello.localhost>
(browsers resolve `*.localhost` to your machine).

## Run it on a VPS

1. Point DNS at the server: an `A` record for `paas.example.com` and one for
   `*.paas.example.com`.
2. Open ports 80 and 443.
3. Run the installer, which installs Docker, writes `.env` with a fresh token
   and starts everything:

```bash
curl -fsSL https://raw.githubusercontent.com/vhmkalinga/minipaas/main/install.sh | sudo DOMAIN=paas.example.com EMAIL=you@example.com bash
```

With `MINIPAAS_TLS=acme`, Caddy gets a Let's Encrypt certificate for the
dashboard and for each app's hostname as soon as it is routed.

## Deploying apps

- The app must listen on `$PORT` (8080 unless changed in the app's settings).
- With a `Dockerfile` at the repo root, it is used. Otherwise
  [Nixpacks](https://nixpacks.com) detects Node, Python, Go, Ruby, PHP, Rust,
  Java, static sites and more.
- Only pushes to `main` or `master` deploy. `git push -f` is allowed.
- Env vars are set in the dashboard; **Restart** releases the current image
  again with the new values, through the same zero-downtime path.

## API

All under `/api`, with `Authorization: Bearer <token>`.

| Method | Path | |
|---|---|---|
| GET | `/apps` | list apps |
| POST | `/apps` | `{"name"}` create |
| GET | `/apps/{name}` | app with all deploys |
| DELETE | `/apps/{name}` | stop and remove everything |
| PUT | `/apps/{name}/env` | `{"env": {...}}` |
| PUT | `/apps/{name}/settings` | `{"port", "healthPath"}` |
| POST | `/apps/{name}/restart` | release the current image again |
| POST | `/apps/{name}/rollback` | `{"deployId"}` |
| GET | `/apps/{name}/logs` | SSE: live container output |
| GET | `/deploys/{id}/logs` | SSE: build log, then `event: done` with the status |

## Security

- **The Docker socket is root on the host.** minipaas needs it to build and run
  containers, so anyone with the admin token can run anything on the box. That
  is the deal with every single-node PaaS of this kind; keep the token secret.
- Builds share the host's Docker daemon. For untrusted code you would want
  rootless Docker, a VM per build (Firecracker), or gVisor as the runtime.
- Caddy's admin API listens only on the internal Docker network and is not
  published.

## Develop

```bash
go build ./... && go vet ./...
```

```bash
cd web && npm install && npm run dev   # proxies /api to localhost:8080
```

## Limits and next steps

- One node, one admin token. No teams, no per-app tokens.
- Apps are HTTP only, one container each (no scaling, no workers, no volumes).
- A live container removed by hand is not recreated; push or roll back.
- Nixpacks is in maintenance mode; [Railpack](https://railpack.com) is its
  successor and could replace it in `build.go`.
