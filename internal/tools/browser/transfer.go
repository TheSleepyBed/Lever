package browser

// Phase 5: download governance + authorized upload.
//
// Downloads: Chromium is pinned to one controlled directory
// (Browser.setDownloadBehavior at process start for the
// default context, and again per isolated browser context —
// the behaviour is per-context in CDP, so a context created
// later does NOT inherit it and headless downloads there are
// cancelled by Chromium after downloadWillBegin). Every
// download is recorded structurally (sanitized filename, URL
// without query, byte counts, state); a download that grows
// past the size cap is cancelled mid-flight and quarantined,
// symlinks planted in the download directory are quarantined
// instead of followed, and files are never opened or executed
// by Lever. The model sees basenames and states only — never
// absolute paths or the raw download guid (a cancel capability).
//
// Uploads: browser_upload is the only way a file reaches a
// page. It always needs human approval (bound to the file's
// path+size+content hash, re-validated at dispatch), the file
// must live inside the configured upload root (workspace) with
// symlinks resolved, sensitive filenames are refused outright,
// and the target must be a live <input type=file>.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"lever/internal/infrastructure/errcode"
)

// DownloadRecord is the structured download outcome.
type DownloadRecord struct {
	ID          string    `json:"download_id"` // truncated guid, not a capability
	Filename    string    `json:"filename"`    // basename only, sanitized
	URL         string    `json:"url,omitempty"`
	State       string    `json:"state"` // in_progress | completed | canceled | quarantined
	Bytes       int64     `json:"bytes"`
	TotalBytes  int64     `json:"total_bytes,omitempty"`
	Executable  bool      `json:"executable,omitempty"` // flagged, never opened
	StartedAt   time.Time `json:"started_at"`
	FinishedAt  time.Time `json:"finished_at,omitempty"`
	Quarantined bool      `json:"quarantined,omitempty"`

	guid string
}

type downloadStore struct {
	mu   sync.Mutex
	byID map[string]*DownloadRecord
}

func newDownloadStore() *downloadStore {
	return &downloadStore{byID: map[string]*DownloadRecord{}}
}

var executableExts = map[string]bool{
	".exe": true, ".msi": true, ".bat": true, ".cmd": true,
	".ps1": true, ".sh": true, ".dll": true, ".scr": true,
	".com": true, ".jar": true, ".apk": true, ".dmg": true,
	".pkg": true, ".deb": true, ".rpm": true, ".appimage": true,
}

// sanitizeDownloadName reduces a server-suggested filename to a
// safe basename: no separators, no traversal, no leading dots,
// no control characters.
func sanitizeDownloadName(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	name = cleanPageText(name, 120)
	name = strings.TrimLeft(name, ". ")
	if name == "" || name == "." || name == ".." {
		return "download"
	}
	return name
}

// applyDownloadBehavior pins downloads for one browser
// context ("" = default/main context) to the controlled
// directory with progress events on. It must be called for
// every Target.createBrowserContext: without it, an isolated
// session's downloads begin (downloadWillBegin fires, the
// server is hit) and are then cancelled by headless Chromium
// with no file landing — indistinguishable from "click did
// nothing" in the download records. The directory is created
// here too, so attach mode (no launchLocked) cannot silently
// fail on a missing path.
func applyDownloadBehavior(ctx context.Context, cdp *cdpClient, dir, browserContextID string) error {
	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return &Error{Code: errcode.BrowserCDPError, Retryable: true,
			Message: "Creating the controlled download directory failed: " + redactDetail(err.Error(), 200)}
	}
	params := map[string]any{
		"behavior": "allow", "downloadPath": dir, "eventsEnabled": true,
	}
	if browserContextID != "" {
		params["browserContextId"] = browserContextID
	}
	if _, err := cdp.call(ctx, "", "Browser.setDownloadBehavior", params); err != nil {
		return &Error{Code: errcode.BrowserCDPError, Retryable: true,
			Message: "Setting the controlled download directory failed (Browser.setDownloadBehavior): " + redactDetail(err.Error(), 200)}
	}
	return nil
}

