package ontos

import (
	"bytes"
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/JulianElda/ontos/internal/dropboxfake"
)

// writableCopy is a synced Dropbox copy opened to write, holding the subject
// app and an entry aaaaaaaa.
func writableCopy(t *testing.T) (*Store, *dropboxfake.Server, *Config) {
	t.Helper()
	f := fakeDropbox(t)
	cfg := dropboxConfig(t)
	f.Put("/subjects/app.json", subjectFileContent(t, "app"))
	f.Put("/entries/aaaaaaaa.json", entryFile(t, "aaaaaaaa", "one"))
	return openForWrite(t, cfg), f, cfg
}

func openForWrite(t *testing.T, cfg *Config) *Store {
	t.Helper()
	s, err := Open(cfg, SyncForWrite)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func retitled(s *Store, id, title string) *Entry {
	e := *s.Entries[id]
	e.Title = title
	return &e
}

// sameAsDropbox checks that the copy holds exactly the files Dropbox does.
func sameAsDropbox(t *testing.T, dir string, f *dropboxfake.Server) {
	t.Helper()
	local := map[string]string{}
	for _, sub := range storeDirs {
		files, err := os.ReadDir(filepath.Join(dir, sub))
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range files {
			data, err := os.ReadFile(filepath.Join(dir, sub, file.Name()))
			if err != nil {
				t.Fatal(err)
			}
			local["/"+sub+"/"+file.Name()] = string(data)
		}
	}
	if got, want := slices.Sorted(maps.Keys(local)), f.Paths(); !slices.Equal(got, want) {
		t.Fatalf("the copy holds %v, Dropbox %v", got, want)
	}
	for path, content := range local {
		if want, _ := f.File(path); content != want {
			t.Errorf("%s: the copy has\n%s\nDropbox has\n%s", path, content, want)
		}
	}
}

func TestWritesReachDropboxAndTheCopy(t *testing.T) {
	s, f, cfg := writableCopy(t)
	added := mustEntry(t, s, Entry{Title: "two", Category: "gotcha", Subjects: []string{"app"}, Related: []string{"aaaaaaaa"}})
	sameAsDropbox(t, cfg.Store, f)
	if err := s.PutEntry(retitled(s, "aaaaaaaa", "one, edited")); err != nil {
		t.Fatal(err)
	}
	// The name needs escaping in the file name, and \u escapes in the header.
	mustSubject(t, s, &Subject{Name: "app/café", URL: "github.com/org/app", Path: "café"})
	sameAsDropbox(t, cfg.Store, f)

	rewritten, err := s.DeleteEntry("aaaaaaaa")
	if err != nil || !slices.Equal(rewritten, []string{added.ID}) {
		t.Errorf("DeleteEntry = %v, %v; want the pointer in %s removed", rewritten, err, added.ID)
	}
	sameAsDropbox(t, cfg.Store, f)

	// The next sync sees these writes as changes, and ends in the same place.
	syncOnce(t, cfg)
	sameAsDropbox(t, cfg.Store, f)
}

func TestWriteRefusesAChangeMadeElsewhere(t *testing.T) {
	const path = "/entries/aaaaaaaa.json"
	update := func(s *Store) error { return s.PutEntry(retitled(s, "aaaaaaaa", "mine")) }
	remove := func(s *Store) error { _, err := s.DeleteEntry("aaaaaaaa"); return err }
	addSubject := func(s *Store) error { return s.PutSubject(&Subject{Name: "new"}) }
	for name, tc := range map[string]struct {
		elsewhere func(f *dropboxfake.Server)
		write     func(s *Store) error
	}{
		"update, changed": {func(f *dropboxfake.Server) { f.Put(path, entryFile(t, "aaaaaaaa", "theirs")) }, update},
		"update, deleted": {func(f *dropboxfake.Server) { f.Delete(path) }, update},
		"delete, changed": {func(f *dropboxfake.Server) { f.Put(path, entryFile(t, "aaaaaaaa", "theirs")) }, remove},
		"delete, deleted": {func(f *dropboxfake.Server) { f.Delete(path) }, remove},
		"add, taken":      {func(f *dropboxfake.Server) { f.Put("/subjects/new.json", `{"schema":1,"name":"new"}`) }, addSubject},
	} {
		t.Run(name, func(t *testing.T) {
			s, f, cfg := writableCopy(t)
			tc.elsewhere(f)
			theirs, exists := f.File(path)
			err := tc.write(s)
			if err == nil || !strings.Contains(err.Error(), "ontos dropbox sync") {
				t.Fatalf("err = %v, want a refusal naming the sync", err)
			}
			if got, ok := f.File(path); got != theirs || ok != exists {
				t.Errorf("Dropbox's version was replaced with %q", got)
			}
			if got := copyTitles(t, cfg.Store)["aaaaaaaa"]; got != "one" {
				t.Errorf("the copy's title = %q, want it unchanged", got)
			}
			syncOnce(t, cfg)
			sameAsDropbox(t, cfg.Store, f)
		})
	}
}

// The rev guards the moment between looking a file up and writing it, which
// the content hash cannot.
func TestStaleRevIsRefused(t *testing.T) {
	s, f, _ := writableCopy(t)
	const path = "/entries/aaaaaaaa.json"
	ctx := context.Background()
	d := s.remote.d
	v, err := d.version(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	f.Put(path, "theirs")
	if err := d.upload(ctx, path, v.Rev, []byte("mine")); !hasSummary(err, "path/conflict") {
		t.Errorf("upload with a stale rev: %v, want a conflict", err)
	}
	if err := d.remove(ctx, path, v.Rev); !hasSummary(err, "path_write/conflict") {
		t.Errorf("delete with a stale rev: %v, want a conflict", err)
	}
	f.Delete(path)
	if err := d.upload(ctx, path, v.Rev, []byte("mine")); !hasSummary(err, "path/conflict") {
		t.Errorf("upload over a deleted file: %v, want a conflict", err)
	}
}

func TestWriteWithoutThePermission(t *testing.T) {
	f := fakeDropbox(t)
	cfg := dropboxConfig(t)
	f.Put("/subjects/app.json", subjectFileContent(t, "app"))
	f.Put("/entries/aaaaaaaa.json", entryFile(t, "aaaaaaaa", "one"))
	f.ReadOnlyTokens = 100

	for name, write := range map[string]func(s *Store) error{
		"update": func(s *Store) error { return s.PutEntry(retitled(s, "aaaaaaaa", "mine")) },
		"delete": func(s *Store) error { _, err := s.DeleteEntry("aaaaaaaa"); return err },
	} {
		err := write(openForWrite(t, cfg))
		if err == nil || !strings.Contains(err.Error(), "files.content.write") || !strings.Contains(err.Error(), "ontos dropbox login") {
			t.Errorf("%s: err = %v, want the permission and the login named", name, err)
		}
	}
	if got := copyTitles(t, cfg.Store)["aaaaaaaa"]; got != "one" {
		t.Errorf("the copy's title = %q, want it unchanged", got)
	}
	if _, err := Open(cfg, SyncAlways); err != nil {
		t.Errorf("reading with that token: %v", err)
	}
}

// After a login with the permission added, the access token cached from the
// old refresh token still lacks it.
func TestWriteReplacesACachedTokenWithoutThePermission(t *testing.T) {
	f := fakeDropbox(t)
	cfg := dropboxConfig(t)
	f.Put("/subjects/app.json", subjectFileContent(t, "app"))
	f.ReadOnlyTokens = 1
	syncOnce(t, cfg)

	mustSubject(t, openForWrite(t, cfg), &Subject{Name: "new"})
	sameAsDropbox(t, cfg.Store, f)
	if n := f.Calls("/oauth2/token"); n != 2 {
		t.Errorf("the token endpoint was called %d times, want 2", n)
	}
}

func TestFailedUploadLeavesTheCopyUnchanged(t *testing.T) {
	s, f, cfg := writableCopy(t)
	f.FailUploads = true
	err := s.PutEntry(retitled(s, "aaaaaaaa", "mine"))
	if err == nil || !strings.Contains(err.Error(), "check whether the change arrived") {
		t.Errorf("err = %v, want a warning that it may have arrived", err)
	}
	if s.Entries["aaaaaaaa"].Title != "one" {
		t.Error("the entry in memory was changed")
	}
	sameAsDropbox(t, cfg.Store, f)
}

func TestOpenForWriteNeedsASync(t *testing.T) {
	_, f, cfg := writableCopy(t)
	f.Down = true
	if _, err := Open(cfg, SyncForWrite); err == nil || !strings.Contains(err.Error(), "nothing was written") {
		t.Errorf("err = %v, want the write refused although there is a copy", err)
	}
}

func TestContentHash(t *testing.T) {
	// Computed with coreutils: sha256sum of each 4 MiB block, the raw sums
	// concatenated, then sha256sum of that.
	big := bytes.Repeat([]byte("a"), hashBlock+1)
	for want, data := range map[string][]byte{
		"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855": nil,
		"4f8b42c22dd3729b519ba6f68d2da7cc5b2d606d05daed5ad5128cc03e6c6358": []byte("abc"),
		"5f858b62ccd88447586305aec6fd53c96747cfebf527cbba129a6dfed47d9624": big,
	} {
		if got := contentHash(data); got != want {
			t.Errorf("contentHash of %d bytes = %s, want %s", len(data), got, want)
		}
	}
}
