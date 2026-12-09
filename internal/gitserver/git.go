// Package gitserver serves app repositories over git's smart HTTP protocol
// by running `git http-backend` as a CGI program, and installs the
// post-receive hook that turns a push into a deploy.
//
//	git remote add paas https://<domain>/git/<app>.git
//	git push paas main
package gitserver

import (
	"crypto/subtle"
	"fmt"
	"net/http"
	"net/http/cgi"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/vhmkalinga/minipaas/internal/store"
)

type Server struct {
	ReposDir   string
	Token      string
	HookURL    string // where the hook reaches this process, e.g. http://127.0.0.1:8080
	HookSecret string
	Store      *store.Store
	gitPath    string
	selfPath   string
}

func New(reposDir, token, hookURL, hookSecret string, st *store.Store) (*Server, error) {
	git, err := exec.LookPath("git")
	if err != nil {
		return nil, fmt.Errorf("git is required: %w", err)
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(reposDir, 0o755); err != nil {
		return nil, err
	}
	s := &Server{ReposDir: reposDir, Token: token, HookURL: hookURL, HookSecret: hookSecret, Store: st, gitPath: git, selfPath: self}
	// The binary may have moved since the repos were made: rewrite every hook.
	entries, _ := os.ReadDir(reposDir)
	for _, e := range entries {
		if e.IsDir() && strings.HasSuffix(e.Name(), ".git") {
			if err := s.writeHook(filepath.Join(reposDir, e.Name())); err != nil {
				return nil, err
			}
		}
	}
	return s, nil
}

// EnsureRepo creates the bare repository for app if it does not exist.
func (s *Server) EnsureRepo(app string) error {
	dir := filepath.Join(s.ReposDir, app+".git")
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); err == nil {
		return s.writeHook(dir)
	}
	if out, err := exec.Command(s.gitPath, "init", "--bare", "--initial-branch=main", dir).CombinedOutput(); err != nil {
		return fmt.Errorf("git init: %v: %s", err, out)
	}
	for _, kv := range [][2]string{
		{"http.receivepack", "true"},
		{"receive.denyNonFastForwards", "false"}, // allow `git push -f`, as Heroku does
	} {
		if out, err := exec.Command(s.gitPath, "--git-dir", dir, "config", kv[0], kv[1]).CombinedOutput(); err != nil {
			return fmt.Errorf("git config: %v: %s", err, out)
		}
	}
	return s.writeHook(dir)
}

func (s *Server) writeHook(dir string) error {
	hook := fmt.Sprintf("#!/bin/sh\nexec %q hook\n", s.selfPath)
	return os.WriteFile(filepath.Join(dir, "hooks", "post-receive"), []byte(hook), 0o755)
}

// ServeHTTP handles /git/<app>.git/... . The password of HTTP basic auth
// is the admin token; the user name is ignored.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, pass, ok := r.BasicAuth()
	if !ok || subtle.ConstantTimeCompare([]byte(pass), []byte(s.Token)) != 1 {
		w.Header().Set("WWW-Authenticate", `Basic realm="minipaas"`)
		http.Error(w, "authentication required: use the minipaas token as the password", http.StatusUnauthorized)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/git/")
	repo, _, _ := strings.Cut(rest, "/")
	app, isGit := strings.CutSuffix(repo, ".git")
	if !isGit || !store.ValidName(app) {
		http.Error(w, "use /git/<app>.git", http.StatusNotFound)
		return
	}

	// A push to an app that does not exist creates it, Heroku-style.
	pushing := r.URL.Query().Get("service") == "git-receive-pack" || strings.HasSuffix(r.URL.Path, "/git-receive-pack")
	if _, err := s.Store.App(app); err != nil {
		if !pushing {
			http.Error(w, "no such app", http.StatusNotFound)
			return
		}
		if _, err := s.Store.CreateApp(app); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	if err := s.EnsureRepo(app); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	h := &cgi.Handler{
		Path: s.gitPath,
		Args: []string{"http-backend"},
		Root: "/git",
		Env: []string{
			"GIT_PROJECT_ROOT=" + s.ReposDir,
			"GIT_HTTP_EXPORT_ALL=1",
			"REMOTE_USER=minipaas",
			"MINIPAAS_HOOK_URL=" + s.HookURL,
			"MINIPAAS_HOOK_SECRET=" + s.HookSecret,
		},
		Stderr: os.Stderr,
	}
	// Flush every write so the hook's build log reaches `git push` live
	// instead of in 4 KB bursts.
	h.ServeHTTP(flushWriter{w}, r)
}

type flushWriter struct{ http.ResponseWriter }

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.ResponseWriter.Write(p)
	if fl, ok := f.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
	return n, err
}
