package main

import (
	"archive/zip"
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
)

func TestNewerVersion(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"2.4.0", "2.3.9", true}, {"2.10.0", "2.9.0", true}, {"3.0.0", "2.99.99", true}, {"2.4.0", "2.4.0", false}, {"2.3.0", "2.4.0", false},
		{"2.4.0", "dev", false}, {"dev", "2.4.0", false}, {"2.4", "2.3.0", false}, {"2.4.0-1", "2.3.0", false}, {"", "", false}} {
		if newerVersion(c.a, c.b) != c.want {
			t.Errorf("newerVersion(%q, %q) 应该是 %v", c.a, c.b, c.want)
		}
	}
}

func TestManifestSignature(t *testing.T) {
	pub, key, _ := ed25519.GenerateKey(nil)
	old := updateKey
	defer func() { updateKey = old }()
	raw := []byte(`{"version":"9.0.0"}`)
	sig := []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(key, raw)) + "\n")
	if _, err := parseManifest(raw, sig); err == nil {
		t.Error("不是我们签的，必须拒绝")
	}
	updateKey = base64.StdEncoding.EncodeToString(pub)
	if m, err := parseManifest(raw, sig); err != nil || m.Version != "9.0.0" {
		t.Errorf("签名正确却被拒绝: %v", err)
	}
	if _, err := parseManifest(bytes.Replace(raw, []byte("9"), []byte("8"), 1), sig); err == nil {
		t.Error("改过内容，必须拒绝")
	}
	for _, bad := range [][]byte{nil, []byte("xx"), sig[:20]} {
		if _, err := parseManifest(raw, bad); err == nil {
			t.Errorf("签名 %q 必须拒绝", bad)
		}
	}
	evil := []byte(`{"version":"../../x"}`)
	if _, err := parseManifest(evil, []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(key, evil)))); err == nil {
		t.Error("版本号会当作目录名，不能有别的字符")
	}
}

func TestUnpackStaysInside(t *testing.T) {
	pack := func(name string) []byte {
		var b bytes.Buffer
		z := zip.NewWriter(&b)
		w, _ := z.Create(name)
		w.Write([]byte("x"))
		z.Close()
		return b.Bytes()
	}
	dir := t.TempDir()
	if err := unpack(pack("client-base/files/a"), filepath.Join(dir, "v")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "v", "client-base", "files", "a")); err != nil {
		t.Error(err)
	}
	if err := unpack(pack("../evil"), filepath.Join(dir, "v")); err == nil {
		t.Error("必须拒绝跑到外面的路径")
	}
	if _, err := os.Stat(filepath.Join(dir, "evil")); err == nil {
		t.Error("写到了目录外面")
	}
}
