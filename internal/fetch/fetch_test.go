package fetch

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const articleHTML = `<!doctype html><html><head><title>站点名 - 文章标题很长很长</title>
<meta property="og:title" content="真正的文章标题"></head><body>
<header><nav><a href="/">首页</a><a href="/list">列表</a></nav></header>
<div class="sidebar"><p>侧边栏推荐内容不应该出现在正文里，这是干扰项。</p>
<a href="/ad">广告链接</a></div>
<article class="article-content">
<h1>真正的文章标题</h1>
<p>第一段正文，内容足够长，包含逗号，和句号。这是用来测试正文提取质量的段落，长度远远超过二十个字，还要再补充一些背景说明，让候选容器评分明显高于侧边栏与页脚等干扰区块。</p>
<p>第二段正文继续展开论述，同样有足够长度，继续补充细节与例子，确保正文总长度超过回退阈值，避免整页文本回退把侧边栏带进来。参见<a href="/ref">参考资料</a>与
<a href="https://other.example.com/x?utm=1">外部链接</a>。</p>
<ul><li>要点一</li><li>要点二</li></ul>
<script>alert("xss")</script>
</article>
<footer><p>版权所有 页脚内容不该出现</p></footer>
</body></html>`

func testClient(t *testing.T, srv *httptest.Server) *Client {
	t.Helper()
	host := strings.TrimPrefix(srv.URL, "http://")
	return New(Config{AllowPrivateHosts: []string{host}})
}

func TestExtractArticle(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, articleHTML)
	}))
	defer srv.Close()
	doc, err := testClient(t, srv).Fetch(context.Background(), srv.URL+"/post/1")
	if err != nil {
		t.Fatal(err)
	}
	if doc.Title != "真正的文章标题" {
		t.Errorf("title = %q", doc.Title)
	}
	if !strings.Contains(doc.Text, "第一段正文") || !strings.Contains(doc.Text, "要点一") {
		t.Errorf("body missing content:\n%s", doc.Text)
	}
	for _, bad := range []string{"侧边栏推荐", "版权所有", "alert"} {
		if strings.Contains(doc.Text, bad) {
			t.Errorf("boilerplate %q leaked into text:\n%s", bad, doc.Text)
		}
	}
	if !doc.Untrusted {
		t.Error("document must be labelled untrusted")
	}
	foundRef := false
	for _, l := range doc.Links {
		if strings.HasSuffix(l.URL, "/ref") {
			foundRef = true
		}
	}
	if !foundRef {
		t.Errorf("relative link not resolved: %+v", doc.Links)
	}
	env := doc.Envelope()
	if env.Status != "ok" || env.Data["untrusted"] != true {
		t.Fatalf("envelope wrong: %+v", env)
	}
}

func TestSSRFBlocked(t *testing.T) {
	c := New(Config{})
	for _, raw := range []string{
		"file:///etc/passwd",
		"http://127.0.0.1:8787/api",
		"http://10.0.0.5/",
		"http://192.168.1.1/admin",
		"http://169.254.169.254/latest/meta-data/",
		"http://[::1]/",
		"http://localhost:8787/",
		"http://foo.local/",
		"https://user:pass@example.com/",
		"gopher://example.com/",
		"http://100.64.0.1/",
	} {
		_, err := c.Fetch(context.Background(), raw)
		var fe *Error
		if !errors.As(err, &fe) || !strings.HasPrefix(fe.Code, "fetch_blocked") {
			t.Errorf("%s: want fetch_blocked_*, got %v", raw, err)
		}
	}
}

func TestSSRFRedirectToPrivateBlocked(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:9/secret", http.StatusFound)
	}))
	defer srv.Close()
	_, err := testClient(t, srv).Fetch(context.Background(), srv.URL+"/")
	var fe *Error
	if !errors.As(err, &fe) || fe.Code != "fetch_blocked_private" {
		t.Fatalf("redirect to loopback must be blocked, got %v", err)
	}
}

