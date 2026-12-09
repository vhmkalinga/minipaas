// Package api is the HTTP surface: the JSON API the dashboard uses, the
// SSE log streams, the internal endpoint the git hook calls, and the
// dashboard's static files.
package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vhmkalinga/minipaas/internal/config"
	"github.com/vhmkalinga/minipaas/internal/deploy"
	"github.com/vhmkalinga/minipaas/internal/docker"
	"github.com/vhmkalinga/minipaas/internal/gitserver"
	"github.com/vhmkalinga/minipaas/internal/logs"
	"github.com/vhmkalinga/minipaas/internal/store"
)

type API struct {
	Cfg        *config.Config
	Store      *store.Store
	Deployer   *deploy.Deployer
	Docker     *docker.Client
	Logs       *logs.Hub
	Git        *gitserver.Server
	HookSecret string
}

func (a *API) Handler() http.Handler {
	mux := http.NewServeMux()
	auth := a.requireToken

	mux.Handle("/git/", a.Git)
	mux.HandleFunc("POST /internal/deploy", a.hookDeploy)

	mux.HandleFunc("GET /api/info", auth(a.info))
	mux.HandleFunc("GET /api/apps", auth(a.listApps))
	mux.HandleFunc("POST /api/apps", auth(a.createApp))
	mux.HandleFunc("GET /api/apps/{name}", auth(a.getApp))
	mux.HandleFunc("DELETE /api/apps/{name}", auth(a.deleteApp))
	mux.HandleFunc("PUT /api/apps/{name}/env", auth(a.setEnv))
	mux.HandleFunc("PUT /api/apps/{name}/settings", auth(a.setSettings))
	mux.HandleFunc("POST /api/apps/{name}/restart", auth(a.restart))
	mux.HandleFunc("POST /api/apps/{name}/rollback", auth(a.rollback))
	mux.HandleFunc("GET /api/apps/{name}/logs", auth(a.appLogs))
	mux.HandleFunc("GET /api/deploys/{id}/logs", auth(a.deployLogs))

	mux.Handle("/", spa(a.Cfg.WebDir))
	return mux
}

func (a *API) requireToken(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if subtle.ConstantTimeCompare([]byte(tok), []byte(a.Cfg.Token)) != 1 {
			writeErr(w, http.StatusUnauthorized, errors.New("invalid or missing token"))
			return
		}
		h(w, r)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func storeErr(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	writeErr(w, http.StatusBadRequest, err)
}

func decode(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v)
}

type appView struct {
	store.App
	URL     string        `json:"url"`
	GitURL  string        `json:"gitUrl"`
	Live    *store.Deploy `json:"live,omitempty"`
	Deploys []deployView  `json:"deploys,omitempty"`
}

type deployView struct {
	store.Deploy
	CanRollback bool `json:"canRollback"`
}

func (a *API) gitURL(app string) string {
	return fmt.Sprintf("%s://%s/git/%s.git", a.Cfg.Scheme(), a.Cfg.Domain, app)
}

func (a *API) view(app store.App, withDeploys bool) appView {
	v := appView{App: app, URL: a.Cfg.AppURL(app.Name), GitURL: a.gitURL(app.Name)}
	if app.Current != "" {
		if d, err := a.Store.Deploy(app.Current); err == nil {
			v.Live = &d
		}
	}
	if withDeploys {
		for _, d := range a.Store.Deploys(app.Name) {
			v.Deploys = append(v.Deploys, deployView{d, d.Rollbackable() && d.ID != app.Current})
		}
	} else if ds := a.Store.Deploys(app.Name); len(ds) > 0 {
		v.Deploys = []deployView{{ds[0], false}} // latest only, for the list
	}
	return v
}

func (a *API) info(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{
		"domain": a.Cfg.Domain,
		"scheme": a.Cfg.Scheme(),
		"tls":    a.Cfg.TLS,
	})
}

func (a *API) listApps(w http.ResponseWriter, r *http.Request) {
	out := []appView{}
	for _, app := range a.Store.Apps() {
		out = append(out, a.view(app, false))
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *API) createApp(w http.ResponseWriter, r *http.Request) {
	var in struct{ Name string }
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if _, err := a.Store.App(in.Name); err == nil {
		writeErr(w, http.StatusConflict, fmt.Errorf("app %q already exists", in.Name))
		return
	}
	app, err := a.Store.CreateApp(in.Name)
	if err != nil {
		storeErr(w, err)
		return
	}
	if err := a.Git.EnsureRepo(app.Name); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusCreated, a.view(app, true))
}

func (a *API) getApp(w http.ResponseWriter, r *http.Request) {
	app, err := a.Store.App(r.PathValue("name"))
	if err != nil {
		storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a.view(app, true))
}

func (a *API) deleteApp(w http.ResponseWriter, r *http.Request) {
	if err := a.Deployer.DeleteApp(r.Context(), r.PathValue("name")); err != nil {
		storeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) setEnv(w http.ResponseWriter, r *http.Request) {
	var in struct{ Env map[string]string }
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	for k := range in.Env {
		if k == "" || strings.ContainsAny(k, "= \t\n") {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("invalid variable name %q", k))
			return
		}
		if k == "PORT" {
			writeErr(w, http.StatusBadRequest, errors.New("PORT is set by minipaas: change the port in settings"))
			return
		}
	}
	app, err := a.Store.UpdateApp(r.PathValue("name"), func(x *store.App) error {
		x.Env = in.Env
		if x.Env == nil {
			x.Env = map[string]string{}
		}
		return nil
	})
	if err != nil {
		storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a.view(app, true))
}

