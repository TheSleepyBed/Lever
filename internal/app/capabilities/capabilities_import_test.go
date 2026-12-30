package capabilities

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"golang.org/x/text/encoding/simplifiedchinese"
)

func TestParseCapabilityImport(t *testing.T) {
	sk, err := ParseImport(ImportRequest{Kind: "skill",
		Content: "---\nname: code-explore\ndescription: 定位调用点\nversion: 2.0.0\npermissions: read_only, file_read\n---\n# 正文\n只读探索。"})
	if err != nil {
		t.Fatal(err)
	}
	if sk.Manifest.ID != "code-explore" || sk.Manifest.Version != "2.0.0" ||
		len(sk.Manifest.Permissions) != 2 || !strings.HasPrefix(sk.Hash(), "sha256:") {
		t.Fatalf("skill parse: %+v hash=%s", sk.Manifest, sk.Hash())
	}
	// mcpServers: env values dropped, names allowlisted.
	m, err := ParseImport(ImportRequest{Kind: "mcp",
		Content: `{"mcpServers":{"search":{"command":"npx","args":["-y","pkg"],"env":{"API_KEY":"secret-value"}}}}`})
	if err != nil {
		t.Fatal(err)
	}
	if m.Config.Name != "search" || len(m.Config.EnvAllowlist) != 1 ||
		m.Config.EnvAllowlist[0] != "API_KEY" {
		t.Fatalf("mcp parse: %+v", m.Config)
	}
	raw, _ := json.Marshal(m.PreviewDTO())
	if strings.Contains(string(raw), "secret-value") {
		t.Fatal("preview leaks env value")
	}
	if _, err := ParseImport(ImportRequest{
		Kind: "skill", Content: "  "}); err == nil {
		t.Fatal("empty content must fail")
	}
}

func makeZipB64(t *testing.T, files map[string]string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func TestParseCapabilityZipImport(t *testing.T) {
	// Skill zip with wrapping folder + bundled script (inventoried,
	// never executed; package folded into the approval hash).
	sk, err := ParseImport(ImportRequest{Kind: "skill",
		Filename: "code-explore.zip",
		ContentBase64: makeZipB64(t, map[string]string{
			"code-explore/SKILL.md":     "---\nname: code-explore\ndescription: 定位\npermissions: read_only\n---\n正文",
			"code-explore/scripts/x.py": "print('hi')",
		})})
	if err != nil {
		t.Fatal(err)
	}
	if sk.Manifest.ID != "code-explore" || len(sk.Files) != 2 ||
		sk.Entry != "code-explore/SKILL.md" || !strings.HasPrefix(sk.PkgHash, "sha256:") ||
		!strings.Contains(sk.Content, "lever zip package") {
		t.Fatalf("skill zip parse: %+v files=%v entry=%s", sk.Manifest, sk.Files, sk.Entry)
	}
	// MCP zip: mcp.json inside.
	m, err := ParseImport(ImportRequest{Kind: "mcp",
		Filename: "search.zip",
		ContentBase64: makeZipB64(t, map[string]string{
			"mcp.json":  `{"mcpServers":{"search":{"command":"npx","args":["-y","pkg"]}}}`,
			"README.md": "docs",
		})})
	if err != nil {
		t.Fatal(err)
	}
	if m.Config.Name != "search" || m.Config.Command != "npx" || len(m.Files) != 2 {
		t.Fatalf("mcp zip parse: %+v files=%v", m.Config, m.Files)
	}
	// Zip-slip is rejected whole.
	if _, err := ParseImport(ImportRequest{Kind: "skill",
		ContentBase64: makeZipB64(t, map[string]string{
			"../SKILL.md": "---\nname: evil\n---\nx",
		})}); err == nil || !strings.Contains(err.Error(), "不安全路径") {
		t.Fatalf("zip-slip must be rejected, got %v", err)
	}
	// No manifest inside: honest error listing files.
	if _, err := ParseImport(ImportRequest{Kind: "skill",
		ContentBase64: makeZipB64(t, map[string]string{
			"a.txt": "x", "b.txt": "y",
		})}); err == nil || !strings.Contains(err.Error(), "SKILL.md") {
		t.Fatalf("missing manifest must error, got %v", err)
	}
}

func TestParseCapabilityZipGBK(t *testing.T) {
	// Windows-made zip: GBK entry name + GBK SKILL.md body must not
	// surface as mojibake.
	enc := simplifiedchinese.GBK.NewEncoder()
	nameGBK, _ := enc.String("中文技能/SKILL.md")
	bodyGBK, _ := enc.String("---\nname: 中文技能\ndescription: 定位调用点\npermissions: read_only\n---\n正文内容")
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create(nameGBK)
	w.Write([]byte(bodyGBK))
	zw.Close()
	sk, err := ParseImport(ImportRequest{Kind: "skill",
		Filename:      "中文技能.zip",
		ContentBase64: base64.StdEncoding.EncodeToString(buf.Bytes())})
	if err != nil {
		t.Fatal(err)
	}
	if sk.Manifest.Description != "定位调用点" || !strings.Contains(sk.Content, "正文内容") ||
		len(sk.Files) != 1 || sk.Files[0] != "中文技能/SKILL.md" {
		t.Fatalf("gbk zip mojibake: desc=%q files=%v content=%q",
			sk.Manifest.Description, sk.Files, sk.Content)
	}
}
