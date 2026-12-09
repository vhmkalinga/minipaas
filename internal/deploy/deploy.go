// Package deploy turns a pushed commit (or an old image) into the live
// container behind an app's hostname.
//
// The order of a release is what makes it zero-downtime:
//
//  1. build the image (pushes only) in a throwaway directory
//  2. start the new container next to the old one
//  3. wait until it answers HTTP on its port
//  4. point Caddy at it (graceful: in-flight requests finish)
//  5. record it as live
//  6. after a drain period, SIGTERM the old container
//
// Any failure before step 4 leaves the old release untouched and serving.
package deploy

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/vhmkalinga/minipaas/internal/caddy"
	"github.com/vhmkalinga/minipaas/internal/config"
	"github.com/vhmkalinga/minipaas/internal/docker"
	"github.com/vhmkalinga/minipaas/internal/logs"
	"github.com/vhmkalinga/minipaas/internal/store"
)

type Deployer struct {
	cfg    *config.Config
	st     *store.Store
	dk     *docker.Client
	router *caddy.Router
	logs   *logs.Hub

	builds chan struct{} // limits concurrent builds on the box
	mu     sync.Mutex
	locks  map[string]*sync.Mutex // one release at a time per app

	// routeMu orders route changes across apps. Rendering the routing table
	// and recording the new live deploy must happen as one step, or a
	// concurrent deploy of another app could render a table from before the
	// promotion and point this app back at the container about to be retired.
	routeMu sync.Mutex
}

func New(cfg *config.Config, st *store.Store, dk *docker.Client, router *caddy.Router, hub *logs.Hub) *Deployer {
	return &Deployer{
		cfg: cfg, st: st, dk: dk, router: router, logs: hub,
		builds: make(chan struct{}, cfg.MaxBuilds),
		locks:  map[string]*sync.Mutex{},
	}
}

func (d *Deployer) appLock(app string) *sync.Mutex {
	d.mu.Lock()
	defer d.mu.Unlock()
	m, ok := d.locks[app]
	if !ok {
		m = &sync.Mutex{}
		d.locks[app] = m
	}
	return m
}

func (d *Deployer) RepoPath(app string) string {
	return filepath.Join(d.cfg.ReposDir(), app+".git")
}

func imageName(app string, release int) string {
	return fmt.Sprintf("minipaas/%s:v%d", app, release)
}

func containerName(app string, release int) string {
	return fmt.Sprintf("mp-%s-v%d", app, release)
}

// Push records and starts a deploy of a pushed commit.
func (d *Deployer) Push(app, rev string) (store.Deploy, error) {
	dep, err := d.st.NewDeploy(app, store.KindPush, rev, "", "")
	if err != nil {
		return dep, err
	}
	return dep, d.start(dep)
}

// Rollback puts the image of an earlier deploy live again as a new release.
func (d *Deployer) Rollback(app, targetID string) (store.Deploy, error) {
	t, err := d.st.Deploy(targetID)
	if err != nil || t.App != app {
		return store.Deploy{}, store.ErrNotFound
	}
	if !t.Rollbackable() {
		return store.Deploy{}, fmt.Errorf("release v%d cannot be rolled back to: its image is gone or it never went live", t.Release)
	}
	dep, err := d.st.NewDeploy(app, store.KindRollback, t.Rev, t.ID, t.Image)
	if err != nil {
		return dep, err
	}
	return dep, d.start(dep)
}

// Restart releases the current image again, picking up changed env and settings.
func (d *Deployer) Restart(app string) (store.Deploy, error) {
	a, err := d.st.App(app)
	if err != nil {
		return store.Deploy{}, err
	}
	if a.Current == "" {
		return store.Deploy{}, errors.New("nothing is deployed yet: push first")
	}
	cur, err := d.st.Deploy(a.Current)
	if err != nil {
		return store.Deploy{}, err
	}
	dep, err := d.st.NewDeploy(app, store.KindRestart, cur.Rev, cur.ID, cur.Image)
	if err != nil {
		return dep, err
	}
	return dep, d.start(dep)
}

