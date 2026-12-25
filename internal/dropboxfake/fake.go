// Package dropboxfake is an in-memory stand-in for the parts of the Dropbox
// API ontos uses: the token endpoint, list_folder cursors, download_zip,
// download, get_metadata, upload and delete_v2. Only tests import it.
package dropboxfake

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const (
	AppKey       = "app-key"
	RefreshToken = "refresh-1"
	// Code is the authorization code a login exchanges; NewRefreshToken is
	// what it gets back.
	Code            = "the-code"
	NewRefreshToken = "refresh-from-login"
)

type change struct {
	Tag  string `json:".tag"`
	ID   string `json:"id,omitempty"`
	Path string `json:"path_display"`
}

// Server is the fake. Its fields may be changed between requests; every
// change to files also goes into the change log that cursors point into.
type Server struct {
	URL string

	mu       sync.Mutex
	files    map[string][]byte // "/entries/abc.json" -> content
	revs     map[string]string // the same paths -> current rev
	lastRev  int
	changes  []change
	token    string
	issued   int
	calls    map[string]int
	verifier string // the code_verifier of the last login

	// Reset makes list_folder/continue refuse every cursor, as Dropbox does
	// when one has expired.
	Reset bool
	// Down makes every request fail with a 503.
	Down bool
	// Block, when set, holds every request until it is closed or the client
	// gives up.
	Block chan struct{}
	// ZipExtra adds raw members to every zip, to try hostile paths.
	ZipExtra map[string]string
	// PageSize is how many changes one list_folder/continue page holds.
	PageSize int
	// Throttle answers the next that many API calls with a 429 asking for
	// no wait at all.
	Throttle int
	// ReadOnlyTokens is how many of the first access tokens issued lack
	// files.content.write, so upload and delete refuse them.
	ReadOnlyTokens int
	// FailUploads makes every upload fail with a 500.
	FailUploads bool
}

// New starts a fake and stops it when the test ends.
func New(t *testing.T) *Server {
	t.Helper()
	s := &Server{files: map[string][]byte{}, revs: map[string]string{}, calls: map[string]int{}, PageSize: 2}
	srv := httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(srv.Close)
	s.URL = srv.URL
	return s
}

// Put writes a file and logs the change.
func (s *Server) Put(path, content string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.put(path, []byte(content))
}

func (s *Server) put(path string, content []byte) {
	s.lastRev++
	s.files[path], s.revs[path] = content, "rev-"+strconv.Itoa(s.lastRev)
	s.changes = append(s.changes, change{Tag: "file", ID: "id:" + path, Path: path})
}

// File is what a file holds, and false if there is none.
func (s *Server) File(path string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	content, ok := s.files[path]
	return string(content), ok
}

// Paths lists every file, sorted.
func (s *Server) Paths() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.files))
}

// Delete removes a file, or a folder and everything in it, and logs it.
func (s *Server) Delete(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.delete(path)
}

func (s *Server) delete(path string) {
	for p := range s.files {
		if p == path || strings.HasPrefix(p, path+"/") {
			delete(s.files, p)
			delete(s.revs, p)
		}
	}
	s.changes = append(s.changes, change{Tag: "deleted", Path: path})
}

// Calls is how many requests reached an endpoint, such as
// "/2/files/download_zip" or "/oauth2/token".
func (s *Server) Calls(endpoint string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[endpoint]
}

// Total is how many requests reached the fake at all.
func (s *Server) Total() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.calls {
		n += c
	}
	return n
}

// RevokeAccessToken makes the current access token invalid, as if it had
// expired early.
func (s *Server) RevokeAccessToken() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.token = "revoked"
}

