package ontos

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// A Dropbox store is a local copy of the app folder, which holds entries/ and
// subjects/ just as a synced folder does. The first sync downloads each of
// the two folders as one zip; later ones ask only for what changed since the
// cursor the last one ended at. Either way it is a handful of requests, which
// matters because `context` syncs on every session start.

// mirrorStateFile sits in the copy's root, beside entries/ and subjects/,
// where Load never looks. It holds the cursor, when the copy was last brought
// up to date, and the current access token, so a command run minutes later
// does not trade the refresh token again. writeAtomic creates it 0600.
const mirrorStateFile = ".ontos-dropbox.json"

type mirrorState struct {
	Cursor      string    `json:"cursor"`
	SyncedAt    time.Time `json:"synced_at"`
	AccessToken string    `json:"access_token"`
	Expires     time.Time `json:"expires"`
}

func readMirrorState(dir string) mirrorState {
	var st mirrorState
	if data, err := os.ReadFile(filepath.Join(dir, mirrorStateFile)); err == nil {
		// A state file that does not parse means no copy: the next sync is a
		// full download, which replaces whatever is there.
		_ = json.Unmarshal(data, &st)
	}
	return st
}

// MirrorSyncedAt is when the copy in dir was last brought up to date, and
// false if it never was.
func MirrorSyncedAt(dir string) (time.Time, bool) {
	st := readMirrorState(dir)
	return st.SyncedAt, st.Cursor != ""
}

// Limits on what a download may return. The whole store is well under a
// megabyte, so these only stop a broken response from filling the disk.
const (
	maxZipBytes  = 64 << 20
	maxFileBytes = 4 << 20
)

// A sync downloads changed files one by one only while there are few of
// them, a few at a time: 16 at once drew 429s from Dropbox within seconds,
// and past maxFileDownloads the two zips are cheaper anyway.
const (
	maxFileDownloads = 20
	downloadWorkers  = 4
)

// SyncResult says what a sync did, for `ontos dropbox sync` to report.
type SyncResult struct {
	Full    bool // downloaded everything, rather than only the changes
	Files   int  // files written
	Removed int  // files deleted
}

// insideDropboxFolder reports whether dir is in a folder the Dropbox app
// syncs, whose root holds .dropbox.cache. A copy there would be uploaded
// back, folder swaps and access token included.
func insideDropboxFolder(dir string) (string, bool) {
	for d := dir; ; d = filepath.Dir(d) {
		if fi, err := os.Stat(filepath.Join(d, ".dropbox.cache")); err == nil && fi.IsDir() {
			return d, true
		}
		if parent := filepath.Dir(d); parent == d {
			return "", false
		}
	}
}

// Sync brings the copy in dir up to date with the app folder.
func (d *Dropbox) Sync(ctx context.Context, dir string) (res SyncResult, err error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return res, err
	}
	if root, ok := insideDropboxFolder(abs); ok {
		return res, fmt.Errorf("%s is inside the Dropbox folder %s, which the Dropbox app already syncs (fix: remove [dropbox] from %s on this machine, or point `store` outside Dropbox)", abs, root, ConfigPath())
	}
	for _, sub := range storeDirs {
		if err := os.MkdirAll(filepath.Join(abs, sub), 0o755); err != nil {
			return res, err
		}
	}

	st := readMirrorState(abs)
	d.AccessToken, d.Expires = st.AccessToken, st.Expires
	// The token is saved whatever happens next, so a failed sync does not
	// cost the next command a refresh; the cursor only moves on success.
	defer func() {
		st.AccessToken, st.Expires = d.AccessToken, d.Expires
		data, mErr := json.MarshalIndent(st, "", "  ")
		if mErr == nil {
			mErr = writeAtomic(filepath.Join(abs, mirrorStateFile), append(data, '\n'))
		}
		if err == nil && mErr != nil {
			err = fmt.Errorf("saving the sync state: %w", mErr)
		}
	}()

	cursor := st.Cursor
	if cursor != "" {
		cursor, res, err = d.syncChanges(ctx, abs, cursor)
		if errors.Is(err, errNeedFull) {
			cursor = ""
		} else if err != nil {
			return res, err
		}
	}
	if cursor == "" {
		cursor, res, err = d.syncAll(ctx, abs)
		if err != nil {
			return res, err
		}
	}
	st.Cursor, st.SyncedAt = cursor, time.Now().UTC()
	return res, nil
}

// storeDirs are the two folders a store holds; nothing else in the app folder
// is copied.
var storeDirs = []string{"entries", "subjects"}

// errNeedFull means the changes cannot be applied one by one: the cursor has
// expired, or a whole store folder went away.
var errNeedFull = errors.New("the changes need a full download")

