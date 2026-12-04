// SPDX-License-Identifier: AGPL-3.0-only

package remote

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/moby/patternmatcher"
	"github.com/moby/patternmatcher/ignorefile"
)

// MaxContextBytes is the largest gzipped build context that can be sent. It
// is held in one ConfigMap, whose data Kubernetes caps at 1 MiB, so this
// leaves a little room under that cap for the object's own overhead.
const MaxContextBytes = 1000 * 1024

// ContextTooLargeError reports a build context that doesn't fit in a
// ConfigMap, with the biggest top-level entries to help trim it.
type ContextTooLargeError struct {
	Size    int64
	Limit   int64
	Largest []Entry
}

// Entry is a top-level file or folder of the build context and the number of
// bytes it contributes before compression.
type Entry struct {
	Name string
	Size int64
}

func (e *ContextTooLargeError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "the build context is %s compressed, over the %s a remote build can carry.\n\n",
		humanBytes(e.Size), humanBytes(e.Limit))
	b.WriteString("A remote build sends your context to the builder as a single ConfigMap, which is capped at about 1 MiB.\n")
	if len(e.Largest) > 0 {
		b.WriteString("\nLargest entries (uncompressed):\n")
		for _, en := range e.Largest {
			fmt.Fprintf(&b, "  %-30s %s\n", en.Name, humanBytes(en.Size))
		}
	}
	b.WriteString("\nAdd the ones the Dockerfile doesn't COPY (such as .git, node_modules, build output, or test data) to a .dockerignore file next to the Dockerfile, then run the build again.")
	return b.String()
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

// PackContext returns dir as a gzipped tar of the files a Docker build would
// send, in a stable order and with fixed timestamps so the same files always
// give the same bytes. Files excluded by the build's ignore file are left out,
// except the Dockerfile at dockerfile (a path relative to dir), which a build
// always needs. The ignore file is <dockerfile>.dockerignore when that exists,
// as Docker and BuildKit do, and dir/.dockerignore otherwise; the other one is
// not read. It fails with a *ContextTooLargeError when the result is over limit.
func PackContext(dir, dockerfile string, limit int64) ([]byte, error) {
	root, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	dockerfile = filepath.ToSlash(filepath.Clean(dockerfile))
	patterns, ignoreName, err := readDockerignore(root, dockerfile)
	if err != nil {
		return nil, err
	}
	matcher, err := patternmatcher.New(patterns)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", ignoreName, err)
	}

	var (
		buf     bytes.Buffer
		sizes   = map[string]int64{}
		gz, _   = gzip.NewWriterLevel(&buf, gzip.BestCompression)
		tw      = tar.NewWriter(gz)
		keepDir = func(rel string) bool { return rel == "." }
	)

	// An ignored directory is still walked when a negated pattern could bring
	// something back inside it, which is the same rule Docker applies.
	skipDirs := !matcher.Exclusions()

	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if keepDir(rel) {
			return nil
		}
		isDockerfile := rel == dockerfile || rel == ignoreName
		ignored, err := matcher.MatchesOrParentMatches(rel)
		if err != nil {
			return err
		}
		if ignored && !isDockerfile {
			if d.IsDir() && skipDirs && !strings.HasPrefix(dockerfile, rel+"/") {
				return filepath.SkipDir
			}
			return nil
		}

		info, err := d.Info()
		if err != nil {
			return err
		}
		link := ""
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			if link, err = os.Readlink(path); err != nil {
				return err
			}
		case !info.Mode().IsRegular() && !info.IsDir():
			return nil // sockets, devices and pipes can't be part of a context
		}
		hdr, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		hdr.Name = rel
		if info.IsDir() {
			hdr.Name += "/"
		}
		hdr.ModTime = fixedTime
		hdr.AccessTime, hdr.ChangeTime = fixedTime, fixedTime
		hdr.Uid, hdr.Gid, hdr.Uname, hdr.Gname = 0, 0, "", ""
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			n, err := io.Copy(tw, f)
			f.Close()
			if err != nil {
				return err
			}
			sizes[strings.SplitN(rel, "/", 2)[0]] += n
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("reading the build context: %w", err)
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}

	if int64(buf.Len()) > limit {
		return nil, &ContextTooLargeError{Size: int64(buf.Len()), Limit: limit, Largest: largest(sizes, 5)}
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(dockerfile))); errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("the Dockerfile %q isn't in the build context", dockerfile)
	}
	return buf.Bytes(), nil
}

// readDockerignore returns the patterns that apply to a build of dockerfile
// and the context-relative name of the file they came from. A file named
// <dockerfile>.dockerignore takes precedence over the root .dockerignore, as
// in Docker and BuildKit. With neither, there are no patterns.
func readDockerignore(root, dockerfile string) ([]string, string, error) {
	for _, name := range []string{dockerfile + ".dockerignore", ".dockerignore"} {
		f, err := os.Open(filepath.Join(root, filepath.FromSlash(name)))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, name, err
		}
		patterns, err := ignorefile.ReadAll(f)
		f.Close()
		if err != nil {
			return nil, name, fmt.Errorf("reading %s: %w", name, err)
		}
		return patterns, name, nil
	}
	return nil, ".dockerignore", nil
}

func largest(sizes map[string]int64, n int) []Entry {
	entries := make([]Entry, 0, len(sizes))
	for name, size := range sizes {
		entries = append(entries, Entry{Name: name, Size: size})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Size != entries[j].Size {
			return entries[i].Size > entries[j].Size
		}
		return entries[i].Name < entries[j].Name
	})
	return entries[:min(n, len(entries))]
}

// fixedTime stamps every archive entry, so packing the same files twice gives
// the same bytes.
var fixedTime = time.Unix(0, 0)