func (m *Manager) handleDownloadEvent(method string, params json.RawMessage) {
	switch method {
	case "Browser.downloadWillBegin":
		var p struct {
			GUID              string `json:"guid"`
			URL               string `json:"url"`
			SuggestedFilename string `json:"suggestedFilename"`
		}
		if json.Unmarshal(params, &p) != nil || p.GUID == "" {
			return
		}
		name := sanitizeDownloadName(p.SuggestedFilename)
		rec := &DownloadRecord{
			ID:         p.GUID[:min(8, len(p.GUID))],
			Filename:   name,
			URL:        sanitizeHref(p.URL),
			State:      "in_progress",
			Executable: executableExts[strings.ToLower(filepath.Ext(name))],
			StartedAt:  time.Now(),
			guid:       p.GUID,
		}
		m.downloads.mu.Lock()
		m.downloads.byID[p.GUID] = rec
		if len(m.downloads.byID) > 64 {
			// Drop oldest finished records.
			var finished []*DownloadRecord
			for _, r := range m.downloads.byID {
				if r.State != "in_progress" {
					finished = append(finished, r)
				}
			}
			sort.Slice(finished, func(i, j int) bool {
				return finished[i].StartedAt.Before(finished[j].StartedAt)
			})
			for _, r := range finished {
				if len(m.downloads.byID) <= 64 {
					break
				}
				delete(m.downloads.byID, r.guid)
			}
		}
		m.downloads.mu.Unlock()
		m.appendLog(ActionLogEntry{Action: "download_begin", OK: true,
			URL: rec.URL, Detail: "file=" + name})
	case "Browser.downloadProgress":
		var p struct {
			GUID          string `json:"guid"`
			TotalBytes    int64  `json:"totalBytes"`
			ReceivedBytes int64  `json:"receivedBytes"`
			State         string `json:"state"`
		}
		if json.Unmarshal(params, &p) != nil || p.GUID == "" {
			return
		}
		maxBytes := m.cfgSnapshot().MaxDownloadBytes
		m.downloads.mu.Lock()
		rec := m.downloads.byID[p.GUID]
		if rec == nil {
			m.downloads.mu.Unlock()
			return
		}
		rec.Bytes = p.ReceivedBytes
		if p.TotalBytes > 0 {
			rec.TotalBytes = p.TotalBytes
		}
		oversize := maxBytes > 0 && (p.ReceivedBytes > maxBytes ||
			(p.TotalBytes > maxBytes && p.State == "inProgress"))
		switch p.State {
		case "completed":
			rec.State = "completed"
			rec.FinishedAt = time.Now()
		case "canceled":
			if rec.State != "quarantined" {
				rec.State = "canceled"
			}
			rec.FinishedAt = time.Now()
		}
		filename := rec.Filename
		m.downloads.mu.Unlock()

		if oversize && p.State == "inProgress" {
			// Cancel mid-flight instead of quarantining after
			// the fact: the cap is a hard bound, not a report.
			m.downloads.mu.Lock()
			if r := m.downloads.byID[p.GUID]; r != nil {
				r.State = "quarantined"
				r.Quarantined = true
				r.FinishedAt = time.Now()
			}
			m.downloads.mu.Unlock()
			m.appendLog(ActionLogEntry{Action: "download_quarantine", OK: false,
				Code:   errcode.BrowserScreenshotTooLarge,
				Detail: fmt.Sprintf("download %s exceeded %d bytes; cancelled mid-flight", filename, maxBytes)})
			if cdp := m.cdp(); cdp != nil && !cdp.isClosed() {
				go func() {
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					_, _ = cdp.call(ctx, "", "Browser.cancelDownload",
						map[string]any{"guid": p.GUID})
					quarantineDownloadFile(m.downloadDir(), filename)
				}()
			}
			return
		}
		if p.State == "completed" {
			// Verify what actually landed: regular file inside
			// the controlled dir, within cap, not a symlink.
			if q := verifyDownloadedFile(m.downloadDir(), filename, maxBytes); q {
				m.downloads.mu.Lock()
				if r := m.downloads.byID[p.GUID]; r != nil {
					r.State = "quarantined"
					r.Quarantined = true
				}
				m.downloads.mu.Unlock()
				m.appendLog(ActionLogEntry{Action: "download_quarantine", OK: false,
					Detail: "download " + filename + " quarantined on completion check (symlink/oversize)"})
			} else {
				m.appendLog(ActionLogEntry{Action: "download_complete", OK: true,
					Detail: fmt.Sprintf("file=%s bytes=%d", filename, p.ReceivedBytes)})
			}
		}
	}
}

// Downloads returns structured download records, newest first.
func (m *Manager) Downloads() []DownloadRecord {
	if m.downloads == nil {
		return nil
	}
	m.downloads.mu.Lock()
	defer m.downloads.mu.Unlock()
	out := make([]DownloadRecord, 0, len(m.downloads.byID))
	for _, r := range m.downloads.byID {
		cp := *r
		cp.guid = ""
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].StartedAt.After(out[j].StartedAt)
	})
	return out
}