// syncAll downloads both folders and swaps them in. The cursor is taken
// first, so a change made during the download shows up in the next sync
// rather than being missed.
func (d *Dropbox) syncAll(ctx context.Context, dir string) (string, SyncResult, error) {
	res := SyncResult{Full: true}
	var latest struct {
		Cursor string `json:"cursor"`
	}
	if err := d.rpc(ctx, "files/list_folder/get_latest_cursor", map[string]any{"path": "", "recursive": true}, &latest); err != nil {
		return "", res, err
	}

	staged := make([]string, len(storeDirs))
	counts := make([]int, len(storeDirs))
	errs := make([]error, len(storeDirs))
	var wg sync.WaitGroup
	for i, sub := range storeDirs {
		wg.Go(func() { staged[i], counts[i], errs[i] = d.stageZip(ctx, dir, sub) })
	}
	wg.Wait()
	defer func() {
		for _, s := range staged {
			if s != "" {
				_ = os.RemoveAll(s)
			}
		}
	}()
	if err := errors.Join(errs...); err != nil {
		return "", res, err
	}

	// Each folder is replaced by two renames, so no file is ever half there:
	// a reader sees the old folder, the new one, or for an instant neither.
	for i, sub := range storeDirs {
		live := filepath.Join(dir, sub)
		old, err := os.MkdirTemp(dir, tmpPrefix+"old-")
		if err != nil {
			return "", res, err
		}
		if err := os.Rename(live, filepath.Join(old, sub)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", res, err
		}
		if err := os.Rename(staged[i], live); err != nil {
			return "", res, err
		}
		staged[i] = old // removed by the deferred cleanup
		res.Files += counts[i]
	}
	return latest.Cursor, res, nil
}

// stageZip downloads one store folder as a zip and unpacks it into a new
// directory beside the live one, returning that directory. A folder that does
// not exist in Dropbox yet stages as empty.
func (d *Dropbox) stageZip(ctx context.Context, dir, sub string) (string, int, error) {
	stage, err := os.MkdirTemp(dir, tmpPrefix+sub+"-")
	if err != nil {
		return "", 0, err
	}
	data, err := d.download(ctx, "files/download_zip", map[string]string{"path": "/" + sub}, maxZipBytes)
	if hasSummary(err, "path/not_found") {
		return stage, 0, nil
	}
	if err != nil {
		return stage, 0, fmt.Errorf("downloading %s/: %w", sub, err)
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return stage, 0, fmt.Errorf("reading the %s/ zip: %w", sub, err)
	}
	n := 0
	for _, f := range zr.File {
		name, ok := zipMember(f.Name, sub)
		if !ok || f.FileInfo().IsDir() {
			continue
		}
		content, err := readZipFile(f)
		if err != nil {
			return stage, n, fmt.Errorf("reading %s from the %s/ zip: %w", f.Name, sub, err)
		}
		if err := writeAtomic(filepath.Join(stage, name), content); err != nil {
			return stage, n, err
		}
		n++
	}
	return stage, n, nil
}

// zipMember maps a zip path to a file name in sub, or reports false for
// anything that is not a file directly inside it: nested folders, which Load
// would skip anyway, and any path that tries to climb out.
func zipMember(name, sub string) (string, bool) {
	parts := strings.Split(strings.TrimPrefix(name, "/"), "/")
	if len(parts) == 2 && strings.EqualFold(parts[0], sub) {
		parts = parts[1:]
	}
	if len(parts) != 1 {
		return "", false
	}
	return safeName(parts[0])
}

// safeName accepts a single path segment that can be written as a file name.
func safeName(name string) (string, bool) {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) || strings.ContainsRune(name, 0) {
		return "", false
	}
	return name, true
}

func readZipFile(f *zip.File) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(io.LimitReader(rc, maxFileBytes+1))
	if err == nil && len(data) > maxFileBytes {
		err = fmt.Errorf("larger than %d bytes", maxFileBytes)
	}
	return data, err
}

// metadata is one item of a list_folder answer: a file, a folder or a
// deletion.
type metadata struct {
	Tag         string `json:".tag"`
	ID          string `json:"id"`
	PathDisplay string `json:"path_display"`
}

