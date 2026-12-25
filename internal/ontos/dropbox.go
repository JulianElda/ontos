package ontos

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// RefreshTokenEnv holds the Dropbox refresh token. It is a secret, so it
// lives in the environment and never in the config or the store.
const RefreshTokenEnv = "ONTOS_DROPBOX_REFRESH_TOKEN"

// DropboxEndpoints are where the Dropbox API lives. Tests point them at a
// fake server; nothing else changes them.
var DropboxEndpoints = struct {
	Authorize string // the browser page that asks the user to allow the app
	API       string // RPC calls and the token endpoint
	Content   string // downloads and uploads
}{
	Authorize: "https://www.dropbox.com/oauth2/authorize",
	API:       "https://api.dropboxapi.com",
	Content:   "https://content.dropboxapi.com",
}

// loginHint names the command that gets a new refresh token.
func loginHint(appKey string) string {
	return fmt.Sprintf("run `ontos dropbox login --app-key %s` on a machine with a browser, and save what it prints as %s", appKey, RefreshTokenEnv)
}

// Dropbox talks to one app folder. Access tokens last a few hours; Dropbox
// trades the refresh token for a new one when the cached one is missing or
// about to expire, and once more if the API turns a cached one down.
type Dropbox struct {
	AppKey       string
	RefreshToken string
	AccessToken  string
	Expires      time.Time
	HTTP         *http.Client
}

// NewDropbox builds a client from the config and the refresh token in the
// environment, or says how to get one.
func NewDropbox(cfg *DropboxConfig) (*Dropbox, error) {
	token := strings.TrimSpace(os.Getenv(RefreshTokenEnv))
	if token == "" {
		return nil, fmt.Errorf("%s is not set (fix: %s)", RefreshTokenEnv, loginHint(cfg.AppKey))
	}
	return &Dropbox{AppKey: cfg.AppKey, RefreshToken: token, HTTP: http.DefaultClient}, nil
}

// DropboxError is a refusal from the API: a status and Dropbox's summary of
// why, such as "path/not_found/.." or "reset/..".
type DropboxError struct {
	Status  int
	Summary string
}

func (e *DropboxError) Error() string {
	return fmt.Sprintf("Dropbox answered %d: %s", e.Status, e.Summary)
}

// hasSummary reports whether err is a Dropbox refusal whose summary starts
// with prefix.
func hasSummary(err error, prefix string) bool {
	var de *DropboxError
	return errors.As(err, &de) && strings.HasPrefix(de.Summary, prefix)
}

// responseError turns a non-2xx response into a DropboxError. Endpoint
// errors carry error_summary, the token endpoint error and
// error_description, and anything else is kept as a short line of text.
func responseError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	// "error" is an object in endpoint errors and a string in token errors,
	// so it is decoded only once it is known to be a string.
	var parsed struct {
		Summary     string          `json:"error_summary"`
		Error       json.RawMessage `json:"error"`
		Description string          `json:"error_description"`
	}
	summary := strings.TrimSpace(string(body))
	if json.Unmarshal(body, &parsed) == nil {
		var oauth string
		switch {
		case parsed.Summary != "":
			summary = parsed.Summary
		case json.Unmarshal(parsed.Error, &oauth) == nil && oauth != "":
			summary = oauth
			if parsed.Description != "" {
				summary += ": " + parsed.Description
			}
		}
	}
	if len(summary) > 200 {
		summary = summary[:200] + "…"
	}
	if summary == "" {
		summary = http.StatusText(resp.StatusCode)
	}
	return &DropboxError{Status: resp.StatusCode, Summary: summary}
}

// tokenResponse is what the token endpoint returns for both grants.
type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
}

func postToken(ctx context.Context, client *http.Client, form url.Values) (*tokenResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, DropboxEndpoints.API+"/oauth2/token", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, responseError(resp)
	}
	var tr tokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&tr); err != nil {
		return nil, fmt.Errorf("reading Dropbox's token response: %w", err)
	}
	if tr.AccessToken == "" {
		return nil, errors.New("the token response from Dropbox has no access_token")
	}
	return &tr, nil
}