// Verifier is the code_verifier the last login sent.
func (s *Server) Verifier() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.verifier
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	block := s.Block
	s.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-r.Context().Done():
			return
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls[r.URL.Path]++
	if s.Down {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	if r.URL.Path == "/oauth2/token" {
		s.serveToken(w, r)
		return
	}
	if s.Throttle > 0 {
		s.Throttle--
		w.Header().Set("Retry-After", "0")
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error_summary": "too_many_requests/.."})
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+s.token || s.token == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error_summary": "expired_access_token/"})
		return
	}
	switch r.URL.Path {
	case "/2/files/list_folder/get_latest_cursor":
		writeJSON(w, http.StatusOK, map[string]any{"cursor": cursorAt(len(s.changes))})
	case "/2/files/list_folder/continue":
		s.serveContinue(w, r)
	case "/2/files/download_zip":
		s.serveZip(w, r)
	case "/2/files/download":
		s.serveDownload(w, r)
	case "/2/files/get_metadata":
		s.serveMetadata(w, r)
	case "/2/files/upload":
		s.serveUpload(w, r)
	case "/2/files/delete_v2":
		s.serveDelete(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) serveToken(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil || r.PostForm.Get("client_id") != AppKey {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_client"})
		return
	}
	switch r.PostForm.Get("grant_type") {
	case "refresh_token":
		if r.PostForm.Get("refresh_token") != RefreshToken {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant", "error_description": "refresh token is invalid or revoked"})
			return
		}
	case "authorization_code":
		if r.PostForm.Get("code") != Code || r.PostForm.Get("code_verifier") == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant", "error_description": "code doesn't exist or has expired"})
			return
		}
		s.verifier = r.PostForm.Get("code_verifier")
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unsupported_grant_type"})
		return
	}
	s.issued++
	s.token = "tok-" + strconv.Itoa(s.issued)
	resp := map[string]any{"access_token": s.token, "expires_in": 14400, "token_type": "bearer"}
	if r.PostForm.Get("grant_type") == "authorization_code" {
		resp["refresh_token"] = NewRefreshToken
	}
	writeJSON(w, http.StatusOK, resp)
}

func cursorAt(n int) string { return "c" + strconv.Itoa(n) }

func (s *Server) serveContinue(w http.ResponseWriter, r *http.Request) {
	var arg struct {
		Cursor string `json:"cursor"`
	}
	n, err := 0, json.NewDecoder(r.Body).Decode(&arg)
	if err == nil {
		n, err = strconv.Atoi(strings.TrimPrefix(arg.Cursor, "c"))
	}
	if err != nil || n > len(s.changes) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error_summary": "bad cursor"})
		return
	}
	if s.Reset {
		writeJSON(w, http.StatusConflict, map[string]any{"error_summary": "reset/...", "error": map[string]any{".tag": "reset"}})
		return
	}
	end := min(n+s.PageSize, len(s.changes))
	writeJSON(w, http.StatusOK, map[string]any{
		"entries":  s.changes[n:end],
		"cursor":   cursorAt(end),
		"has_more": end < len(s.changes),
	})
}

func (s *Server) arg(r *http.Request) string {
	var arg struct {
		Path string `json:"path"`
	}
	_ = json.Unmarshal([]byte(r.Header.Get("Dropbox-API-Arg")), &arg)
	return arg.Path
}

func (s *Server) serveZip(w http.ResponseWriter, r *http.Request) {
	folder := s.arg(r)
	var paths []string
	for p := range s.files {
		if strings.HasPrefix(p, folder+"/") {
			paths = append(paths, p)
		}
	}
	if len(paths) == 0 {
		writeJSON(w, http.StatusConflict, map[string]any{"error_summary": "path/not_found/.."})
		return
	}
	slices.Sort(paths)
	w.Header().Set("Content-Type", "application/zip")
	zw := zip.NewWriter(w)
	_, _ = zw.Create(strings.TrimPrefix(folder, "/") + "/")
	for _, p := range paths {
		f, _ := zw.Create(strings.TrimPrefix(p, "/"))
		_, _ = f.Write(s.files[p])
	}
	for name, content := range s.ZipExtra {
		f, _ := zw.Create(name)
		_, _ = fmt.Fprint(f, content)
	}
	_ = zw.Close()
}

func (s *Server) serveDownload(w http.ResponseWriter, r *http.Request) {
	content, ok := s.files[strings.TrimPrefix(s.arg(r), "id:")]
	if !ok {
		writeJSON(w, http.StatusConflict, map[string]any{"error_summary": "path/not_found/.."})
		return
	}
	_, _ = w.Write(content)
}