// syncChanges applies what changed since cursor: it downloads changed files
// one by one and deletes deleted ones.
func (d *Dropbox) syncChanges(ctx context.Context, dir, cursor string) (string, SyncResult, error) {
	var res SyncResult
	// Later items override earlier ones for the same path, as when a file
	// is deleted and then written again.
	latest := map[string]metadata{}
	var order []string
	for {
		var page struct {
			Entries []metadata `json:"entries"`
			Cursor  string     `json:"cursor"`
			HasMore bool       `json:"has_more"`
		}
		err := d.rpc(ctx, "files/list_folder/continue", map[string]string{"cursor": cursor}, &page)
		if hasSummary(err, "reset") {
			return "", res, errNeedFull
		}
		if err != nil {
			return "", res, err
		}
		for _, m := range page.Entries {
			rel, kind := storePath(m.PathDisplay)
			switch {
			case kind == pathStoreDir && m.Tag == "deleted":
				return "", res, errNeedFull
			case kind != pathStoreFile:
				continue
			}
			if _, seen := latest[rel]; !seen {
				order = append(order, rel)
			}
			latest[rel] = m
		}
		cursor = page.Cursor
		if !page.HasMore {
			break
		}
	}

	var fetch []string
	for _, rel := range order {
		if latest[rel].Tag == "file" {
			fetch = append(fetch, rel)
		}
	}
	// Past a few files, the two zips are fewer requests than the files one
	// by one, and Dropbox rate-limits many downloads in a row.
	if len(fetch) > maxFileDownloads {
		return "", res, errNeedFull
	}
	for _, rel := range order {
		switch latest[rel].Tag {
		case "deleted":
			switch err := os.Remove(filepath.Join(dir, filepath.FromSlash(rel))); {
			case err == nil:
				res.Removed++
			case !errors.Is(err, fs.ErrNotExist):
				return "", res, err
			}
		}
	}

	errs := make([]error, len(fetch))
	next := make(chan int)
	var wg sync.WaitGroup
	for range min(downloadWorkers, len(fetch)) {
		wg.Go(func() {
			for i := range next {
				rel := fetch[i]
				data, err := d.download(ctx, "files/download", map[string]string{"path": latest[rel].ID}, maxFileBytes)
				if err == nil {
					err = writeAtomic(filepath.Join(dir, filepath.FromSlash(rel)), data)
				}
				if err != nil {
					errs[i] = fmt.Errorf("downloading %s: %w", rel, err)
				}
			}
		})
	}
	for i := range fetch {
		next <- i
	}
	close(next)
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return "", res, err
	}
	res.Files = len(fetch)
	return cursor, res, nil
}

type pathKind int

const (
	pathOther     pathKind = iota // outside the store, or nested too deep
	pathStoreDir                  // the app folder's root, entries/ or subjects/
	pathStoreFile                 // a file directly in entries/ or subjects/
)

// storePath maps an app-folder path such as /entries/abc.json to the
// copy's relative path, entries/abc.json, and says what kind of path it is.
// The folder name is taken from storeDirs, so a differently cased folder
// in Dropbox still lands in the folder Load reads.
func storePath(p string) (string, pathKind) {
	p = strings.Trim(path.Clean("/"+p), "/")
	if p == "" {
		return "", pathStoreDir
	}
	parts := strings.Split(p, "/")
	for _, sub := range storeDirs {
		if !strings.EqualFold(parts[0], sub) {
			continue
		}
		switch len(parts) {
		case 1:
			return sub, pathStoreDir
		case 2:
			if name, ok := safeName(parts[1]); ok {
				return sub + "/" + name, pathStoreFile
			}
		}
	}
	return "", pathOther
}

// SyncMode is when Open brings a Dropbox copy up to date.
type SyncMode int

const (
	// SyncAlways is for `context`: each session starts from the latest.
	SyncAlways SyncMode = iota
	// SyncIfMissing is for the other verbs that read: the copy `context`
	// made is used as it is, and only a missing one is downloaded.
	SyncIfMissing
	// SyncForWrite is for verbs that write: the change is made to the latest
	// version, so a failed sync is an error even with a copy on hand.
	SyncForWrite
)

// SyncTimeouts bound how long Open waits for Dropbox. With a copy on hand it
// gives up soon and uses the copy, because `context` holds up the first
// answer of a session. With none there is nothing to fall back on, and a
// first download measured 2.5-4.5 s (Dropbox builds the zip while sending
// it), so it waits longer rather than start a session with no knowledge. A
// write cannot fall back on the copy either, so it waits as long, and Write
// bounds each file it then changes.
var SyncTimeouts = struct{ WithCopy, WithoutCopy, Write time.Duration }{
	WithCopy:    5 * time.Second,
	WithoutCopy: 20 * time.Second,
	Write:       20 * time.Second,
}

// readOnlyReason is what a write is told when the store was opened to read.
const readOnlyReason = "this copy of the Dropbox app folder was opened for reading, so it may be out of date and is not written to"