func (a *API) setSettings(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Port       int
		HealthPath string
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if in.Port < 1 || in.Port > 65535 {
		writeErr(w, http.StatusBadRequest, errors.New("port must be 1-65535"))
		return
	}
	if !strings.HasPrefix(in.HealthPath, "/") {
		writeErr(w, http.StatusBadRequest, errors.New("health path must start with /"))
		return
	}
	app, err := a.Store.UpdateApp(r.PathValue("name"), func(x *store.App) error {
		x.Port, x.HealthPath = in.Port, in.HealthPath
		return nil
	})
	if err != nil {
		storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a.view(app, true))
}

func (a *API) restart(w http.ResponseWriter, r *http.Request) {
	d, err := a.Deployer.Restart(r.PathValue("name"))
	if err != nil {
		storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, d)
}

func (a *API) rollback(w http.ResponseWriter, r *http.Request) {
	var in struct{ DeployID string }
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	d, err := a.Deployer.Rollback(r.PathValue("name"), in.DeployID)
	if err != nil {
		storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, d)
}

// sse prepares a Server-Sent Events response.
func sse(w http.ResponseWriter) (send func(event, data string) error, ok bool) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return nil, false
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	fl.Flush()
	return func(event, data string) error {
		var b strings.Builder
		if event != "" {
			b.WriteString("event: " + event + "\n")
		}
		for _, line := range strings.Split(data, "\n") {
			b.WriteString("data: " + line + "\n")
		}
		b.WriteString("\n")
		if _, err := io.WriteString(w, b.String()); err != nil {
			return err
		}
		fl.Flush()
		return nil
	}, true
}

// deployLogs streams a deploy's build log: what is written so far, then
// live lines until the deploy ends, then a "done" event with its status.
func (a *API) deployLogs(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := a.Store.Deploy(id); err != nil {
		storeErr(w, err)
		return
	}
	send, ok := sse(w)
	if !ok {
		return
	}
	if err := a.Logs.Follow(r.Context(), id, func(s string) error { return send("", s) }); err != nil {
		return
	}
	d, _ := a.Store.Deploy(id)
	_ = send("done", d.Status)
}

// appLogs streams the live container's stdout and stderr.
func (a *API) appLogs(w http.ResponseWriter, r *http.Request) {
	app, err := a.Store.App(r.PathValue("name"))
	if err != nil {
		storeErr(w, err)
		return
	}
	if app.Current == "" {
		writeErr(w, http.StatusNotFound, errors.New("nothing is deployed yet"))
		return
	}
	cur, err := a.Store.Deploy(app.Current)
	if err != nil {
		storeErr(w, err)
		return
	}
	send, ok := sse(w)
	if !ok {
		return
	}
	lw := &lineWriter{fn: func(s string) error { return send("", s) }}
	_ = a.Docker.Logs(r.Context(), cur.Container, true, 200, lw)
	lw.flush()
	_ = send("done", "container log stream ended")
}

type lineWriter struct {
	buf []byte
	fn  func(string) error
}

func (l *lineWriter) Write(p []byte) (int, error) {
	l.buf = append(l.buf, p...)
	for {
		i := strings.IndexByte(string(l.buf), '\n')
		if i < 0 {
			break
		}
		line := strings.TrimRight(string(l.buf[:i]), "\r")
		l.buf = l.buf[i+1:]
		if err := l.fn(line); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (l *lineWriter) flush() {
	if len(l.buf) > 0 {
		_ = l.fn(string(l.buf))
		l.buf = nil
	}
}

// hookDeploy is called by the post-receive hook. It starts the deploy and
// streams the build log back as plain text, which git shows the pusher.
func (a *API) hookDeploy(w http.ResponseWriter, r *http.Request) {
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Minipaas-Hook")), []byte(a.HookSecret)) != 1 {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	var in struct{ App, Rev string }
	if err := decode(r, &in); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	d, err := a.Deployer.Push(in.App, in.Rev)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	fl, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	fmt.Fprintf(w, "-----> minipaas: deploying %s as v%d\n", in.App, d.Release)
	if fl != nil {
		fl.Flush()
	}
	// The deploy keeps going if the pusher hangs up; only the stream stops.
	_ = a.Logs.Follow(r.Context(), d.ID, func(s string) error {
		if _, err := io.WriteString(w, s+"\n"); err != nil {
			return err
		}
		if fl != nil {
			fl.Flush()
		}
		return nil
	})
	if final, err := a.Store.Deploy(d.ID); err == nil && final.Status != store.Live {
		fmt.Fprintf(w, "-----> v%d did not go live (%s). The previous release is still serving.\n", final.Release, final.Status)
	}
}

// spa serves the built dashboard, falling back to index.html for client routes.
func spa(dir string) http.Handler {
	fs := http.FileServer(http.Dir(dir))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := filepath.Join(dir, filepath.Clean("/"+r.URL.Path))
		if fi, err := os.Stat(p); err != nil || fi.IsDir() {
			http.ServeFile(w, r, filepath.Join(dir, "index.html"))
			return
		}
		if strings.HasPrefix(r.URL.Path, "/assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		fs.ServeHTTP(w, r)
	})
}

// Shutdown helper kept here so main stays short.
func Serve(ctx context.Context, srv *http.Server) error {
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(sctx)
	}
}