func (s *Server) serveMetadata(w http.ResponseWriter, r *http.Request) {
	var arg struct {
		Path string `json:"path"`
	}
	_ = json.NewDecoder(r.Body).Decode(&arg)
	content, ok := s.files[arg.Path]
	if !ok {
		writeJSON(w, http.StatusConflict, map[string]any{"error_summary": "path/not_found/.."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{".tag": "file", "rev": s.revs[arg.Path], "content_hash": contentHash(content)})
}

// mayWrite answers for a token without files.content.write, as Dropbox does.
func (s *Server) mayWrite(w http.ResponseWriter) bool {
	if s.issued > s.ReadOnlyTokens {
		return true
	}
	writeJSON(w, http.StatusUnauthorized, map[string]any{"error_summary": "missing_scope/..",
		"error": map[string]any{".tag": "missing_scope", "required_scope": "files.content.write"}})
	return false
}

// serveUpload takes only what ontos sends: mode add or update, no autorename,
// and strict_conflict. Anything else is a 400, so a test cannot pass on an
// argument that would overwrite or duplicate a file in the real API.
func (s *Server) serveUpload(w http.ResponseWriter, r *http.Request) {
	if !s.mayWrite(w) {
		return
	}
	if s.FailUploads {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	var arg struct {
		Path string `json:"path"`
		Mode struct {
			Tag    string `json:".tag"`
			Update string `json:"update"`
		} `json:"mode"`
		Autorename     bool   `json:"autorename"`
		StrictConflict bool   `json:"strict_conflict"`
		ContentHash    string `json:"content_hash"`
	}
	body, err := io.ReadAll(r.Body)
	if err == nil {
		err = json.Unmarshal([]byte(r.Header.Get("Dropbox-API-Arg")), &arg)
	}
	if err != nil || arg.Autorename || !arg.StrictConflict || r.Header.Get("Content-Type") != "application/octet-stream" {
		http.Error(w, "bad upload arguments", http.StatusBadRequest)
		return
	}
	if arg.ContentHash != contentHash(body) {
		writeJSON(w, http.StatusConflict, map[string]any{"error_summary": "content_hash_mismatch/.."})
		return
	}
	rev, exists := s.revs[arg.Path]
	switch arg.Mode.Tag {
	case "add":
		if exists {
			writeJSON(w, http.StatusConflict, map[string]any{"error_summary": "path/conflict/file/.."})
			return
		}
	case "update":
		if rev != arg.Mode.Update {
			writeJSON(w, http.StatusConflict, map[string]any{"error_summary": "path/conflict/file/.."})
			return
		}
	default:
		http.Error(w, "unexpected mode "+arg.Mode.Tag, http.StatusBadRequest)
		return
	}
	s.put(arg.Path, body)
	writeJSON(w, http.StatusOK, map[string]any{"rev": s.revs[arg.Path], "content_hash": arg.ContentHash})
}

func (s *Server) serveDelete(w http.ResponseWriter, r *http.Request) {
	if !s.mayWrite(w) {
		return
	}
	var arg struct {
		Path      string `json:"path"`
		ParentRev string `json:"parent_rev"`
	}
	if err := json.NewDecoder(r.Body).Decode(&arg); err != nil || arg.ParentRev == "" {
		http.Error(w, "bad delete arguments", http.StatusBadRequest)
		return
	}
	switch rev, ok := s.revs[arg.Path]; {
	case !ok:
		writeJSON(w, http.StatusConflict, map[string]any{"error_summary": "path_lookup/not_found/.."})
	case rev != arg.ParentRev:
		writeJSON(w, http.StatusConflict, map[string]any{"error_summary": "path_write/conflict/file/.."})
	default:
		s.delete(arg.Path)
		writeJSON(w, http.StatusOK, map[string]any{"metadata": map[string]any{".tag": "file", "rev": rev}})
	}
}

// contentHash is Dropbox's content_hash for a file of one block (4 MiB) at
// most, written apart from the code under test.
func contentHash(data []byte) string {
	if len(data) == 0 {
		sum := sha256.Sum256(nil)
		return hex.EncodeToString(sum[:])
	}
	block := sha256.Sum256(data)
	sum := sha256.Sum256(block[:])
	return hex.EncodeToString(sum[:])
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
