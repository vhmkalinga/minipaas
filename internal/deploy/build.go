package deploy

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/vhmkalinga/minipaas/internal/logs"
	"github.com/vhmkalinga/minipaas/internal/store"
)

// build exports the pushed commit into a fresh directory and turns it into
// an image. Build isolation comes from three things: the source is a clean
// `git archive` (no .git, nothing from earlier builds), the build itself runs
// inside BuildKit's sandbox rather than on the host, and the box only runs
// MaxBuilds builds at once, each under a timeout.
func (d *Deployer) build(ctx context.Context, l *logs.Log, app store.App, dep store.Deploy) (string, error) {
	if len(d.builds) == cap(d.builds) {
		l.Printf("Waiting for a build slot (%d builds running)", cap(d.builds))
	}
	d.builds <- struct{}{}
	defer func() { <-d.builds }()

	ctx, cancel := context.WithTimeout(ctx, d.cfg.BuildTimeout)
	defer cancel()

	dir := filepath.Join(d.cfg.BuildDir(), dep.ID)
	_ = os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)

	l.Printf("Building %s v%d from %s", app.Name, dep.Release, short(dep.Rev))
	if err := exportTree(ctx, d.RepoPath(app.Name), dep.Rev, dir); err != nil {
		return "", fmt.Errorf("export source: %w", err)
	}

	image := imageName(app.Name, dep.Release)
	var cmd *exec.Cmd
	if _, err := os.Stat(filepath.Join(dir, "Dockerfile")); err == nil {
		l.Printf("Dockerfile found: docker build")
		cmd = exec.CommandContext(ctx, "docker", "build", "--progress=plain", "-t", image, dir)
	} else {
		l.Printf("No Dockerfile: detecting the stack with Nixpacks")
		args := []string{"build", dir, "--name", image}
		// Build-time env, for frameworks that bake config in at build.
		keys := make([]string, 0, len(app.Env))
		for k := range app.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			args = append(args, "--env", k+"="+app.Env[k])
		}
		cmd = exec.CommandContext(ctx, "nixpacks", args...)
	}
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "DOCKER_BUILDKIT=1", "BUILDKIT_PROGRESS=plain")
	cmd.Stdout = l
	cmd.Stderr = l
	if err := cmd.Run(); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "", fmt.Errorf("build timed out after %s", d.cfg.BuildTimeout)
		}
		return "", fmt.Errorf("build failed: %w", err)
	}
	l.Printf("Built image %s", image)
	return image, nil
}

func short(rev string) string {
	if len(rev) > 7 {
		return rev[:7]
	}
	return rev
}

// exportTree writes the files of rev into dst using `git archive`, refusing
// any entry that would land outside dst (absolute paths, "..", or a path
// through a symlink the archive itself created).
func exportTree(ctx context.Context, repo, rev, dst string) error {
	cmd := exec.CommandContext(ctx, "git", "--git-dir", repo, "archive", "--format=tar", rev)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	exErr := extract(tar.NewReader(out), dst)
	_, _ = io.Copy(io.Discard, out)
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("git archive: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
	return exErr
}

func extract(tr *tar.Reader, dst string) error {
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		target, err := safePath(dst, h.Name)
		if err != nil {
			return err
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			mode := os.FileMode(0o644)
			if h.Mode&0o111 != 0 {
				mode = 0o755
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return err
			}
			_, err = io.Copy(f, tr)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			if err := os.Symlink(h.Linkname, target); err != nil {
				return err
			}
		default:
			// pax headers, submodule entries and the like carry no files.
		}
	}
}

// safePath joins name onto root and checks that the result, and every
// directory on the way to it, stays inside root and is not a symlink.
func safePath(root, name string) (string, error) {
	clean := filepath.Clean("/" + name) // rooted, so ".." cannot climb out
	target := filepath.Join(root, clean)
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("archive entry %q escapes the build directory", name)
	}
	parts := strings.Split(rel, string(filepath.Separator))
	p := root
	for _, part := range parts[:len(parts)-1] {
		p = filepath.Join(p, part)
		if fi, err := os.Lstat(p); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("archive entry %q goes through symlink %q", name, part)
		}
	}
	return target, nil
}
