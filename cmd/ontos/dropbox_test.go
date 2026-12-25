package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/JulianElda/ontos/internal/dropboxfake"
	"github.com/JulianElda/ontos/internal/ontos"
)

// dropboxCLI runs ontos against a fake Dropbox, with a config whose store is
// a copy of the fake's app folder.
func dropboxCLI(t *testing.T) (*cli, *dropboxfake.Server) {
	t.Helper()
	f := dropboxfake.New(t)
	saved := ontos.DropboxEndpoints
	ontos.DropboxEndpoints.Authorize, ontos.DropboxEndpoints.API, ontos.DropboxEndpoints.Content = f.URL+"/oauth2/authorize", f.URL, f.URL
	t.Cleanup(func() { ontos.DropboxEndpoints = saved })
	t.Setenv(ontos.RefreshTokenEnv, dropboxfake.RefreshToken)

	dir := t.TempDir()
	store := filepath.Join(dir, "copy")
	cfg := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfg, []byte("store = \""+store+"\"\n[dropbox]\napp_key = \""+dropboxfake.AppKey+"\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ONTOS_CONFIG", cfg)
	f.Put("/subjects/app.json", `{"schema":1,"name":"app","url":"","path":"","uses":[]}`)
	f.Put("/entries/aaaaaaaa.json", `{"schema":1,"id":"aaaaaaaa","title":"From Dropbox","category":"gotcha","subjects":["app"],`+
		`"trigger":"when testing","tags":[],"certainty":"confirmed","checked":"","sources":[],"related":[],"body":"body"}`)
	return &cli{t: t, store: store}, f
}

func TestDropboxSyncAndRead(t *testing.T) {
	c, f := dropboxCLI(t)
	if out := c.ok("", "dropbox", "sync"); out != "downloaded the whole store: 2 files\n" {
		t.Errorf("first sync printed %q", out)
	}
	if out := c.ok("", "dropbox", "sync"); out != "up to date\n" {
		t.Errorf("second sync printed %q", out)
	}
	if out := c.ok("", "search", "dropbox"); !strings.Contains(out, "From Dropbox") {
		t.Errorf("search did not find the synced entry:\n%s", out)
	}

	before := f.Total()
	c.ok("", "get", "aaaaaaaa")
	if f.Total() != before {
		t.Error("get went to Dropbox although a copy exists")
	}
}

func TestDropboxWrites(t *testing.T) {
	c, f := dropboxCLI(t)
	c.ok("", "dropbox", "sync")

	id := c.add("From the cloud", "--related", "aaaaaaaa")
	path := "/entries/" + id + ".json"
	if got, _ := f.File(path); !strings.Contains(got, "From the cloud") {
		t.Fatalf("after add, Dropbox has %q", got)
	}
	c.ok("", "update", id, "--title", "Renamed")
	if got, _ := f.File(path); !strings.Contains(got, "Renamed") {
		t.Errorf("after update, Dropbox has %q", got)
	}
	c.ok("", "update", id, "--title", "Renamed") // changes nothing, and is not refused

	// A change made elsewhere since the last sync is picked up before the write.
	f.Put("/subjects/late.json", `{"schema":1,"name":"late","url":"","path":"","uses":[]}`)
	c.ok("", "update", id, "--subject", "late")
	c.ok("", "subject", "update", "late", "--uses", "app")
	if got, _ := f.File("/subjects/late.json"); !strings.Contains(got, `"app"`) {
		t.Errorf("after subject update, Dropbox has %q", got)
	}

	if out := c.ok("", "delete", "aaaaaaaa"); !strings.Contains(out, id) {
		t.Errorf("delete does not name the entry that pointed to it: %q", out)
	}
	if got, _ := f.File(path); strings.Contains(got, "aaaaaaaa") {
		t.Errorf("the pointer is still in Dropbox: %q", got)
	}
	if _, ok := f.File("/entries/aaaaaaaa.json"); ok {
		t.Error("the deleted entry is still in Dropbox")
	}

	f.Down = true
	code, _, errOut := c.run("", "delete", id)
	if code != 1 || !strings.Contains(errOut, "nothing was written") {
		t.Errorf("with Dropbox down, delete exited %d with %q", code, errOut)
	}
	c.ok("", "get", id)
}

func TestSearchDownloadsAMissingCopy(t *testing.T) {
	c, _ := dropboxCLI(t)
	if out := c.ok("", "get", "aaaaaaaa"); !strings.Contains(out, "From Dropbox") {
		t.Errorf("get with no copy yet printed:\n%s", out)
	}
}

func TestDropboxSyncWithoutDropboxConfig(t *testing.T) {
	c := newCLI(t)
	code, _, errOut := c.run("", "dropbox", "sync")
	if code != 1 || !strings.Contains(errOut, "no [dropbox] section") {
		t.Errorf("exited %d with %q", code, errOut)
	}
}

func TestDropboxLoginPrintsOnlyTheToken(t *testing.T) {
	_, f := dropboxCLI(t)
	t.Setenv("ONTOS_CONFIG", filepath.Join(t.TempDir(), "missing.toml")) // as on a desktop with no [dropbox]

	code, out, errOut := (&cli{t: t}).run(dropboxfake.Code+"\n", "dropbox", "login", "--app-key", dropboxfake.AppKey)
	if code != 0 {
		t.Fatalf("login exited %d: %s", code, errOut)
	}
	if out != dropboxfake.NewRefreshToken {
		t.Errorf("stdout = %q, want only the token, with no newline into a pipe", out)
	}
	if !strings.Contains(errOut, "/oauth2/authorize?") || !strings.Contains(errOut, ontos.RefreshTokenEnv) {
		t.Errorf("stderr lacks the authorize URL or the variable name:\n%s", errOut)
	}
	if f.Verifier() == "" {
		t.Error("the code exchange sent no code_verifier")
	}

	code, out, errOut = (&cli{t: t}).run("wrong-code\n", "dropbox", "login", "--app-key", dropboxfake.AppKey)
	if code != 1 || out != "" || !strings.Contains(errOut, "run the login again") {
		t.Errorf("a bad code: exit %d, stdout %q, stderr %q", code, out, errOut)
	}
}
