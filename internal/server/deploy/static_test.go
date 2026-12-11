package deploy

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestWriteStaticArchiveContents(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	public := filepath.Join(workspace, "dist")
	if err := os.MkdirAll(filepath.Join(public, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(public, "index.html"), []byte("home"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(public, "assets", "app.js"), []byte("app"), 0o755); err != nil {
		t.Fatal(err)
	}

	var archive bytes.Buffer
	if err := writeStaticArchive(workspace, "dist", &archive); err != nil {
		t.Fatalf("writeStaticArchive: %v", err)
	}

	got := map[string]string{}
	modes := map[string]int64{}
	tr := tar.NewReader(bytes.NewReader(archive.Bytes()))
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		modes[header.Name] = header.Mode
		if header.Typeflag == tar.TypeReg {
			content, err := io.ReadAll(tr)
			if err != nil {
				t.Fatal(err)
			}
			got[header.Name] = string(content)
		}
	}
	if got["index.html"] != "home" || got["assets/app.js"] != "app" {
		t.Fatalf("archive contents = %#v", got)
	}
	if modes["assets/"] != 0o555 || modes["index.html"] != 0o444 {
		t.Fatalf("normalized modes = %#v", modes)
	}
}

func TestWriteStaticArchiveRejectsSymlinks(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	public := filepath.Join(workspace, "dist")
	if err := os.MkdirAll(public, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(public, "passwd")); err != nil {
		t.Fatal(err)
	}

	err := writeStaticArchive(workspace, "dist", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("got %v, want symlink rejection", err)
	}
}

func TestWriteStaticArchiveRejectsSymlinkedPublicPath(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(workspace, "dist")); err != nil {
		t.Fatal(err)
	}

	err := writeStaticArchive(workspace, "dist", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("got %v, want publicPath symlink rejection", err)
	}
}

func TestWriteStaticArchiveRejectsSpecialFiles(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	public := filepath.Join(workspace, "dist")
	if err := os.MkdirAll(public, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(public, "events"), 0o600); err != nil {
		t.Fatal(err)
	}

	err := writeStaticArchive(workspace, "dist", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "special file") {
		t.Fatalf("got %v, want special-file rejection", err)
	}
}
