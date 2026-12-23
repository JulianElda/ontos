package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/JulianElda/ontos/internal/ontos"
)

func (a *app) cmdDropbox(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: ontos dropbox login --app-key <key> | ontos dropbox sync")
	}
	switch args[0] {
	case "login":
		return a.cmdDropboxLogin(args[1:])
	case "sync":
		return a.cmdDropboxSync(args[1:])
	default:
		return fmt.Errorf("unknown dropbox command %q (login, sync)", args[0])
	}
}

// loginTimeout covers the one request login makes after the code is pasted.
const loginTimeout = 30 * time.Second

// cmdDropboxLogin prints a refresh token, and only that, to stdout, so it can
// be piped straight into a secret store. Everything meant for the person
// goes to stderr. The person runs it: it needs a browser, and the token
// should not pass through an agent's transcript.
func (a *app) cmdDropboxLogin(args []string) error {
	fs := a.newFlagSet("dropbox login", "ontos dropbox login --app-key <key>")
	appKey := fs.String("app-key", "", "the app key from the Dropbox app's Settings tab (default: [dropbox] app_key in the config)")
	positional, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(positional) > 0 {
		return fmt.Errorf("unexpected argument %q", positional[0])
	}
	if *appKey == "" {
		if cfg, err := ontos.LoadConfig(); err == nil && cfg.Dropbox != nil {
			*appKey = cfg.Dropbox.AppKey
		}
	}
	if *appKey == "" {
		return errors.New("--app-key is required: the app key from the Dropbox app's Settings tab")
	}

	verifier, challenge, err := ontos.NewPKCE()
	if err != nil {
		return err
	}
	a.warnf("1. Open this page, sign in to Dropbox and press Allow:\n\n   %s\n\n2. Paste the code Dropbox shows, then press Enter: ", ontos.AuthorizeURL(*appKey, challenge))
	code, err := bufio.NewReader(a.stdin).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("reading the code: %w", err)
	}
	if code = strings.TrimSpace(code); code == "" {
		return errors.New("no code was pasted")
	}

	ctx, cancel := context.WithTimeout(context.Background(), loginTimeout)
	defer cancel()
	token, err := ontos.ExchangeCode(ctx, *appKey, code, verifier)
	if err != nil {
		return err
	}
	// A terminal gets a newline after the token; a pipe gets the exact bytes,
	// so a secret store does not keep a trailing newline as part of it.
	if isTerminal(a.stdout) {
		a.printf("%s\n", token)
	} else {
		a.printf("%s", token)
	}
	a.warnf("\nThat is the refresh token. Save it as %s wherever ontos reads the store through Dropbox; it lasts until the app's access is removed in Dropbox's settings.\n", ontos.RefreshTokenEnv)
	return nil
}

func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// syncTimeout is longer than context's: someone asked for this sync and is
// waiting on it.
const syncTimeout = time.Minute

func (a *app) cmdDropboxSync(args []string) error {
	fs := a.newFlagSet("dropbox sync", "ontos dropbox sync")
	positional, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(positional) > 0 {
		return fmt.Errorf("unexpected argument %q", positional[0])
	}
	cfg, err := ontos.LoadConfig()
	if err != nil {
		return err
	}
	if cfg.Dropbox == nil {
		return fmt.Errorf("%s has no [dropbox] section, so the store at %s is a folder that is read directly; there is nothing to sync", ontos.ConfigPath(), cfg.Store)
	}
	d, err := ontos.NewDropbox(cfg.Dropbox)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), syncTimeout)
	defer cancel()
	res, err := d.Sync(ctx, cfg.Store)
	if err != nil {
		return err
	}
	switch {
	case res.Full:
		a.printf("downloaded the whole store: %d files\n", res.Files)
	case res.Files == 0 && res.Removed == 0:
		a.printf("up to date\n")
	default:
		a.printf("%d files changed, %d removed\n", res.Files, res.Removed)
	}
	return nil
}
