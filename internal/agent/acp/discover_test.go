package acp

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeFakeDSH(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	name := "dsh"
	if runtime.GOOS == "windows" {
		name = "dsh.cmd"
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\necho 0.3.0-rc.5\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestResolveExplicitFileDirAndQuoted(t *testing.T) {
	dir := t.TempDir()
	p := writeFakeDSH(t, dir)
	if got := ResolveExplicit(p); got != p {
		t.Fatalf("file: got %q want %q", got, p)
	}
	if got := ResolveExplicit(dir); got != p {
		t.Fatalf("dir: got %q want %q", got, p)
	}
	if got := ResolveExplicit(`"` + p + `"`); got != p {
		t.Fatalf("quoted: got %q want %q", got, p)
	}
	if got := ResolveExplicit(filepath.Join(dir, "nope")); got != "" {
		t.Fatalf("missing: got %q", got)
	}
}

func TestDiscoverFindsNpmGlobalUnderHome(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix layout")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir()) // no dsh on PATH
	want := writeFakeDSH(t, filepath.Join(home, ".npm-global", "bin"))
	if got := DiscoverPath(""); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestDiscoverStaleExplicitFallsThrough(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix layout")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
	want := writeFakeDSH(t, filepath.Join(home, ".volta", "bin"))
	if got := DiscoverPath("/nonexistent/old/dsh"); got != want {
		t.Fatalf("stale explicit hid install: got %q want %q", got, want)
	}
}

func TestWrapArgvWindowsCmd(t *testing.T) {
	got := wrapArgvFor("windows", `C:\Users\x\AppData\Roaming\npm\dsh.cmd`, []string{"--version"})
	want := []string{"cmd.exe", "/c", `C:\Users\x\AppData\Roaming\npm\dsh.cmd`, "--version"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %v want %v", got, want)
	}
	got = wrapArgvFor("windows", `C:\tools\dsh.exe`, nil)
	if len(got) != 1 {
		t.Fatalf("exe must not wrap: %v", got)
	}
	got = wrapArgvFor("linux", "/usr/bin/dsh", []string{"--version"})
	if len(got) != 2 || got[0] != "/usr/bin/dsh" {
		t.Fatalf("linux must not wrap: %v", got)
	}
}
