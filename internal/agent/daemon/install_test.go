package daemon

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"lever/internal/infrastructure/config"
)

// fakeDSHTarball builds a minimal npm tarball whose bin prints
// the pinned version, like the real package's --version.
func fakeDSHTarball(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	files := map[string]string{
		"package/package.json": `{"name":"@deepseek-ai/dsh","version":"` + config.PinnedDSHVersion +
			`","bin":{"dsh":"bin.js"}}`,
		"package/bin.js": "#!/usr/bin/env node\nconsole.log('" + config.PinnedDSHVersion + "')\n",
	}
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestInstallDSHVerifiedDownload(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake bin is a unix script")
	}
	if _, _, npm := DetectNode(); npm == "" {
		t.Skip("npm not available")
	}
	tarball := fakeDSHTarball(t)
	sum := sha512.Sum512(tarball)
	integrity := "sha512-" + base64.StdEncoding.EncodeToString(sum[:])

	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/@deepseek-ai%2fdsh/"+config.PinnedDSHVersion, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"version": config.PinnedDSHVersion,
			"dist":    map[string]any{"tarball": srv.URL + "/dsh.tgz", "integrity": integrity},
		})
	})
	mux.HandleFunc("/dsh.tgz", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(tarball)
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()

	dir := t.TempDir()
	cfg := config.Default()
	core, err := OpenCore(cfg, filepath.Join(dir, "data"), filepath.Join(dir, "ws"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close()
	path, err := core.InstallDSH(context.Background(), srv.URL)
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("installed bin missing: %v", err)
	}
	want := filepath.Join(dir, "data", "tools", "dsh", "node_modules", ".bin", "dsh")
	if path != want {
		t.Fatalf("path = %s, want %s", path, want)
	}
	if core.InstallStatus()["done"] != true {
		t.Fatalf("install status %+v", core.InstallStatus())
	}
}

func TestInstallDSHRejectsTamperedHash(t *testing.T) {
	tarball := fakeDSHTarball(t)
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/@deepseek-ai%2fdsh/"+config.PinnedDSHVersion, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"version": config.PinnedDSHVersion,
			"dist": map[string]any{"tarball": srv.URL + "/dsh.tgz",
				"integrity": "sha512-" + base64.StdEncoding.EncodeToString(make([]byte, 64))},
		})
	})
	mux.HandleFunc("/dsh.tgz", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(tarball) })
	srv = httptest.NewServer(mux)
	defer srv.Close()

	dir := t.TempDir()
	core, err := OpenCore(config.Default(), filepath.Join(dir, "data"), filepath.Join(dir, "ws"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close()
	if _, err := core.InstallDSH(context.Background(), srv.URL); err == nil {
		t.Fatal("tampered hash must be rejected")
	}
	if _, err := os.Stat(filepath.Join(dir, "data", "tools", "dsh", "node_modules")); !os.IsNotExist(err) {
		t.Fatal("nothing may be installed after hash failure")
	}
}