// refresh trades the refresh token for a new access token. The app uses
// PKCE, so no app secret goes with it.
func (d *Dropbox) refresh(ctx context.Context) error {
	tr, err := postToken(ctx, d.HTTP, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {d.RefreshToken},
		"client_id":     {d.AppKey},
	})
	if err != nil {
		if hasSummary(err, "invalid_grant") || hasSummary(err, "invalid_client") {
			return fmt.Errorf("the refresh token in %s was refused: %w (fix: %s)", RefreshTokenEnv, err, loginHint(d.AppKey))
		}
		return fmt.Errorf("refreshing the Dropbox access token: %w", err)
	}
	d.AccessToken = tr.AccessToken
	d.Expires = time.Now().Add(time.Duration(tr.ExpiresIn) * time.Second)
	return nil
}

// tokenSlack is how long before its expiry a cached access token is
// replaced rather than risked.
const tokenSlack = time.Minute

// maxRetries is how many times one call waits out a 429 before giving up.
const maxRetries = 3

// retryAfter is how long a 429 asks the caller to wait: the Retry-After
// header in seconds, or a second when it is missing.
func retryAfter(resp *http.Response) time.Duration {
	if secs, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && secs >= 0 {
		return time.Duration(secs) * time.Second
	}
	return time.Second
}

// call sends one authorized request and returns the response if it is a 2xx;
// otherwise it closes it and returns a DropboxError. A 401 for a cached
// token gets one refresh and one retry; a 401 for a fresh one is final. That
// covers a missing permission too: a cached token keeps the permissions of the
// refresh token it came from, which may since have been replaced. A 429, or a
// write Dropbox had no room for, waits as long as Dropbox asks, up to
// maxRetries times, and never past ctx.
func (d *Dropbox) call(ctx context.Context, build func() (*http.Request, error)) (*http.Response, error) {
	fresh, retries := false, 0
	if d.AccessToken == "" || time.Until(d.Expires) < tokenSlack {
		if err := d.refresh(ctx); err != nil {
			return nil, err
		}
		fresh = true
	}
	for {
		req, err := build()
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+d.AccessToken)
		resp, err := d.HTTP.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode/100 == 2 {
			return resp, nil
		}
		err = responseError(resp)
		_ = resp.Body.Close()
		busy := resp.StatusCode == http.StatusTooManyRequests || strings.Contains(err.Error(), "too_many_write_operations")
		if busy && retries < maxRetries {
			retries++
			select {
			case <-time.After(retryAfter(resp)):
				continue
			case <-ctx.Done():
				return nil, fmt.Errorf("%w (gave up waiting to retry: %w)", err, ctx.Err())
			}
		}
		if resp.StatusCode != http.StatusUnauthorized || fresh {
			return nil, err
		}
		if err := d.refresh(ctx); err != nil {
			return nil, err
		}
		fresh = true
	}
}

// rpc calls an RPC endpoint (api host, JSON in and out), such as
// files/list_folder/continue.
func (d *Dropbox) rpc(ctx context.Context, endpoint string, arg, out any) error {
	body, err := json.Marshal(arg)
	if err != nil {
		return err
	}
	resp, err := d.call(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, DropboxEndpoints.API+"/2/"+endpoint, bytes.NewReader(body))
		if err == nil {
			req.Header.Set("Content-Type", "application/json")
		}
		return req, err
	})
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("reading Dropbox's answer to %s: %w", endpoint, err)
	}
	return nil
}

// download calls a content-download endpoint (content host, argument in the
// Dropbox-API-Arg header, file in the body) and returns at most limit bytes
// of the body; a longer body is an error rather than a silently cut file.
func (d *Dropbox) download(ctx context.Context, endpoint string, arg any, limit int64) ([]byte, error) {
	resp, err := d.content(ctx, endpoint, arg, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s returned more than %d bytes, which no store file should reach", endpoint, limit)
	}
	return data, nil
}

// content calls an endpoint on the content host, which takes its argument in
// the Dropbox-API-Arg header. body is the file to upload, or nil to download.
func (d *Dropbox) content(ctx context.Context, endpoint string, arg any, body []byte) (*http.Response, error) {
	header, err := headerJSON(arg)
	if err != nil {
		return nil, err
	}
	return d.call(ctx, func() (*http.Request, error) {
		var r io.Reader
		if body != nil {
			r = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, DropboxEndpoints.Content+"/2/"+endpoint, r)
		if err == nil {
			req.Header.Set("Dropbox-API-Arg", header)
			if body != nil {
				req.Header.Set("Content-Type", "application/octet-stream")
			}
		}
		return req, err
	})
}