func (d *Deployer) start(dep store.Deploy) error {
	l, err := d.logs.Open(dep.ID)
	if err != nil {
		return err
	}
	go d.run(dep, l)
	return nil
}

func (d *Deployer) run(dep store.Deploy, l *logs.Log) {
	lock := d.appLock(dep.App)
	lock.Lock()
	defer lock.Unlock()

	fail := func(err error) {
		l.Printf("Deploy failed: %v", err)
		_, _ = d.st.UpdateDeploy(dep.ID, func(x *store.Deploy) {
			x.Status = store.Failed
			x.Error = err.Error()
			x.FinishedAt = time.Now().UTC()
		})
		l.Close()
	}

	// Two quick pushes: only the newest is worth building.
	if dep.Kind == store.KindPush {
		for _, o := range d.st.Deploys(dep.App) {
			if o.Kind == store.KindPush && o.Release > dep.Release && o.Status == store.Queued {
				fail(fmt.Errorf("skipped: newer push v%d is queued", o.Release))
				return
			}
		}
	}

	app, err := d.st.App(dep.App)
	if err != nil {
		fail(err)
		return
	}

	ctx := context.Background()

	if dep.Kind == store.KindPush {
		dep, _ = d.st.UpdateDeploy(dep.ID, func(x *store.Deploy) { x.Status = store.Building })
		image, err := d.build(ctx, l, app, dep)
		if err != nil {
			fail(err)
			return
		}
		dep, _ = d.st.UpdateDeploy(dep.ID, func(x *store.Deploy) { x.Image = image })
	} else {
		ok, err := d.dk.ImageExists(ctx, dep.Image)
		if err != nil || !ok {
			fail(fmt.Errorf("image %s is not available", dep.Image))
			return
		}
		src := dep.SourceID
		l.Printf("Reusing image %s from %s", dep.Image, src)
	}

	dep, _ = d.st.UpdateDeploy(dep.ID, func(x *store.Deploy) {
		x.Status = store.Deploying
		x.Port = app.Port
		x.Container = containerName(app.Name, dep.Release)
	})

	if err := d.release(ctx, l, app, dep); err != nil {
		if dep.Kind == store.KindPush {
			_ = d.dk.RemoveImage(ctx, dep.Image)
			_, _ = d.st.UpdateDeploy(dep.ID, func(x *store.Deploy) { x.ImagePruned = true })
		}
		fail(err)
		return
	}
}

// release starts the container, health-checks it, switches traffic, and
// retires the previous container.
func (d *Deployer) release(ctx context.Context, l *logs.Log, app store.App, dep store.Deploy) error {
	name := dep.Container
	l.Printf("Starting container %s", name)
	_ = d.dk.RemoveContainer(ctx, name) // a leftover from an interrupted attempt

	env := []string{"PORT=" + strconv.Itoa(app.Port)}
	keys := make([]string, 0, len(app.Env))
	for k := range app.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		env = append(env, k+"="+app.Env[k])
	}

	id, err := d.dk.CreateContainer(ctx, name, docker.ContainerSpec{
		Image:  dep.Image,
		Env:    env,
		Labels: map[string]string{"minipaas.app": app.Name, "minipaas.deploy": dep.ID},
		HostConfig: docker.HostConfig{
			NetworkMode:   d.cfg.Network,
			Memory:        int64(d.cfg.AppMemoryMB) << 20,
			NanoCPUs:      int64(d.cfg.AppCPUs * 1e9),
			PidsLimit:     512,
			SecurityOpt:   []string{"no-new-privileges"},
			CapDrop:       []string{"NET_RAW"},
			RestartPolicy: docker.RestartPolicy{Name: "unless-stopped"},
			LogConfig: &docker.LogConfig{Type: "json-file", Config: map[string]string{
				"max-size": "10m", "max-file": "3",
			}},
		},
	})
	if err != nil {
		return err
	}
	cleanup := func() { _ = d.dk.RemoveContainer(context.Background(), id) }
	if err := d.dk.StartContainer(ctx, id); err != nil {
		cleanup()
		return err
	}

	l.Printf("Waiting for HTTP on port %d (path %s)", app.Port, app.HealthPath)
	if err := d.waitHealthy(ctx, l, id, name, app); err != nil {
		l.Printf("Last output of %s:", name)
		_ = d.dk.Logs(ctx, id, false, 40, l)
		cleanup()
		return err
	}

	// Switch traffic. Caddy first: if it refuses the config, nothing has
	// changed and the old release keeps serving.
	upstream := fmt.Sprintf("%s:%d", name, app.Port)
	d.routeMu.Lock()
	if err := d.syncRoutesLocked(ctx, map[string]string{app.Name: upstream}); err != nil {
		d.routeMu.Unlock()
		cleanup()
		return err
	}
	prevID, err := d.st.Promote(app.Name, dep.ID)
	d.routeMu.Unlock()
	if err != nil {
		cleanup()
		return err
	}
	l.Printf("Released v%d: %s", dep.Release, d.cfg.AppURL(app.Name))
	l.Close()

	if prevID != "" && prevID != dep.ID {
		if prev, err := d.st.Deploy(prevID); err == nil && prev.Container != "" {
			go d.retire(prev.Container)
		}
	}
	d.prune(app.Name)
	return nil
}

