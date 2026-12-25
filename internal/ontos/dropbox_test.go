package ontos

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/JulianElda/ontos/internal/dropboxfake"
)

// fakeDropbox starts a fake, points the API at it and sets the refresh token.
func fakeDropbox(t *testing.T) *dropboxfake.Server {
	t.Helper()
	f := dropboxfake.New(t)
	saved := DropboxEndpoints
	DropboxEndpoints.Authorize, DropboxEndpoints.API, DropboxEndpoints.Content = f.URL+"/oauth2/authorize", f.URL, f.URL
	t.Cleanup(func() { DropboxEndpoints = saved })
	t.Setenv(RefreshTokenEnv, dropboxfake.RefreshToken)
	return f
}

// dropboxConfig writes a config with [dropbox] whose store is a copy that
// does not exist yet, and returns it loaded.
func dropboxConfig(t *testing.T) *Config {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	body := "store = \"" + filepath.Join(dir, "copy") + "\"\n[dropbox]\napp_key = \"" + dropboxfake.AppKey + "\"\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ONTOS_CONFIG", path)
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// entryFile is a valid entry file with the given id and title.
func entryFile(t *testing.T, id, title string) string {
	t.Helper()
	data, err := json.Marshal(Entry{Schema: Schema, ID: id, Title: title, Category: "gotcha", Subjects: []string{"app"},
		Trigger: "when " + title, Certainty: "confirmed", Body: "body of " + title})
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func subjectFileContent(t *testing.T, name string) string {
	t.Helper()
	data, err := json.Marshal(Subject{Schema: Schema, Name: name})
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func syncOnce(t *testing.T, cfg *Config) SyncResult {
	t.Helper()
	d, err := NewDropbox(cfg.Dropbox)
	if err != nil {
		t.Fatal(err)
	}
	res, err := d.Sync(context.Background(), cfg.Store)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func copyTitles(t *testing.T, dir string) map[string]string {
	t.Helper()
	s := mustLoad(t, dir)
	if len(s.Problems) > 0 {
		t.Fatalf("the copy has problems: %v", s.Problems)
	}
	out := map[string]string{}
	for id, e := range s.Entries {
		out[id] = e.Title
	}
	return out
}

func TestSyncDownloadsThenAppliesChanges(t *testing.T) {
	f := fakeDropbox(t)
	cfg := dropboxConfig(t)
	f.Put("/subjects/app.json", subjectFileContent(t, "app"))
	f.Put("/entries/aaaaaaaa.json", entryFile(t, "aaaaaaaa", "first"))
	f.Put("/entries/bbbbbbbb.json", entryFile(t, "bbbbbbbb", "second"))

	res := syncOnce(t, cfg)
	if !res.Full || res.Files != 3 {
		t.Errorf("first sync = %+v, want a full download of 3 files", res)
	}
	if got := copyTitles(t, cfg.Store); got["aaaaaaaa"] != "first" || got["bbbbbbbb"] != "second" {
		t.Errorf("after the first sync, titles = %v", got)
	}

	f.Put("/entries/aaaaaaaa.json", entryFile(t, "aaaaaaaa", "first, edited"))
	f.Delete("/entries/bbbbbbbb.json")
	f.Put("/entries/cccccccc.json", entryFile(t, "cccccccc", "third"))
	f.Put("/notes.txt", "outside the store")

	res = syncOnce(t, cfg)
	if res.Full || res.Files != 2 || res.Removed != 1 {
		t.Errorf("second sync = %+v, want 2 files changed and 1 removed", res)
	}
	want := map[string]string{"aaaaaaaa": "first, edited", "cccccccc": "third"}
	if got := copyTitles(t, cfg.Store); len(got) != 2 || got["aaaaaaaa"] != want["aaaaaaaa"] || got["cccccccc"] != want["cccccccc"] {
		t.Errorf("after the second sync, titles = %v, want %v", got, want)
	}
	if n := f.Calls("/2/files/download_zip"); n != 2 {
		t.Errorf("download_zip was called %d times, want 2 (once per folder, only on the first sync)", n)
	}
	if _, err := os.Stat(filepath.Join(cfg.Store, "notes.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a file outside entries/ and subjects/ was copied: %v", err)
	}

	if res := syncOnce(t, cfg); res.Full || res.Files != 0 || res.Removed != 0 {
		t.Errorf("a sync with nothing new = %+v, want nothing done", res)
	}
}

func TestSyncFallsBackToFullDownload(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, f *dropboxfake.Server){
		"expired cursor": func(t *testing.T, f *dropboxfake.Server) {
			f.Delete("/entries/aaaaaaaa.json")
			f.Put("/entries/bbbbbbbb.json", entryFile(t, "bbbbbbbb", "fresh"))
			f.Reset = true
		},
		"folder replaced": func(t *testing.T, f *dropboxfake.Server) {
			f.Delete("/entries")
			f.Put("/entries/bbbbbbbb.json", entryFile(t, "bbbbbbbb", "fresh"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := fakeDropbox(t)
			cfg := dropboxConfig(t)
			f.Put("/entries/aaaaaaaa.json", entryFile(t, "aaaaaaaa", "stale"))
			syncOnce(t, cfg)

			change(t, f)
			if res := syncOnce(t, cfg); !res.Full {
				t.Errorf("sync = %+v, want a full download", res)
			}
			got := copyTitles(t, cfg.Store)
			if _, ok := got["aaaaaaaa"]; ok || got["bbbbbbbb"] != "fresh" {
				t.Errorf("titles = %v, want only the fresh entry", got)
			}
			leftovers, _ := filepath.Glob(filepath.Join(cfg.Store, tmpPrefix+"*"))
			if len(leftovers) > 0 {
				t.Errorf("the swap left %v behind", leftovers)
			}
		})
	}
}

func TestSyncSkipsHostileZipPaths(t *testing.T) {
	f := fakeDropbox(t)
	cfg := dropboxConfig(t)
	f.Put("/entries/aaaaaaaa.json", entryFile(t, "aaaaaaaa", "real"))
	f.ZipExtra = map[string]string{
		"entries/../../escaped.json": "x",
		"../escaped.json":            "x",
		"entries/nested/deep.json":   "x",
	}
	syncOnce(t, cfg)

	parent := filepath.Dir(cfg.Store)
	for _, p := range []string{filepath.Join(parent, "escaped.json"), filepath.Join(cfg.Store, "escaped.json"),
		filepath.Join(cfg.Store, "entries", "nested")} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s was written", p)
		}
	}
	if got := copyTitles(t, cfg.Store); got["aaaaaaaa"] != "real" {
		t.Errorf("titles = %v", got)
	}
}

func TestSyncReusesTheAccessToken(t *testing.T) {
	f := fakeDropbox(t)
	cfg := dropboxConfig(t)
	f.Put("/entries/aaaaaaaa.json", entryFile(t, "aaaaaaaa", "one"))
	syncOnce(t, cfg)
	syncOnce(t, cfg)
	if n := f.Calls("/oauth2/token"); n != 1 {
		t.Errorf("the token endpoint was called %d times over two syncs, want 1", n)
	}
	fi, err := os.Stat(filepath.Join(cfg.Store, mirrorStateFile))
	if err != nil {
		t.Fatal(err)
	}
	if mode := fi.Mode().Perm(); mode != 0o600 {
		t.Errorf("the state file, which holds the access token, is %v, want 0600", mode)
	}

	f.RevokeAccessToken()
	syncOnce(t, cfg)
	if n := f.Calls("/oauth2/token"); n != 2 {
		t.Errorf("after a 401 the token endpoint was called %d times in all, want 2", n)
	}
}

func TestSyncNamesTheFixForABadRefreshToken(t *testing.T) {
	fakeDropbox(t)
	cfg := dropboxConfig(t)
	t.Setenv(RefreshTokenEnv, "revoked")
	d, err := NewDropbox(cfg.Dropbox)
	if err != nil {
		t.Fatal(err)
	}
	_, err = d.Sync(context.Background(), cfg.Store)
	if err == nil || !strings.Contains(err.Error(), "ontos dropbox login --app-key "+dropboxfake.AppKey) {
		t.Errorf("err = %v, want the login command named", err)
	}

	t.Setenv(RefreshTokenEnv, "")
	if _, err := NewDropbox(cfg.Dropbox); err == nil || !strings.Contains(err.Error(), RefreshTokenEnv) {
		t.Errorf("with no token, err = %v, want %s named", err, RefreshTokenEnv)
	}
}

func TestSyncRefusesTheDropboxFolderItself(t *testing.T) {
	fakeDropbox(t)
	cfg := dropboxConfig(t)
	root := filepath.Dir(cfg.Store)
	if err := os.Mkdir(filepath.Join(root, ".dropbox.cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	d, err := NewDropbox(cfg.Dropbox)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Sync(context.Background(), cfg.Store); err == nil || !strings.Contains(err.Error(), "remove [dropbox]") {
		t.Errorf("err = %v, want a refusal naming the fix", err)
	}
	if _, err := os.Stat(cfg.Store); !errors.Is(err, os.ErrNotExist) {
		t.Error("the refused sync still created the copy")
	}
}

func TestOpenDropboxCopy(t *testing.T) {
	f := fakeDropbox(t)
	cfg := dropboxConfig(t)
	f.Put("/subjects/app.json", subjectFileContent(t, "app"))
	f.Put("/entries/aaaaaaaa.json", entryFile(t, "aaaaaaaa", "one"))

	s, err := Open(cfg, SyncIfMissing)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Entries["aaaaaaaa"]; !ok {
		t.Fatal("Open with no copy did not download one")
	}
	before := f.Total()
	if _, err := Open(cfg, SyncIfMissing); err != nil {
		t.Fatal(err)
	}
	if f.Total() != before {
		t.Error("Open(SyncIfMissing) went to Dropbox although a copy exists")
	}

	err = s.PutSubject(&Subject{Name: "other"})
	if err == nil || !strings.Contains(err.Error(), "opened for reading") {
		t.Errorf("a write to a store opened to read: err = %v, want it refused", err)
	}
}

func TestOpenFallsBackToTheCopy(t *testing.T) {
	f := fakeDropbox(t)
	cfg := dropboxConfig(t)
	f.Put("/entries/aaaaaaaa.json", entryFile(t, "aaaaaaaa", "one"))
	if _, err := Open(cfg, SyncAlways); err != nil {
		t.Fatal(err)
	}

	f.Down = true
	s, err := Open(cfg, SyncAlways)
	if err != nil {
		t.Fatalf("with a copy on hand, a failed sync is not an error: %v", err)
	}
	if len(s.Notes) != 1 || !strings.Contains(s.Notes[0], "ontos dropbox sync") {
		t.Errorf("Notes = %v, want one line naming the retry", s.Notes)
	}
	if _, ok := s.Entries["aaaaaaaa"]; !ok {
		t.Error("the copy's entries are missing")
	}
}

func TestOpenGivesUp(t *testing.T) {
	f := fakeDropbox(t)
	cfg := dropboxConfig(t)
	f.Put("/entries/aaaaaaaa.json", entryFile(t, "aaaaaaaa", "one"))
	saved := SyncTimeouts
	SyncTimeouts.WithCopy, SyncTimeouts.WithoutCopy = 50*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { SyncTimeouts = saved })

	f.Block = make(chan struct{})
	start := time.Now()
	_, err := Open(cfg, SyncAlways)
	if elapsed := time.Since(start); elapsed < SyncTimeouts.WithoutCopy || elapsed > 2*time.Second {
		t.Errorf("with no copy, Open gave up after %v, want the longer timeout", elapsed)
	}
	if err == nil || !strings.Contains(err.Error(), "no copy of the Dropbox store yet") {
		t.Errorf("err = %v, want it to say there is no copy", err)
	}

	close(f.Block)
	f.Block = nil
	if _, err := Open(cfg, SyncAlways); err != nil {
		t.Fatal(err)
	}
	f.Block = make(chan struct{})
	defer close(f.Block)
	start = time.Now()
	s, err := Open(cfg, SyncAlways)
	if elapsed := time.Since(start); elapsed > SyncTimeouts.WithoutCopy {
		t.Errorf("with a copy, Open waited %v, want the shorter timeout", elapsed)
	}
	if err != nil || len(s.Notes) != 1 {
		t.Errorf("with a copy, err = %v and Notes = %v, want the copy and one note", err, s.Notes)
	}
}

func TestContextWithDropbox(t *testing.T) {
	f := fakeDropbox(t)
	cfg := dropboxConfig(t)
	f.Put("/subjects/repo.json", `{"schema":1,"name":"repo","url":"github.com/org/repo","path":"","uses":[]}`)
	data, _ := json.Marshal(Entry{Schema: Schema, ID: "aaaaaaaa", Title: "Layout", Category: "map", Subjects: []string{"repo"},
		Trigger: "arriving", Certainty: "confirmed", Body: "MAP-FROM-DROPBOX"})
	f.Put("/entries/aaaaaaaa.json", string(data))
	repo := gitRepo(t, "git@github.com:org/repo.git")

	if md := BuildContext(repo).Markdown(); !strings.Contains(md, "MAP-FROM-DROPBOX") {
		t.Errorf("context lacks the entry from Dropbox:\n%s", md)
	}

	f.Down = true
	md := BuildContext(repo).Markdown()
	if !strings.Contains(md, "MAP-FROM-DROPBOX") || !strings.Contains(md, "Dropbox sync failed") {
		t.Errorf("with Dropbox down, context should print the copy and say why:\n%s", md)
	}

	_ = os.RemoveAll(cfg.Store)
	if c := BuildContext(repo); !strings.Contains(c.Missing, "no copy of the Dropbox store yet") {
		t.Errorf("with no copy and Dropbox down, Missing = %q", c.Missing)
	}
}

func TestDropboxConfigNeedsAnAppKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("store = \"/x\"\n[dropbox]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ONTOS_CONFIG", path)
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "app_key") {
		t.Errorf("err = %v, want app_key named", err)
	}
}

