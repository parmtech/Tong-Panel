//go:build linux

package files

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	archiveFuzzInputLimit    int64 = 8 << 10
	archiveFuzzExpandedLimit int64 = 8 << 10
	archiveFuzzFileLimit     int64 = 512
	archiveFuzzTotalLimit    int64 = 1 << 10
	archiveFuzzEntryLimit          = 8
)

func FuzzExtractGzipTarNew(f *testing.F) {
	seeds := archiveFuzzSeeds(f)
	for _, seed := range seeds {
		f.Add(seed.archive)
	}
	f.Fuzz(func(t *testing.T, archive []byte) {
		fuzzExtractArchive(t, archive, false, seeds)
	})
}

func FuzzExtractGzipTarNewFrom(f *testing.F) {
	seeds := archiveFuzzSeeds(f)
	for _, seed := range seeds {
		f.Add(seed.archive)
	}
	f.Fuzz(func(t *testing.T, archive []byte) {
		fuzzExtractArchive(t, archive, true, seeds)
	})
}

type archiveFuzzSeed struct {
	name             string
	archive          []byte
	wantPublished    bool
	wantFilePath     string
	wantFileContents []byte
}

func archiveFuzzSeeds(tb testing.TB) []archiveFuzzSeed {
	tb.Helper()
	valid := archiveFuzzTar(tb,
		archiveTestEntry{header: tar.Header{Name: "site/", Typeflag: tar.TypeDir}},
		archiveTestEntry{header: tar.Header{Name: "site/index.html", Typeflag: tar.TypeReg}, data: []byte("bounded site")},
	)
	truncated := bytes.Clone(valid[:len(valid)-1])
	traversal := archiveFuzzTar(tb,
		archiveTestEntry{header: tar.Header{Name: "../escape.txt", Typeflag: tar.TypeReg}, data: []byte("escape")},
	)
	symlink := archiveFuzzTar(tb,
		archiveTestEntry{header: tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "outside-sentinel"}},
	)
	duplicate := archiveFuzzTar(tb,
		archiveTestEntry{header: tar.Header{Name: "same.txt", Typeflag: tar.TypeReg}, data: []byte("first")},
		archiveTestEntry{header: tar.Header{Name: "same.txt", Typeflag: tar.TypeReg}, data: []byte("second")},
	)
	oversized := archiveFuzzTar(tb,
		archiveTestEntry{header: tar.Header{Name: "oversized.txt", Typeflag: tar.TypeReg}, data: bytes.Repeat([]byte{'x'}, int(archiveFuzzFileLimit+1))},
	)
	return []archiveFuzzSeed{
		{
			name:             "valid site archive",
			archive:          valid,
			wantPublished:    true,
			wantFilePath:     filepath.Join("site", "index.html"),
			wantFileContents: []byte("bounded site"),
		},
		{name: "truncated gzip trailer", archive: truncated},
		{name: "path traversal", archive: traversal},
		{name: "symbolic link", archive: symlink},
		{name: "duplicate entry", archive: duplicate},
		{name: "oversized file", archive: oversized},
		{name: "non-gzip input", archive: []byte("not a gzip tar")},
	}
}