// retire stops a replaced container once requests in flight have had time to finish.
func (d *Deployer) retire(container string) {
	time.Sleep(d.cfg.DrainPeriod)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := d.dk.StopContainer(ctx, container, 10); err != nil && !errors.Is(err, docker.ErrNotFound) {
		log.Printf("stop %s: %v", container, err)
	}
	if err := d.dk.RemoveContainer(ctx, container); err != nil {
		log.Printf("remove %s: %v", container, err)
	}
}

func (d *Deployer) waitHealthy(ctx context.Context, l *logs.Log, id, name string, app store.App) error {
	url := fmt.Sprintf("http://%s:%d%s", name, app.Port, app.HealthPath)
	hc := &http.Client{
		Timeout:       3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	deadline := time.Now().Add(d.cfg.HealthWait)
	var last error
	for {
		st, err := d.dk.InspectContainer(ctx, id)
		if err != nil {
			return err
		}
		if !st.Running {
			return fmt.Errorf("container exited (code %d) before it was healthy", st.ExitCode)
		}
		resp, err := hc.Get(url)
		if err == nil {
			resp.Body.Close()
			// Any answer below 500 means the app is up and routing requests.
			if resp.StatusCode < 500 {
				l.Printf("Health check passed (HTTP %d)", resp.StatusCode)
				return nil
			}
			last = fmt.Errorf("HTTP %d", resp.StatusCode)
		} else {
			last = err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("no healthy answer on port %d within %s (last: %v); does the app listen on $PORT?", app.Port, d.cfg.HealthWait, last)
		}
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// SyncRoutes loads Caddy with a route for every live app. override maps an
// app name to an upstream to use instead of what the store says (the
// release being switched to, before it is recorded).
func (d *Deployer) SyncRoutes(ctx context.Context, override map[string]string) error {
	d.routeMu.Lock()
	defer d.routeMu.Unlock()
	return d.syncRoutesLocked(ctx, override)
}

// syncRoutesLocked is SyncRoutes for callers that hold routeMu.
func (d *Deployer) syncRoutesLocked(ctx context.Context, override map[string]string) error {
	var routes []caddy.Route
	for _, a := range d.st.Apps() {
		up, ok := override[a.Name]
		if !ok {
			if a.Current == "" {
				continue
			}
			cur, err := d.st.Deploy(a.Current)
			if err != nil || cur.Container == "" {
				continue
			}
			up = fmt.Sprintf("%s:%d", cur.Container, cur.Port)
		}
		routes = append(routes, caddy.Route{Host: d.cfg.AppHost(a.Name), Upstream: up})
	}
	return d.router.Load(ctx, routes)
}

// prune removes images no longer needed: everything but the live one and
// the newest KeepReleases rollback targets. Images are shared between a
// build and the rollbacks that reuse it, so pruning goes by image.
func (d *Deployer) prune(app string) {
	a, err := d.st.App(app)
	if err != nil {
		return
	}
	keep := map[string]bool{}
	kept := 0
	for _, dep := range d.st.Deploys(app) { // newest first
		if dep.ID == a.Current {
			keep[dep.Image] = true
			continue
		}
		if dep.Rollbackable() && !keep[dep.Image] && kept < d.cfg.KeepReleases {
			keep[dep.Image] = true
			kept++
		}
	}
	for _, dep := range d.st.Deploys(app) {
		if dep.Image == "" || dep.ImagePruned || keep[dep.Image] {
			continue
		}
		if dep.Status == store.Queued || dep.Status == store.Building || dep.Status == store.Deploying {
			continue
		}
		if err := d.dk.RemoveImage(context.Background(), dep.Image); err != nil {
			log.Printf("prune %s: %v", dep.Image, err)
			continue
		}
		img := dep.Image
		for _, o := range d.st.Deploys(app) {
			if o.Image == img {
				_, _ = d.st.UpdateDeploy(o.ID, func(x *store.Deploy) { x.ImagePruned = true })
			}
		}
	}
}

// DeleteApp stops everything an app runs and forgets it.
func (d *Deployer) DeleteApp(ctx context.Context, app string) error {
	lock := d.appLock(app)
	lock.Lock()
	defer lock.Unlock()
	deploys := d.st.Deploys(app)
	if err := d.st.DeleteApp(app); err != nil {
		return err
	}
	if err := d.SyncRoutes(ctx, nil); err != nil {
		log.Printf("delete %s: %v", app, err)
	}
	cs, _ := d.dk.ListContainers(ctx, "minipaas.app="+app)
	for _, c := range cs {
		_ = d.dk.RemoveContainer(ctx, c.Id)
	}
	seen := map[string]bool{}
	for _, dep := range deploys {
		if dep.Image != "" && !seen[dep.Image] {
			seen[dep.Image] = true
			_ = d.dk.RemoveImage(ctx, dep.Image)
		}
		d.logs.Remove(dep.ID)
	}
	return os.RemoveAll(d.RepoPath(app))
}

// Reconcile brings the box back in line with the store after a restart of
// minipaas: interrupted deploys are failed, stray containers removed, live
// ones started, and Caddy reloaded (retrying until Caddy is up).
func (d *Deployer) Reconcile(ctx context.Context) {
	live := map[string]bool{}
	for _, a := range d.st.Apps() {
		if a.Current != "" {
			if cur, err := d.st.Deploy(a.Current); err == nil {
				live[cur.Container] = true
			}
		}
	}
	for _, dep := range d.st.AllDeploys() {
		switch dep.Status {
		case store.Queued, store.Building, store.Deploying:
			_, _ = d.st.UpdateDeploy(dep.ID, func(x *store.Deploy) {
				x.Status = store.Failed
				x.Error = "interrupted: minipaas restarted during the deploy"
				x.FinishedAt = time.Now().UTC()
			})
		}
	}
	if err := d.dk.EnsureNetwork(ctx, d.cfg.Network); err != nil {
		log.Printf("network %s: %v", d.cfg.Network, err)
	}
	cs, err := d.dk.ListContainers(ctx, "minipaas.app")
	if err != nil {
		log.Printf("list containers: %v", err)
	}
	for _, c := range cs {
		name := ""
		if len(c.Names) > 0 {
			name = c.Names[0][1:] // names come with a leading slash
		}
		if !live[name] {
			log.Printf("removing stray container %s", name)
			_ = d.dk.RemoveContainer(ctx, c.Id)
		} else if c.State != "running" {
			log.Printf("starting %s", name)
			if err := d.dk.StartContainer(ctx, c.Id); err != nil {
				log.Printf("start %s: %v", name, err)
			}
		}
	}
	go func() {
		for wait := time.Second; ; wait = min(wait*2, 30*time.Second) {
			err := d.SyncRoutes(context.Background(), nil)
			if err == nil {
				log.Printf("caddy routes loaded")
				return
			}
			log.Printf("caddy not ready (%v), retrying in %s", err, wait)
			time.Sleep(wait)
		}
	}()
}
