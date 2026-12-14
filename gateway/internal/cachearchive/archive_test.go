package cachearchive

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestExportImportGzipAndPlainTar(t *testing.T) {
	for _, compress := range []bool{false, true} {
		t.Run(map[bool]string{false: "tar", true: "tar.gz"}[compress], func(t *testing.T) {
			source := t.TempDir()
			destination := t.TempDir()
			if err := os.MkdirAll(filepath.Join(source, "objects"), 0750); err != nil {
				t.Fatal(err)
			}
			want := []byte("cached package bytes")
			if err := os.WriteFile(filepath.Join(source, "objects", "sample.blob"), want, 0640); err != nil {
				t.Fatal(err)
			}
			var archive bytes.Buffer
			if err := Export(&archive, []Component{{Name: "pacman", Root: source}}, compress); err != nil {
				t.Fatal(err)
			}
			if err := Import(bytes.NewReader(archive.Bytes()), []Component{{Name: "pacman", Root: destination}}); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(filepath.Join(destination, "objects", "sample.blob"))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("imported bytes %q; want %q", got, want)
			}
		})
	}
}

func TestImportRejectsUnknownComponent(t *testing.T) {
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "cached-object"), []byte("cached bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	if err := Export(&archive, []Component{{Name: "oci", Root: source}}, false); err != nil {
		t.Fatal(err)
	}
	err := Import(bytes.NewReader(archive.Bytes()), []Component{{Name: "apt", Root: t.TempDir()}})
	if err == nil {
		t.Fatal("expected unsupported component error")
	}
}
