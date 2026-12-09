// SPDX-License-Identifier: AGPL-3.0-only

package remote

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"maps"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// untar returns the regular files and symlinks of a packed context by name.
func untar(t *testing.T, data []byte) map[string]string {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("gzip: %v", err)
	}
	out := map[string]string{}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("tar: %v", err)
		}
		switch h.Typeflag {
		case tar.TypeReg:
			b, _ := io.ReadAll(tr)
			out[h.Name] = string(b)
		case tar.TypeSymlink:
			out[h.Name] = "-> " + h.Linkname
		case tar.TypeDir:
			out[h.Name] = "<dir>"
		}
	}
}

func TestPackContextNestedDirsAndSymlinks(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		testDockerfile:       testDockerfileBody,
		testMainGo:           testMainGoBody,
		"pkg/util/util.go":   "package util\n",
		"static/css/app.css": "body{}\n",
	})
	if err := os.Symlink(testMainGo, filepath.Join(dir, "link.go")); err != nil {
		t.Fatal(err)
	}

	data, err := PackContext(dir, testDockerfile, MaxContextBytes)
	if err != nil {
		t.Fatalf("PackContext: %v", err)
	}
	got := untar(t, data)
	for name, want := range map[string]string{
		testDockerfile:       testDockerfileBody,
		"pkg/util/util.go":   "package util\n",
		"static/css/app.css": "body{}\n",
		"link.go":            "-> main.go",
		"pkg/util/":          "<dir>",
	} {
		if got[name] != want {
			t.Errorf("%s = %q, want %q", name, got[name], want)
		}
	}
}

func TestPackContextIsDeterministic(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{testDockerfile: testDockerfileBody, "a/b.txt": "b", "c.txt": "c"})
	first, err := PackContext(dir, testDockerfile, MaxContextBytes)
	if err != nil {
		t.Fatal(err)
	}
	second, err := PackContext(dir, testDockerfile, MaxContextBytes)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		t.Error("packing the same files twice gave different bytes")
	}
}

func TestPackContextUsesTheDockerfileIgnoreFile(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		testProdDockerfile: testDockerfileBody,
		testProdIgnore:     testSecretFile + "\n",
		testDockerignore:   "other.txt\n",
		testSecretFile:     testSecretBody,
		testOtherFile:      "root ignore file is not applied",
		testMainGo:         testMainGoBody,
	})
	data, err := PackContext(dir, testProdDockerfile, MaxContextBytes)
	if err != nil {
		t.Fatal(err)
	}
	got := untar(t, data)
	if _, ok := got[testSecretFile]; ok {
		t.Error("secret.env was packed despite Dockerfile.prod.dockerignore")
	}
	for _, want := range []string{testProdDockerfile, testProdIgnore, testOtherFile, testMainGo} {
		if _, ok := got[want]; !ok {
			t.Errorf("%s missing; got %v", want, slices.Sorted(maps.Keys(got)))
		}
	}
}

func TestPackContextDockerfileIgnoreFileInASubfolder(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"docker/Dockerfile":              testDockerfileBody,
		"docker/Dockerfile.dockerignore": "docker/secret.env\n**/*.pem\n",
		"docker/secret.env":              testSecretBody,
		"certs/key.pem":                  "private",
		testMainGo:                       testMainGoBody,
	})
	data, err := PackContext(dir, "docker/Dockerfile", MaxContextBytes)
	if err != nil {
		t.Fatal(err)
	}
	got := untar(t, data)
	for _, gone := range []string{"docker/secret.env", "certs/key.pem"} {
		if _, ok := got[gone]; ok {
			t.Errorf("%s was packed despite docker/Dockerfile.dockerignore", gone)
		}
	}
	if _, ok := got[testMainGo]; !ok {
		t.Errorf("main.go missing; got %v", slices.Sorted(maps.Keys(got)))
	}
}

