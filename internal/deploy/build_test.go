package deploy

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func tarOf(t *testing.T, entries []tar.Header) *tar.Reader {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, h := range entries {
		h := h
		if h.Typeflag == tar.TypeReg {
			h.Size = 2
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			tw.Write([]byte("hi"))
		}
	}
	tw.Close()
	return tar.NewReader(&b)
}

func TestExtractRefusesEscapes(t *testing.T) {
	cases := map[string][]tar.Header{
		"dotdot is contained": {{Name: "../../evil", Typeflag: tar.TypeReg, Mode: 0o644}},
		"through symlink": {
			{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/tmp"},
			{Name: "link/evil", Typeflag: tar.TypeReg, Mode: 0o644},
		},
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			dst := filepath.Join(root, "build")
			os.Mkdir(dst, 0o755)
			err := extract(tarOf(t, entries), dst)
			if name == "dotdot is contained" {
				// Rooted cleaning maps ../../evil to build/evil: allowed, but inside.
				if err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(filepath.Join(dst, "evil")); err != nil {
					t.Fatalf("expected file inside build dir: %v", err)
				}
				if _, err := os.Stat(filepath.Join(root, "evil")); err == nil {
					t.Fatal("file escaped the build dir")
				}
				return
			}
			if err == nil {
				t.Fatal("expected an error for a path through a symlink")
			}
		})
	}
}

func TestExtractWritesTree(t *testing.T) {
	dst := t.TempDir()
	err := extract(tarOf(t, []tar.Header{
		{Name: "pax_global_header", Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": "abc"}},
		{Name: "src/", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "src/run.sh", Typeflag: tar.TypeReg, Mode: 0o755},
	}), dst)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(dst, "src/run.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&0o111 == 0 {
		t.Fatal("executable bit lost")
	}
}