func TestCaptchaNeedsHuman(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<html><body><div class="g-recaptcha"></div><p>Please verify you are human</p></body></html>`)
	}))
	defer srv.Close()
	_, err := testClient(t, srv).Fetch(context.Background(), srv.URL+"/")
	var fe *Error
	if !errors.As(err, &fe) || !fe.NeedsHuman || fe.Code != "fetch_blocked_captcha" {
		t.Fatalf("want captcha needs_human, got %v", err)
	}
	if env := ErrorEnvelope(err); env.Status != "needs_approval" {
		t.Fatalf("needs_human must pause workflow, got %s", env.Status)
	}
}

func TestLoginWallAndRisk(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><body><h1>登录</h1><form><input type="password"></form></body></html>`)
	})
	mux.HandleFunc("/risk", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `<html><body>访问过于频繁，请稍后再试</body></html>`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := testClient(t, srv)
	_, err := c.Fetch(context.Background(), srv.URL+"/login?next=/x")
	var fe *Error
	if !errors.As(err, &fe) || fe.Code != "fetch_blocked_login" || !fe.NeedsHuman {
		t.Fatalf("login wall: got %v", err)
	}
	_, err = c.Fetch(context.Background(), srv.URL+"/risk")
	if !errors.As(err, &fe) || fe.Code != "fetch_blocked_risk" || !fe.NeedsHuman {
		t.Fatalf("risk wall: got %v", err)
	}
}

func TestArticleMentioningCaptchaNotBlocked(t *testing.T) {
	// A long article *about* captchas must not be treated as a wall:
	// soft keywords only count with blocking status / challenge URL.
	long := strings.Repeat("本文讨论验证码与登录风控的历史演进，内容很长。", 200)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `<html><head><title>验证码史</title></head><body><article><p>%s</p></article></body></html>`, long)
	}))
	defer srv.Close()
	doc, err := testClient(t, srv).Fetch(context.Background(), srv.URL+"/post")
	if err != nil {
		t.Fatalf("article about captcha blocked: %v", err)
	}
	if !strings.Contains(doc.Text, "验证码") {
		t.Fatal("text missing")
	}
}

func TestGBKDecodeAndTruncation(t *testing.T) {
	// "中文正文测试" in GBK bytes.
	gbk := []byte{0xD6, 0xD0, 0xCE, 0xC4, 0xD5, 0xFD, 0xCE, 0xC4, 0xB2, 0xE2, 0xCA, 0xD4}
	page := append([]byte(`<html><head><meta charset="gbk"><title>`), gbk...)
	page = append(page, []byte(`</title></head><body><article><p>`)...)
	for i := 0; i < 50; i++ {
		page = append(page, gbk...)
		page = append(page, []byte("。")...)
	}
	page = append(page, []byte(`</p></article></body></html>`)...)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=gbk")
		w.Write(page)
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	c := New(Config{AllowPrivateHosts: []string{host}, MaxTextRunes: 100})
	doc, err := c.Fetch(context.Background(), srv.URL+"/")
	if err != nil {
		t.Fatal(err)
	}
	if doc.Title != "中文正文测试" {
		t.Errorf("GBK title = %q", doc.Title)
	}
	if !strings.Contains(doc.Text, "中文正文测试") || !doc.Truncated {
		t.Errorf("GBK text/truncation wrong: truncated=%v text=%.80q", doc.Truncated, doc.Text)
	}
}

func TestPlainTextAndUnsupported(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/txt", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "line1\n\n\n\nline2\n")
	})
	mux.HandleFunc("/bin", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Write([]byte{0, 1, 2, 3})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := testClient(t, srv)
	doc, err := c.Fetch(context.Background(), srv.URL+"/txt")
	if err != nil || !strings.Contains(doc.Text, "line1") {
		t.Fatalf("plain text: doc=%+v err=%v", doc, err)
	}
	_, err = c.Fetch(context.Background(), srv.URL+"/bin")
	var fe *Error
	if !errors.As(err, &fe) || fe.Code != "fetch_unsupported_type" {
		t.Fatalf("binary: got %v", err)
	}
}

func TestIsPublicIP(t *testing.T) {
	for ip, want := range map[string]bool{
		"8.8.8.8": true, "1.1.1.1": true, "127.0.0.1": false,
		"10.1.2.3": false, "172.16.0.1": false, "192.168.0.1": false,
		"169.254.169.254": false, "100.64.1.1": false, "0.0.0.0": false,
		"224.0.0.1": false, "255.255.255.255": false, "192.0.2.1": false,
		"::1": false, "fe80::1": false, "fd00::1": false,
		"2606:4700:4700::1111": true, "2001:db8::1": false,
	} {
		if got := isPublicIP(net.ParseIP(ip)); got != want {
			t.Errorf("isPublicIP(%s)=%v want %v", ip, got, want)
		}
	}
}