// upload writes a file, but never over a version the caller has not seen: rev
// is the revision it replaces, or empty for a file that must not exist yet.
// strict_conflict also refuses when the file has been deleted since, which
// would otherwise bring it back.
func (d *Dropbox) upload(ctx context.Context, path, rev string, data []byte) error {
	mode := map[string]string{".tag": "add"}
	if rev != "" {
		mode = map[string]string{".tag": "update", "update": rev}
	}
	resp, err := d.content(ctx, "files/upload", map[string]any{
		"path":            path,
		"mode":            mode,
		"autorename":      false,
		"strict_conflict": true,
		"content_hash":    contentHash(data),
	}, data)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// remove deletes a file if rev is still its latest revision.
func (d *Dropbox) remove(ctx context.Context, path, rev string) error {
	var out struct{}
	return d.rpc(ctx, "files/delete_v2", map[string]string{"path": path, "parent_rev": rev}, &out)
}

// fileVersion identifies what a file in Dropbox holds right now.
type fileVersion struct {
	Rev         string `json:"rev"`
	ContentHash string `json:"content_hash"`
}

func (d *Dropbox) version(ctx context.Context, path string) (fileVersion, error) {
	var v fileVersion
	err := d.rpc(ctx, "files/get_metadata", map[string]string{"path": path}, &v)
	return v, err
}

// hashBlock is the block size of Dropbox's content hash.
const hashBlock = 4 << 20

// contentHash is Dropbox's content_hash: the SHA-256 of the SHA-256 sums of
// each 4 MiB block, in hex.
func contentHash(data []byte) string {
	var sums []byte
	for block := range slices.Chunk(data, hashBlock) {
		sum := sha256.Sum256(block)
		sums = append(sums, sum[:]...)
	}
	total := sha256.Sum256(sums)
	return hex.EncodeToString(total[:])
}

// headerJSON encodes an argument for the Dropbox-API-Arg header. HTTP
// headers are ASCII, so Dropbox wants every other character as a \u escape,
// which encoding/json does not do on its own.
func headerJSON(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, r := range string(raw) {
		switch {
		case r < utf8.RuneSelf:
			b.WriteRune(r)
		case r > 0xFFFF:
			r1, r2 := utf16Pair(r)
			fmt.Fprintf(&b, `\u%04x\u%04x`, r1, r2)
		default:
			fmt.Fprintf(&b, `\u%04x`, r)
		}
	}
	return b.String(), nil
}

func utf16Pair(r rune) (rune, rune) {
	r -= 0x10000
	return 0xD800 + (r>>10)&0x3FF, 0xDC00 + r&0x3FF
}

// NewPKCE returns a code verifier and its S256 challenge. The verifier is 43
// characters of base64url, the shortest RFC 7636 allows, from 32 random bytes.
func NewPKCE() (verifier, challenge string, err error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", "", err
	}
	verifier = base64.RawURLEncoding.EncodeToString(b[:])
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:]), nil
}

// AuthorizeURL is the page where the user allows the app. With no
// redirect_uri, Dropbox shows the code for the user to paste back, which is
// what a command-line login needs; token_access_type=offline asks for a
// refresh token as well as an access token.
func AuthorizeURL(appKey, challenge string) string {
	q := url.Values{
		"client_id":             {appKey},
		"response_type":         {"code"},
		"token_access_type":     {"offline"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	return DropboxEndpoints.Authorize + "?" + q.Encode()
}

// ExchangeCode trades the code the user pasted for a refresh token.
func ExchangeCode(ctx context.Context, appKey, code, verifier string) (string, error) {
	tr, err := postToken(ctx, http.DefaultClient, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {strings.TrimSpace(code)},
		"code_verifier": {verifier},
		"client_id":     {appKey},
	})
	if err != nil {
		return "", fmt.Errorf("exchanging the code: %w (a code works once and expires within minutes; run the login again for a new one)", err)
	}
	if tr.RefreshToken == "" {
		return "", errors.New("no refresh token came back from Dropbox; check that the authorize URL asked for token_access_type=offline")
	}
	return tr.RefreshToken, nil
}