// verifyDownloadedFile quarantines a completed download that is
// a symlink, escapes the download dir, or exceeds the cap.
// Returns true when quarantined. A missing file (Chrome may
// have uniquified the name) is not an error: checkDownloads'
// directory sweep remains the backstop.
func verifyDownloadedFile(dir, filename string, maxBytes int64) bool {
	if dir == "" || filename == "" {
		return false
	}
	path := filepath.Join(dir, filename)
	info, err := os.Lstat(path)
	if err != nil {
		return false
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() ||
		(maxBytes > 0 && info.Size() > maxBytes) {
		quarantineDownloadFile(dir, filename)
		return true
	}
	return false
}

// quarantineDownloadFile moves one file (or symlink itself,
// never its target) into dir/quarantine without following it.
func quarantineDownloadFile(dir, filename string) {
	if dir == "" || filename == "" {
		return
	}
	qdir := filepath.Join(dir, "quarantine")
	if err := os.MkdirAll(qdir, 0o700); err != nil {
		return
	}
	src := filepath.Join(dir, filename)
	dst := filepath.Join(qdir, filename+".quarantine")
	// Never overwrite an earlier quarantined file.
	for i := 1; ; i++ {
		if _, err := os.Lstat(dst); os.IsNotExist(err) {
			break
		}
		dst = filepath.Join(qdir, fmt.Sprintf("%s.%d.quarantine", filename, i))
	}
	_ = os.Rename(src, dst)
}

// ---- upload ----

const maxUploadBytes = 50 << 20

var sensitiveUploadNames = map[string]bool{
	".env": true, "agent-token": true, "config.toml": true,
	"credentials.json": true, "secrets.json": true,
	"id_rsa": true, "id_ed25519": true, ".git-credentials": true,
}

var sensitiveUploadExts = map[string]bool{
	".pem": true, ".key": true, ".p12": true, ".pfx": true,
	".keystore": true, ".kdbx": true,
}

type uploadCandidate struct {
	absPath string // resolved, inside upload root
	relPath string // root-relative, for display/binding
	size    int64
	sha256  string
}

// validateUploadPath resolves a model-supplied path against the
// upload root. Anything outside the root (traversal, absolute
// escape, symlink escape), non-regular, oversize or
// sensitive-named is refused before approval is even requested.
func (m *Manager) validateUploadPath(raw string) (*uploadCandidate, error) {
	root := strings.TrimSpace(m.cfgSnapshot().UploadRoot)
	if root == "" {
		return nil, &Error{Code: errcode.BrowserUploadForbidden,
			Message: "File upload is not enabled (no upload root configured); ask the user to handle the file in Lever"}
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, &Error{Code: errcode.BrowserUploadForbidden,
			Message: "browser_upload needs path (a workspace-relative path)"}
	}
	rootAbs, err := filepath.EvalSymlinks(root)
	if err != nil {
		if rootAbs, err = filepath.Abs(root); err != nil {
			return nil, &Error{Code: errcode.BrowserUploadForbidden,
				Message: "Upload root is unavailable"}
		}
	}
	candidate := raw
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(rootAbs, candidate)
	}
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return nil, &Error{Code: errcode.BrowserUploadForbidden,
			Message: fmt.Sprintf("Upload file %q does not exist or is unreadable (only workspace files can be uploaded)", raw)}
	}
	rel, err := filepath.Rel(rootAbs, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, &Error{Code: errcode.BrowserUploadForbidden,
			Message: fmt.Sprintf("Upload path %q is outside the workspace and was rejected (path traversal/symlink escape is not allowed)", raw)}
	}
	base := strings.ToLower(filepath.Base(resolved))
	if sensitiveUploadNames[base] || sensitiveUploadExts[strings.ToLower(filepath.Ext(base))] ||
		strings.HasPrefix(base, ".env") {
		return nil, &Error{Code: errcode.BrowserUploadForbidden,
			Message: fmt.Sprintf("File %q looks like a credential/key file and must not be uploaded to a web page", rel)}
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() {
		return nil, &Error{Code: errcode.BrowserUploadForbidden,
			Message: fmt.Sprintf("Upload path %q is not a regular file", raw)}
	}
	if info.Size() > maxUploadBytes {
		return nil, &Error{Code: errcode.BrowserUploadForbidden,
			Message: fmt.Sprintf("Upload file %q is %d bytes, over the %d limit", rel, info.Size(), int64(maxUploadBytes))}
	}
	f, err := os.Open(resolved)
	if err != nil {
		return nil, &Error{Code: errcode.BrowserUploadForbidden,
			Message: "Upload file is unreadable"}
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return nil, &Error{Code: errcode.BrowserUploadForbidden,
			Message: "Reading the upload file failed"}
	}
	return &uploadCandidate{
		absPath: resolved, relPath: rel,
		size: info.Size(), sha256: hex.EncodeToString(h.Sum(nil)),
	}, nil
}