func TestPKCE(t *testing.T) {
	verifier, challenge, err := NewPKCE()
	if err != nil {
		t.Fatal(err)
	}
	if len(verifier) != 43 || strings.Trim(verifier, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_") != "" {
		t.Errorf("verifier %q is not 43 base64url characters", verifier)
	}
	sum := sha256.Sum256([]byte(verifier))
	if want := base64.RawURLEncoding.EncodeToString(sum[:]); challenge != want {
		t.Errorf("challenge = %q, want %q", challenge, want)
	}
	u, err := url.Parse(AuthorizeURL("key", challenge))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("token_access_type") != "offline" || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") != challenge || q.Has("redirect_uri") {
		t.Errorf("authorize URL query = %v", q)
	}
}

func TestHeaderJSONIsASCII(t *testing.T) {
	got, err := headerJSON(map[string]string{"path": "/subjects/café 🐘.json"})
	if err != nil {
		t.Fatal(err)
	}
	// Built from bs so the escapes in the expected text stay escapes.
	bs := `\`
	if want := `{"path":"/subjects/caf` + bs + `u00e9 ` + bs + `ud83d` + bs + `udc18.json"}`; got != want {
		t.Errorf("headerJSON = %s, want %s", got, want)
	}
	var back map[string]string
	if err := json.Unmarshal([]byte(got), &back); err != nil || back["path"] != "/subjects/café 🐘.json" {
		t.Errorf("does not decode back: %v %q", err, back["path"])
	}
}

func TestStorePath(t *testing.T) {
	for in, want := range map[string]struct {
		rel  string
		kind pathKind
	}{
		"/entries/abc.json":       {"entries/abc.json", pathStoreFile},
		"/Entries/abc.json":       {"entries/abc.json", pathStoreFile},
		"/subjects/a%2Fb.json":    {"subjects/a%2Fb.json", pathStoreFile},
		"/entries":                {"entries", pathStoreDir},
		"":                        {"", pathStoreDir},
		"/entries/x/y.json":       {"", pathOther},
		"/entries/../etc/passwd":  {"", pathOther},
		"/other/abc.json":         {"", pathOther},
		"/entries/..":             {"", pathStoreDir},
		"/entries/sub\\file.json": {"", pathOther},
	} {
		rel, kind := storePath(in)
		if rel != want.rel || kind != want.kind {
			t.Errorf("storePath(%q) = %q, %v; want %q, %v", in, rel, kind, want.rel, want.kind)
		}
	}
}

func TestResponseErrorShapes(t *testing.T) {
	for body, want := range map[string]string{
		// Both seen from the real API with a made-up token and app key.
		`{"error":{".tag":"invalid_access_token"},"error_summary":"invalid_access_token/"}`: "invalid_access_token/",
		`{"error": "invalid_client: Invalid client_id"}`:                                    "invalid_client: Invalid client_id",
		`{"error": "invalid_grant", "error_description": "refresh token is malformed"}`:     "invalid_grant: refresh token is malformed",
		`upstream connect error`: "upstream connect error",
	} {
		resp := &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(body))}
		var de *DropboxError
		if err := responseError(resp); !errors.As(err, &de) || de.Summary != want {
			t.Errorf("responseError(%s) = %v, want summary %q", body, err, want)
		}
	}
}

func TestSyncWaitsOutRateLimits(t *testing.T) {
	f := fakeDropbox(t)
	cfg := dropboxConfig(t)
	f.Put("/entries/aaaaaaaa.json", entryFile(t, "aaaaaaaa", "one"))
	syncOnce(t, cfg)

	f.Put("/entries/bbbbbbbb.json", entryFile(t, "bbbbbbbb", "two"))
	f.Throttle = maxRetries
	if res := syncOnce(t, cfg); res.Files != 1 {
		t.Errorf("sync = %+v, want the one change after the 429s", res)
	}

	f.Put("/entries/cccccccc.json", entryFile(t, "cccccccc", "three"))
	f.Throttle = maxRetries + 1
	d, err := NewDropbox(cfg.Dropbox)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Sync(context.Background(), cfg.Store); !hasSummary(err, "too_many_requests") {
		t.Errorf("after %d 429s in a row, err = %v, want the 429", maxRetries+1, err)
	}
}

func TestSyncDownloadsManyChangesAsZips(t *testing.T) {
	f := fakeDropbox(t)
	cfg := dropboxConfig(t)
	f.Put("/entries/aaaaaaaa.json", entryFile(t, "aaaaaaaa", "first"))
	syncOnce(t, cfg)

	for i := range maxFileDownloads + 1 {
		id := fmt.Sprintf("m%07d", i)
		f.Put("/entries/"+id+".json", entryFile(t, id, "many"))
	}
	if res := syncOnce(t, cfg); !res.Full {
		t.Errorf("sync of %d changes = %+v, want the zips", maxFileDownloads+1, res)
	}
	if n := f.Calls("/2/files/download"); n != 0 {
		t.Errorf("%d single-file downloads, want none", n)
	}
	if got := copyTitles(t, cfg.Store); len(got) != maxFileDownloads+2 {
		t.Errorf("the copy has %d entries, want %d", len(got), maxFileDownloads+2)
	}
}
