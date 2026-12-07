package gitserver

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// RunHook is the post-receive hook (`minipaas hook`). git runs it inside
// the bare repo after a push and relays whatever it prints back to the
// pusher as "remote:" lines. It asks the server to deploy the pushed main
// (or master) branch and copies the build log through as it streams.
func RunHook(stdin io.Reader, stdout io.Writer) int {
	gitDir := os.Getenv("GIT_DIR")
	if gitDir == "" {
		gitDir = "."
	}
	abs, err := filepath.Abs(gitDir)
	if err != nil {
		fmt.Fprintln(stdout, "minipaas: ", err)
		return 1
	}
	app := strings.TrimSuffix(filepath.Base(abs), ".git")

	var rev string
	sc := bufio.NewScanner(stdin)
	for sc.Scan() {
		f := strings.Fields(sc.Text()) // <old> <new> <ref>
		if len(f) != 3 {
			continue
		}
		switch f[2] {
		case "refs/heads/main", "refs/heads/master":
			if strings.Trim(f[1], "0") == "" {
				fmt.Fprintf(stdout, "minipaas: %s deleted, nothing to deploy\n", f[2])
				continue
			}
			rev = f[1]
		default:
			fmt.Fprintf(stdout, "minipaas: pushed %s; only main or master deploys\n", f[2])
		}
	}
	if rev == "" {
		return 0
	}

	body, _ := json.Marshal(map[string]string{"app": app, "rev": rev})
	req, err := http.NewRequest(http.MethodPost, os.Getenv("MINIPAAS_HOOK_URL")+"/internal/deploy", bytes.NewReader(body))
	if err != nil {
		fmt.Fprintln(stdout, "minipaas:", err)
		return 1
	}
	req.Header.Set("X-Minipaas-Hook", os.Getenv("MINIPAAS_HOOK_SECRET"))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fmt.Fprintln(stdout, "minipaas: could not start the deploy:", err)
		return 1
	}
	defer resp.Body.Close()
	// Copy line by line so each line is flushed to git (and the pusher) as it arrives.
	r := bufio.NewReader(resp.Body)
	for {
		line, err := r.ReadString('\n')
		if line != "" {
			io.WriteString(stdout, line)
			if f, ok := stdout.(*os.File); ok {
				f.Sync()
			}
		}
		if err != nil {
			break
		}
	}
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}