// UploadAs sets a workspace file on a live <input type=file>
// (DOM snapshot ref). Always approval-gated: the approval binds
// owner/session/ref/live element/page AND the file's
// path+size+content hash, all re-validated at dispatch, so a
// swapped file or moved page refuses instead of uploading.
func (m *Manager) UploadAs(ctx context.Context, owner Owner, sessionID, snapshotID string, ref int, rawPath string, approved bool) (*Snapshot, error) {
	cand, err := m.validateUploadPath(rawPath)
	if err != nil {
		m.appendLog(ActionLogEntry{Action: "browser_upload", OK: false,
			Code: errCode(err), Detail: redactDetail(err.Error(), 200)})
		return nil, err
	}
	return m.withSession(ctx, owner, sessionID, "browser_upload",
		func(ctx context.Context, cdp *cdpClient, sess *browserSession) (*Snapshot, error) {
			if err := m.enforceCurrentURL(ctx, cdp, sess, "upload"); err != nil {
				return nil, err
			}
			el, err := resolveRef(sess, snapshotID, ref)
			if err != nil {
				return nil, err
			}
			live, point, err := m.liveElement(ctx, cdp, sess, ref)
			if err != nil {
				return nil, err
			}
			_ = point
			if live.Tag != "input" || live.Type != "file" {
				return nil, &Error{Code: errcode.BrowserUploadForbidden,
					Message: fmt.Sprintf("ref %d is not a file-upload control (live: %s type=%s); snapshot again and pick an input[type=file]", ref, live.Tag, live.Type)}
			}
			if err := checkLiveIdentity(el, live); err != nil {
				return nil, err
			}
			// Re-validate the file at dispatch time: content
			// swapped after approval changes the hash and the
			// binding below no longer matches.
			fresh, err := m.validateUploadPath(rawPath)
			if err != nil {
				return nil, err
			}
			pageURL := sess.info().URL
			binding := approvalBinding{
				owner: owner, sessionID: sess.id, tool: "browser_upload",
				argsHash:   hashArgs(fmt.Sprint(ref), fresh.relPath, fmt.Sprint(fresh.size), fresh.sha256),
				snapshotID: snapshotID, ref: ref,
				identity: elementIdentity(live, pageURL),
				reason:   fmt.Sprintf("upload file %s (%d bytes) to this page", fresh.relPath, fresh.size),
				target:   live.Tag + " " + live.Label,
				pageURL:  pageURL,
				replay: func() error {
					_, err := m.UploadAs(context.Background(), owner, sessionID, snapshotID, ref, rawPath, true)
					return err
				},
			}
			_ = cand
			if err := m.approvalGate(binding, approved); err != nil {
				return nil, err
			}
			cdpSessionID, _, _ := sess.cdpIDs()
			// Resolve the live node object, then set files via
			// DOM.setFileInputFiles (no synthetic typing, no
			// file-picker dialog).
			var objID string
			js := fmt.Sprintf(`(() => { const el = window.__paRefs && window.__paRefs[%d];
				return JSON.stringify(el && el.isConnected ? 'ok' : 'gone'); })()`, ref)
			var state string
			if err := cdp.evaluate(ctx, cdpSessionID, js, &state); err != nil {
				return nil, err
			}
			if state != "ok" {
				return nil, &Error{Code: errcode.BrowserElementGone, Retryable: true,
					Message: "upload element is no longer on the page; re-snapshot"}
			}
			raw, err := cdp.call(ctx, cdpSessionID, "Runtime.evaluate", map[string]any{
				"expression":    fmt.Sprintf(`window.__paRefs[%d]`, ref),
				"returnByValue": false,
			})
			if err != nil {
				return nil, err
			}
			var evalRes struct {
				Result struct {
					ObjectID string `json:"objectId"`
				} `json:"result"`
			}
			if json.Unmarshal(raw, &evalRes) != nil || evalRes.Result.ObjectID == "" {
				return nil, &Error{Code: errcode.BrowserElementGone, Retryable: true,
					Message: "upload element could not be resolved; re-snapshot"}
			}
			objID = evalRes.Result.ObjectID
			if _, err := cdp.call(ctx, cdpSessionID, "DOM.setFileInputFiles", map[string]any{
				"files": []string{fresh.absPath}, "objectId": objID,
			}); err != nil {
				m.appendLog(ActionLogEntry{Action: "browser_upload", SessionID: sess.id,
					Ref: ref, OK: false, Code: errCode(err)})
				return nil, err
			}
			m.appendLog(ActionLogEntry{Action: "browser_upload", SessionID: sess.id,
				Ref: ref, OK: true,
				Detail: fmt.Sprintf("uploaded %s (%d bytes, sha256 %s…)", fresh.relPath, fresh.size, fresh.sha256[:12])})
			return m.afterAction(ctx, cdp, sess, "upload")
		})
}
