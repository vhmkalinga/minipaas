// Package store keeps apps and deploys in a single JSON file.
//
// One VPS, a handful of apps: a mutex and an atomic rename are all the
// database this needs. Every getter returns a copy, so callers can never
// mutate shared state without going through Update.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"sync"
	"time"
)

var ErrNotFound = errors.New("not found")

var nameRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,29}$`)

// ValidName reports whether s can be an app name (and so a DNS label,
// a docker name fragment and a repo directory).
func ValidName(s string) bool { return nameRe.MatchString(s) }

type App struct {
	Name        string            `json:"name"`
	Port        int               `json:"port"`
	HealthPath  string            `json:"healthPath"`
	Env         map[string]string `json:"env"`
	Current     string            `json:"current"` // id of the live deploy, "" if none
	NextRelease int               `json:"nextRelease"`
	CreatedAt   time.Time         `json:"createdAt"`
}

// Deploy statuses.
const (
	Queued     = "queued"
	Building   = "building"
	Deploying  = "deploying"
	Live       = "live"
	Superseded = "superseded"
	Failed     = "failed"
)

// Deploy kinds.
const (
	KindPush     = "push"
	KindRollback = "rollback"
	KindRestart  = "restart"
)

type Deploy struct {
	ID          string    `json:"id"`
	App         string    `json:"app"`
	Release     int       `json:"release"`
	Kind        string    `json:"kind"`
	Rev         string    `json:"rev"`
	SourceID    string    `json:"sourceId,omitempty"` // for rollback/restart: the deploy whose image is reused
	Status      string    `json:"status"`
	Image       string    `json:"image"`
	Container   string    `json:"container"`
	Port        int       `json:"port"` // the port the container was started with
	Error       string    `json:"error,omitempty"`
	ImagePruned bool      `json:"imagePruned"`
	CreatedAt   time.Time `json:"createdAt"`
	FinishedAt  time.Time `json:"finishedAt,omitempty"`
}

// Rollbackable reports whether this deploy's image can be put live again.
func (d *Deploy) Rollbackable() bool {
	return (d.Status == Live || d.Status == Superseded) && !d.ImagePruned && d.Image != ""
}

type data struct {
	Apps    map[string]*App    `json:"apps"`
	Deploys map[string]*Deploy `json:"deploys"`
}

type Store struct {
	mu   sync.Mutex
	path string
	d    data
}

func Open(path string) (*Store, error) {
	s := &Store{path: path, d: data{Apps: map[string]*App{}, Deploys: map[string]*Deploy{}}}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, os.MkdirAll(filepath.Dir(path), 0o755)
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &s.d); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if s.d.Apps == nil {
		s.d.Apps = map[string]*App{}
	}
	if s.d.Deploys == nil {
		s.d.Deploys = map[string]*Deploy{}
	}
	return s, nil
}

// save must be called with mu held.
func (s *Store) save() error {
	b, err := json.MarshalIndent(&s.d, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func copyApp(a *App) App {
	c := *a
	c.Env = make(map[string]string, len(a.Env))
	for k, v := range a.Env {
		c.Env[k] = v
	}
	return c
}

func (s *Store) CreateApp(name string) (App, error) {
	if !ValidName(name) {
		return App{}, fmt.Errorf("invalid app name %q: use 1-30 lowercase letters, digits and dashes, starting with a letter", name)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if a, ok := s.d.Apps[name]; ok {
		return copyApp(a), nil
	}
	a := &App{Name: name, Port: 8080, HealthPath: "/", Env: map[string]string{}, NextRelease: 1, CreatedAt: time.Now().UTC()}
	s.d.Apps[name] = a
	return copyApp(a), s.save()
}

func (s *Store) App(name string) (App, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.d.Apps[name]
	if !ok {
		return App{}, ErrNotFound
	}
	return copyApp(a), nil
}

func (s *Store) Apps() []App {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]App, 0, len(s.d.Apps))
	for _, a := range s.d.Apps {
		out = append(out, copyApp(a))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// UpdateApp applies fn to the app and saves.
func (s *Store) UpdateApp(name string, fn func(*App) error) (App, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.d.Apps[name]
	if !ok {
		return App{}, ErrNotFound
	}
	c := copyApp(a)
	if err := fn(&c); err != nil {
		return App{}, err
	}
	s.d.Apps[name] = &c
	return copyApp(&c), s.save()
}

func (s *Store) DeleteApp(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.d.Apps[name]; !ok {
		return ErrNotFound
	}
	delete(s.d.Apps, name)
	for id, d := range s.d.Deploys {
		if d.App == name {
			delete(s.d.Deploys, id)
		}
	}
	return s.save()
}

// NewDeploy allocates the app's next release number and records a queued deploy.
func (s *Store) NewDeploy(app, kind, rev, sourceID, image string) (Deploy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.d.Apps[app]
	if !ok {
		return Deploy{}, ErrNotFound
	}
	n := a.NextRelease
	a.NextRelease++
	d := &Deploy{
		ID:        fmt.Sprintf("%s-v%d", app, n),
		App:       app,
		Release:   n,
		Kind:      kind,
		Rev:       rev,
		SourceID:  sourceID,
		Status:    Queued,
		Image:     image,
		CreatedAt: time.Now().UTC(),
	}
	s.d.Deploys[d.ID] = d
	return *d, s.save()
}

func (s *Store) Deploy(id string) (Deploy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.d.Deploys[id]
	if !ok {
		return Deploy{}, ErrNotFound
	}
	return *d, nil
}

// Deploys returns an app's deploys, newest first.
func (s *Store) Deploys(app string) []Deploy {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Deploy
	for _, d := range s.d.Deploys {
		if d.App == app {
			out = append(out, *d)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Release > out[j].Release })
	return out
}

// AllDeploys returns every deploy, in no particular order.
func (s *Store) AllDeploys() []Deploy {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Deploy, 0, len(s.d.Deploys))
	for _, d := range s.d.Deploys {
		out = append(out, *d)
	}
	return out
}

func (s *Store) UpdateDeploy(id string, fn func(*Deploy)) (Deploy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.d.Deploys[id]
	if !ok {
		return Deploy{}, ErrNotFound
	}
	fn(d)
	return *d, s.save()
}

// Promote makes deploy id the app's live deploy in one write: the deploy
// becomes Live, the one it replaces becomes Superseded. It returns the
// replaced deploy id ("" if none).
func (s *Store) Promote(app, id string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.d.Apps[app]
	if !ok {
		return "", ErrNotFound
	}
	d, ok := s.d.Deploys[id]
	if !ok {
		return "", ErrNotFound
	}
	prev := a.Current
	if p, ok := s.d.Deploys[prev]; ok && prev != id {
		p.Status = Superseded
	}
	a.Current = id
	d.Status = Live
	d.FinishedAt = time.Now().UTC()
	return prev, s.save()
}
