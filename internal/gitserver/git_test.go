package gitserver

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vhmkalinga/minipaas/internal/store"
)

// The hook installed into repos runs os.Executable() — in tests, this test
// binary — with "hook" as its argument.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "hook" {
		os.Exit(RunHook(os.Stdin, os.Stdout))
	}
	os.Exit(m.Run())
}

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// TestPushDeploys pushes over smart HTTP and checks that the app is created,
// the commit lands in the bare repo, and the hook calls the deploy endpoint
// and relays its streamed output back to the pusher.
func TestPushDeploys(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatal(err)
	}

	var got struct{ App, Rev string }
	deployAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/deploy" || r.Header.Get("X-Minipaas-Hook") != "s3cret" {
			http.Error(w, "bad hook call", http.StatusForbidden)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		fmt.Fprintln(w, "-----> building", got.App)
		w.(http.Flusher).Flush()
		fmt.Fprintln(w, "-----> released")
	}))
	defer deployAPI.Close()

	const token = "0123456789abcdef0123"
	gs, err := New(filepath.Join(tmp, "repos"), token, deployAPI.URL, "s3cret", st)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/git/", gs)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	work := filepath.Join(tmp, "work")
	os.MkdirAll(work, 0o755)
	run(t, work, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(work, "index.js"), []byte("console.log(1)\n"), 0o644)
	run(t, work, "add", "-A")
	run(t, work, "commit", "-qm", "init")
	rev := strings.TrimSpace(run(t, work, "rev-parse", "HEAD"))

	// Wrong password is refused.
	u, _ := url.Parse(srv.URL + "/git/hello.git")
	u.User = url.UserPassword("x", "wrong")
	cmd := exec.Command("git", "push", u.String(), "main")
	cmd.Dir = work
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("push with a wrong token succeeded:\n%s", out)
	}

	u.User = url.UserPassword("x", token)
	out := run(t, work, "push", u.String(), "main")

	if _, err := st.App("hello"); err != nil {
		t.Fatalf("app not created by push: %v", err)
	}
	if got.App != "hello" || got.Rev != rev {
		t.Fatalf("hook sent app=%q rev=%q, want hello %s", got.App, got.Rev, rev)
	}
	for _, want := range []string{"remote: -----> building hello", "remote: -----> released"} {
		if !strings.Contains(out, want) {
			t.Errorf("push output lacks %q:\n%s", want, out)
		}
	}

	// A non-main branch does not deploy.
	got.App = ""
	run(t, work, "checkout", "-qb", "feature")
	out = run(t, work, "push", u.String(), "feature")
	if got.App != "" || !strings.Contains(out, "only main or master deploys") {
		t.Fatalf("feature branch push deployed or gave no notice:\n%s", out)
	}
}