// Open loads the store the config names. With [dropbox], the store is a local
// copy of the app folder: Open syncs it first (as mode says), and only
// SyncForWrite makes it writable. A failed sync with a copy on hand is a
// Note, and the copy is used; for a write, or with no copy, it is the error.
func Open(cfg *Config, mode SyncMode) (*Store, error) {
	if cfg.Dropbox == nil {
		return Load(cfg.Store)
	}
	syncedAt, haveCopy := MirrorSyncedAt(cfg.Store)
	var note string
	var d *Dropbox
	if mode != SyncIfMissing || !haveCopy {
		var err error
		d, err = NewDropbox(cfg.Dropbox)
		if err == nil {
			timeout := SyncTimeouts.WithoutCopy
			if haveCopy && mode != SyncForWrite {
				timeout = SyncTimeouts.WithCopy
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			_, err = d.Sync(ctx, cfg.Store)
			cancel()
		}
		switch {
		case err != nil && !haveCopy:
			return nil, fmt.Errorf("there is no copy of the Dropbox store yet, and downloading it failed: %w", err)
		case err != nil && mode == SyncForWrite:
			return nil, fmt.Errorf("nothing was written, because a write starts from the latest version and syncing with Dropbox failed: %w (fix: run the command again once `ontos dropbox sync` works)", err)
		case err != nil:
			note = fmt.Sprintf("Dropbox sync failed, so these entries are the copy from %s: %v (fix: `ontos dropbox sync` retries)",
				syncedAt.Local().Format("2006-01-02 15:04"), err)
		}
	}
	s, err := Load(cfg.Store)
	if err != nil {
		return nil, err
	}
	if note != "" {
		s.Notes = append(s.Notes, note)
	}
	if mode == SyncForWrite {
		s.remote = &remote{d: d, dir: cfg.Store}
	} else {
		s.ReadOnly = readOnlyReason
	}
	return s, nil
}

// remote is the app folder a copy in dir came from. It changes one file at a
// time, and only if Dropbox still holds the version the copy does.
type remote struct {
	d   *Dropbox
	dir string
}

// put uploads data as the new content of the store file at local, whose
// current content in the copy is what the change was based on.
func (r *remote) put(local string, data []byte) error {
	return r.change(local, func(ctx context.Context, path string) error {
		old, err := os.ReadFile(local)
		if errors.Is(err, fs.ErrNotExist) {
			return r.d.upload(ctx, path, "", data)
		}
		if err != nil {
			return err
		}
		rev, err := r.rev(ctx, path, old)
		if err != nil {
			return err
		}
		if bytes.Equal(old, data) {
			// Dropbox already holds exactly this, so there is nothing to send.
			return nil
		}
		return r.d.upload(ctx, path, rev, data)
	})
}

// remove deletes the store file at local from Dropbox.
func (r *remote) remove(local string) error {
	return r.change(local, func(ctx context.Context, path string) error {
		old, err := os.ReadFile(local)
		if err != nil {
			return err
		}
		rev, err := r.rev(ctx, path, old)
		if err != nil {
			return err
		}
		return r.d.remove(ctx, path, rev)
	})
}

// errChanged means Dropbox no longer holds the version the copy does.
var errChanged = errors.New("it has changed in Dropbox")

// rev returns the revision of the file at path, provided it still holds want.
// Comparing content hashes spares the copy from recording a rev per file.
func (r *remote) rev(ctx context.Context, path string, want []byte) (string, error) {
	v, err := r.d.version(ctx, path)
	if err != nil {
		return "", err
	}
	if v.ContentHash != contentHash(want) {
		return "", errChanged
	}
	return v.Rev, nil
}

// change runs one change to the store file at local, handing it the file's
// path in the app folder, and turns a refusal into an error naming the fix.
func (r *remote) change(local string, do func(ctx context.Context, path string) error) error {
	rel, err := filepath.Rel(r.dir, local)
	if err != nil {
		return err
	}
	rel = filepath.ToSlash(rel)
	ctx, cancel := context.WithTimeout(context.Background(), SyncTimeouts.Write)
	defer cancel()
	err = do(ctx, "/"+rel)
	var refused *DropboxError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errChanged),
		hasSummary(err, "path/conflict"), hasSummary(err, "path/not_found"),
		hasSummary(err, "path_write/conflict"), hasSummary(err, "path_lookup/not_found"):
		return fmt.Errorf("%s was changed, added or deleted in Dropbox after this copy was synced, so it was not written (fix: `ontos dropbox sync`, read it again, then redo the change)", rel)
	case hasSummary(err, "missing_scope"):
		return fmt.Errorf("the token in %s may read the store but not write it: %w (fix: tick files.content.write on the Dropbox app's Permissions tab and press Submit, then %s)", RefreshTokenEnv, err, loginHint(r.d.AppKey))
	case errors.As(err, &refused) && refused.Status < 500:
		return fmt.Errorf("writing %s to Dropbox: %w", rel, err)
	default:
		// No answer, or a server error: the write may still have been carried out.
		return fmt.Errorf("writing %s to Dropbox: %w (fix: `ontos dropbox sync`, then check whether the change arrived before making it again)", rel, err)
	}
}