func TestPackContextFallsBackToTheRootIgnoreFile(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		testProdDockerfile: testDockerfileBody,
		testDockerignore:   "secret.env\n",
		testSecretFile:     testSecretBody,
	})
	data, err := PackContext(dir, testProdDockerfile, MaxContextBytes)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := untar(t, data)[testSecretFile]; ok {
		t.Error("secret.env was packed despite the root .dockerignore")
	}
}

func TestPackContextHonorsDockerignore(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		testDockerignore:        "# comment\n.git\nnode_modules\n*.log\n!keep.log\nbuild/\n",
		testDockerfile:          testDockerfileBody,
		testMainGo:              testMainGoBody,
		".git/HEAD":             "ref\n",
		"node_modules/x/y.js":   "y",
		"debug.log":             "noise",
		"keep.log":              "kept",
		"build/out.bin":         "bin",
		"src/node_modules/z.js": "z",
	})

	data, err := PackContext(dir, testDockerfile, MaxContextBytes)
	if err != nil {
		t.Fatalf("PackContext: %v", err)
	}
	got := untar(t, data)
	names := slices.Sorted(maps.Keys(got))
	for _, gone := range []string{".git/HEAD", "node_modules/x/y.js", "debug.log", "build/out.bin"} {
		if _, ok := got[gone]; ok {
			t.Errorf("%s was packed despite .dockerignore; packed: %v", gone, names)
		}
	}
	for _, kept := range []string{testMainGo, "keep.log", testDockerfile, testDockerignore, "src/node_modules/z.js"} {
		if _, ok := got[kept]; !ok {
			t.Errorf("%s is missing; packed: %v", kept, names)
		}
	}
}

func TestPackContextKeepsIgnoredDockerfile(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{testDockerignore: "Dockerfile\n*.md\n", testDockerfile: testDockerfileBody, "README.md": "x"})
	data, err := PackContext(dir, testDockerfile, MaxContextBytes)
	if err != nil {
		t.Fatal(err)
	}
	got := untar(t, data)
	if _, ok := got[testDockerfile]; !ok {
		t.Error("the Dockerfile was dropped; a build can't run without it")
	}
	if _, ok := got["README.md"]; ok {
		t.Error("README.md should be ignored")
	}
}

func TestPackContextSizeLimit(t *testing.T) {
	dir := t.TempDir()
	// Random bytes don't compress, so the limit is hit by what is written.
	big := make([]byte, 200*1024)
	rand.New(rand.NewSource(1)).Read(big)
	writeFiles(t, dir, map[string]string{testDockerfile: testDockerfileBody})
	for _, name := range []string{"data/a.bin", "data/b.bin", "assets/c.bin"} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, big, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	_, err := PackContext(dir, testDockerfile, 300*1024)
	var tooLarge *ContextTooLargeError
	if !errors.As(err, &tooLarge) {
		t.Fatalf("err = %v, want *ContextTooLargeError", err)
	}
	if tooLarge.Limit != 300*1024 || tooLarge.Size <= tooLarge.Limit {
		t.Errorf("size %d, limit %d", tooLarge.Size, tooLarge.Limit)
	}
	if len(tooLarge.Largest) == 0 || tooLarge.Largest[0].Name != "data" {
		t.Errorf("largest = %+v, want data first", tooLarge.Largest)
	}
	msg := err.Error()
	for _, want := range []string{testDockerignore, "data", "compressed"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q should mention %q", msg, want)
		}
	}

	// A .dockerignore that drops the big folders makes the same context fit.
	writeFiles(t, dir, map[string]string{testDockerignore: "data\nassets\n"})
	if _, err := PackContext(dir, testDockerfile, 300*1024); err != nil {
		t.Errorf("after ignoring the big folders: %v", err)
	}
}

func TestPackContextMissingDockerfile(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{testMainGo: testMainGoBody})
	if _, err := PackContext(dir, testDockerfile, MaxContextBytes); err == nil || !strings.Contains(err.Error(), testDockerfile) {
		t.Errorf("err = %v, want one naming the missing Dockerfile", err)
	}
}