func archiveFuzzTar(tb testing.TB, entries ...archiveTestEntry) []byte {
	tb.Helper()
	var buffer bytes.Buffer
	gz := gzip.NewWriter(&buffer)
	tarWriter := tar.NewWriter(gz)
	for _, entry := range entries {
		header := entry.header
		if header.Typeflag == tar.TypeReg || header.Typeflag == tar.TypeRegA {
			header.Size = int64(len(entry.data))
		}
		if err := tarWriter.WriteHeader(&header); err != nil {
			tb.Fatalf("write fuzz seed tar header: %v", err)
		}
		if len(entry.data) > 0 {
			if _, err := tarWriter.Write(entry.data); err != nil {
				tb.Fatalf("write fuzz seed tar data: %v", err)
			}
		}
	}
	if err := tarWriter.Close(); err != nil {
		tb.Fatalf("close fuzz seed tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		tb.Fatalf("close fuzz seed gzip stream: %v", err)
	}
	return bytes.Clone(buffer.Bytes())
}

func fuzzExtractArchive(t *testing.T, archive []byte, fromReader bool, seeds []archiveFuzzSeed) {
	t.Helper()
	if int64(len(archive)) > archiveFuzzInputLimit {
		return
	}

	sandbox := t.TempDir()
	rootPath := filepath.Join(sandbox, "root")
	if err := os.Mkdir(rootPath, 0700); err != nil {
		t.Fatal(err)
	}
	outsideSentinel := filepath.Join(sandbox, "outside-sentinel")
	if err := os.WriteFile(outsideSentinel, []byte("outside remains unchanged"), 0600); err != nil {
		t.Fatal(err)
	}

	root, err := OpenRoot(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	limits := ArchiveLimits{
		CompressedBytes: archiveFuzzInputLimit,
		ExpandedBytes:   archiveFuzzExpandedLimit,
		FileBytes:       archiveFuzzFileLimit,
		TotalBytes:      archiveFuzzTotalLimit,
		Entries:         archiveFuzzEntryLimit,
	}
	if fromReader {
		err = root.ExtractGzipTarNewFrom("published", bytes.NewReader(archive), limits)
	} else {
		err = root.ExtractGzipTarNew("published", archive, limits)
	}
	if closeErr := root.Close(); closeErr != nil {
		t.Fatalf("close fuzz root: %v", closeErr)
	}

	targetPath := filepath.Join(rootPath, "published")
	_, targetErr := os.Lstat(targetPath)
	targetExists := targetErr == nil
	if targetErr != nil && !errors.Is(targetErr, os.ErrNotExist) {
		t.Fatalf("inspect fuzz target: %v", targetErr)
	}
	publicationUnknown := errors.Is(err, ErrPublicationOutcomeUnknown)
	durabilityUnconfirmed := errors.Is(err, ErrPublishedDurabilityUnconfirmed)
	if publicationUnknown && durabilityUnconfirmed {
		t.Fatalf("extraction result matched mutually exclusive publication states: %v", err)
	}
	if err == nil && !targetExists {
		t.Fatal("successful extraction did not publish its destination")
	}
	if durabilityUnconfirmed && !targetExists {
		t.Fatal("durability-uncertain result did not retain its published destination")
	}
	if err != nil && !publicationUnknown && !durabilityUnconfirmed && targetExists {
		t.Fatalf("rejected extraction published its destination: %v", err)
	}
	assertArchiveFuzzSeedOutcome(t, rootPath, targetPath, archive, seeds, err, targetExists, publicationUnknown, durabilityUnconfirmed)

	assertArchiveFuzzTreeConfined(t, rootPath)
	if publicationUnknown {
		assertPrivateRetainedArchiveStages(t, rootPath)
		retainedStageExists := assertArchiveFuzzRootEntries(t, rootPath, true, targetExists)
		if !targetExists && !retainedStageExists {
			t.Fatal("publication outcome unknown retained neither the destination nor a validated archive stage")
		}
	} else {
		assertNoStagingDirectories(t, rootPath)
		assertArchiveFuzzRootEntries(t, rootPath, false, targetExists)
	}

	if got, readErr := os.ReadFile(outsideSentinel); readErr != nil || string(got) != "outside remains unchanged" {
		t.Fatalf("outside sentinel changed: %q, %v", got, readErr)
	}
	assertArchiveFuzzNames(t, sandbox, "outside-sentinel", "root")
}

func assertArchiveFuzzSeedOutcome(t *testing.T, rootPath, targetPath string, archive []byte, seeds []archiveFuzzSeed, err error, targetExists, publicationUnknown, durabilityUnconfirmed bool) {
	t.Helper()
	for _, seed := range seeds {
		if !bytes.Equal(archive, seed.archive) {
			continue
		}
		if !seed.wantPublished {
			if err == nil || publicationUnknown || durabilityUnconfirmed || targetExists {
				t.Fatalf("invalid %s seed was not rejected before publication: err=%v targetExists=%t", seed.name, err, targetExists)
			}
			return
		}
		if err != nil && !publicationUnknown && !durabilityUnconfirmed {
			t.Fatalf("valid %s seed was rejected: %v", seed.name, err)
		}
		if !targetExists {
			if !publicationUnknown {
				t.Fatalf("valid %s seed did not publish its destination", seed.name)
			}
			assertRetainedArchiveFuzzSeed(t, rootPath, seed)
			return
		}
		info, statErr := os.Lstat(targetPath)
		if statErr != nil {
			t.Fatalf("inspect valid %s seed destination: %v", seed.name, statErr)
		}
		if !info.IsDir() {
			t.Fatalf("valid %s seed destination is not a directory", seed.name)
		}
		got, readErr := os.ReadFile(filepath.Join(targetPath, seed.wantFilePath))
		if readErr != nil || !bytes.Equal(got, seed.wantFileContents) {
			t.Fatalf("valid %s seed content = %q, %v; want %q", seed.name, got, readErr, seed.wantFileContents)
		}
		return
	}
}

func assertRetainedArchiveFuzzSeed(t *testing.T, rootPath string, seed archiveFuzzSeed) {
	t.Helper()
	entries, err := os.ReadDir(rootPath)
	if err != nil {
		t.Fatalf("inspect retained stage for valid %s seed: %v", seed.name, err)
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), archiveStagePrefix) || !validInternalStageName(entry.Name()) {
			continue
		}
		got, readErr := os.ReadFile(filepath.Join(rootPath, entry.Name(), seed.wantFilePath))
		if readErr == nil && bytes.Equal(got, seed.wantFileContents) {
			return
		}
	}
	t.Fatalf("valid %s seed was not present in the retained archive stage", seed.name)
}

func assertArchiveFuzzTreeConfined(t *testing.T, root string) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(root, path)
		if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(os.PathSeparator)) {
			return errors.New("archive output escaped its temporary root")
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || (!info.IsDir() && !info.Mode().IsRegular()) {
			return errors.New("archive output contains an unsupported filesystem entry")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("inspect extracted tree: %v", err)
	}
}

func assertArchiveFuzzRootEntries(t *testing.T, root string, allowRetainedStage, targetExists bool) bool {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	retainedStageExists := false
	for _, entry := range entries {
		if entry.Name() == "published" && targetExists {
			if !entry.IsDir() {
				t.Fatalf("published destination is not a directory: %q", entry.Name())
			}
			continue
		}
		if allowRetainedStage && validInternalStageName(entry.Name()) {
			if !entry.IsDir() {
				t.Fatalf("retained archive stage is not a directory: %q", entry.Name())
			}
			retainedStageExists = true
			continue
		}
		t.Fatalf("unexpected root entry after extraction: %q", entry.Name())
	}
	if targetExists && len(entries) == 0 {
		t.Fatal("published destination missing from root listing")
	}
	if !targetExists && !allowRetainedStage && len(entries) != 0 {
		t.Fatalf("rejected extraction left root entries: %#v", entries)
	}
	return retainedStageExists
}

func assertArchiveFuzzNames(t *testing.T, directory string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(want) {
		t.Fatalf("temporary parent entries = %#v, want %v", entries, want)
	}
	for index, entry := range entries {
		if entry.Name() != want[index] {
			t.Fatalf("temporary parent entry %d = %q, want %q", index, entry.Name(), want[index])
		}
	}
}
