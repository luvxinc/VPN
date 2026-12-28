package main

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"
)

const productName = "Moneypower VPN"

// Release 是当前发布的客户端，由 publishClient 生成到 <数据目录>/client/。
type Release struct {
	Version  string        `json:"version"`
	Released string        `json:"released"`
	Notes    []string      `json:"notes"`
	Exe      string        `json:"exe"`
	Package  string        `json:"package"` // 完整压缩包的文件名
	Size     int64         `json:"size"`    // 完整压缩包的大小
	Files    []ReleaseFile `json:"files"`
	Source   string        `json:"source"` // 由哪个版本、哪份连接信息生成的；没变就不用重新生成
}

type ReleaseFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"` // 压缩后的下载大小
}

func releaseDir(dir string) string { return filepath.Join(dir, "client") }

// loadRelease 每次都重新读：文件很小，而且这样发布新版后不用重启面板。没发布过时返回 nil。
func loadRelease(dir string) *Release {
	b, err := os.ReadFile(filepath.Join(releaseDir(dir), "latest.json"))
	if err != nil {
		return nil
	}
	var r Release
	if json.Unmarshal(b, &r) != nil || r.Version == "" {
		return nil
	}
	return &r
}

// handleManifest 把完整清单交给客户端，由客户端自己比对需要下载哪些文件。
func (e *Engine) handleManifest(w http.ResponseWriter, r *http.Request) {
	if _, ok := e.userAuth(w, r); !ok {
		return
	}
	rel := loadRelease(e.dir)
	if rel == nil {
		writeErr(w, http.StatusNotFound, "还没有发布客户端")
		return
	}
	writeJSON(w, http.StatusOK, rel)
}

// handleClientFile 下载清单里的一个文件（gzip 压缩过的）。只认清单里列出的路径。
func (e *Engine) handleClientFile(w http.ResponseWriter, r *http.Request) {
	if _, ok := e.userAuth(w, r); !ok {
		return
	}
	path := r.URL.Query().Get("path")
	if rel := loadRelease(e.dir); rel != nil {
		for _, f := range rel.Files {
			if f.Path == path && filepath.IsLocal(path) {
				w.Header().Set("Content-Type", "application/octet-stream")
				http.ServeFile(w, r, filepath.Join(releaseDir(e.dir), "files", filepath.FromSlash(path)+".gz"))
				return
			}
		}
	}
	writeErr(w, http.StatusNotFound, "没有这个文件")
}

// handlePackage 让管理员从面板下载完整的客户端压缩包，发给朋友。
func (a *Admin) handlePackage(w http.ResponseWriter, r *http.Request) {
	rel := loadRelease(a.dir)
	if rel == nil || filepath.Base(rel.Package) != rel.Package {
		writeErr(w, http.StatusNotFound, "还没有发布客户端")
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+rel.Package+`"`)
	http.ServeFile(w, r, filepath.Join(releaseDir(a.dir), rel.Package))
}

// ── 打包客户端 ───────────────────────────────────────────────────────────────
//
// 安装包里带的是「客户端底包」client-base：全部程序文件，但没有连接信息。
// 每台服务器用自己的地址和证书指纹补上 profile.json，就成了只连自己的客户端。

// clientBase 是 client-base/release.json 的内容，由 client/build.sh 生成。
type clientBase struct {
	Version  string   `json:"version"`
	Released string   `json:"released"`
	Notes    []string `json:"notes"`
	Exe      string   `json:"exe"`
	Folder   string   `json:"folder"`  // 压缩包里的文件夹名
	Package  string   `json:"package"` // 压缩包的文件名
}

// publishClient 用底包和连接信息生成 out（整个目录一次换过去，正在更新的客户端不会读到一半新一半旧）。
// 内容没变时什么都不做，返回 false。
func publishClient(base, out string, profile []byte) (bool, error) {
	meta, err := os.ReadFile(filepath.Join(base, "release.json"))
	if err != nil {
		return false, err
	}
	var b clientBase
	if err := json.Unmarshal(meta, &b); err != nil || b.Version == "" || b.Exe == "" || b.Folder == "" || filepath.Base(b.Package) != b.Package {
		return false, errors.New("client-base/release.json 不完整")
	}
	files := map[string][]byte{}
	if len(profile) > 0 { // 没有连接信息的是通用版，由用户自己填服务器地址
		files["profile.json"] = profile
	}
	src := sha256.New()
	src.Write(meta)
	src.Write(profile)
	root := filepath.Join(base, "files")
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)] = data
		sum := sha256.Sum256(data)
		fmt.Fprintf(src, "%s %x\n", filepath.ToSlash(rel), sum)
		return nil
	})
	if err != nil {
		return false, err
	}
	if files[b.Exe] == nil {
		return false, fmt.Errorf("client-base 里没有 %s", b.Exe)
	}
	r := Release{Version: b.Version, Released: b.Released, Notes: b.Notes, Exe: b.Exe, Package: b.Package, Source: hex.EncodeToString(src.Sum(nil))}
	if old, err := os.ReadFile(filepath.Join(out, "latest.json")); err == nil {
		var o Release
		if json.Unmarshal(old, &o) == nil && o.Source == r.Source {
			return false, nil
		}
	}

	tmp := out + ".new"
	if err := os.RemoveAll(tmp); err != nil {
		return false, err
	}
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return false, err
	}
	zf, err := os.Create(filepath.Join(tmp, b.Package))
	if err != nil {
		return false, err
	}
	defer zf.Close()
	zw := zip.NewWriter(zf)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		data := files[name]
		var gz bytes.Buffer
		w, _ := gzip.NewWriterLevel(&gz, gzip.BestCompression)
		w.Write(data)
		w.Close()
		dst := filepath.Join(tmp, "files", filepath.FromSlash(name)+".gz")
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return false, err
		}
		if err := os.WriteFile(dst, gz.Bytes(), 0o600); err != nil {
			return false, err
		}
		h := &zip.FileHeader{Name: b.Folder + "/" + name, Method: zip.Deflate, Modified: time.Now()}
		e, err := zw.CreateHeader(h)
		if err != nil {
			return false, err
		}
		if _, err := e.Write(data); err != nil {
			return false, err
		}
		sum := sha256.Sum256(data)
		r.Files = append(r.Files, ReleaseFile{Path: name, SHA256: hex.EncodeToString(sum[:]), Size: int64(gz.Len())})
	}
	if err := zw.Close(); err != nil {
		return false, err
	}
	st, err := zf.Stat()
	if err != nil {
		return false, err
	}
	r.Size = st.Size()
	zf.Close()
	j, _ := json.MarshalIndent(r, "", " ")
	if err := os.WriteFile(filepath.Join(tmp, "latest.json"), j, 0o600); err != nil {
		return false, err
	}
	old := out + ".old"
	os.RemoveAll(old)
	if err := os.Rename(out, old); err != nil && !os.IsNotExist(err) {
		return false, err
	}
	if err := os.Rename(tmp, out); err != nil {
		os.Rename(old, out)
		return false, err
	}
	os.RemoveAll(old)
	return true, nil
}

// publishOwnClient 用安装目录里的底包发布这台服务器自己的客户端。
func publishOwnClient(dir string, c *Config) {
	self, err := os.Executable()
	if err != nil {
		return
	}
	base := filepath.Join(filepath.Dir(self), "client-base")
	if _, err := os.Stat(base); err != nil || c.needsSetup() {
		return
	}
	p, err := buildProfile(dir, c)
	if err == nil {
		b, _ := json.MarshalIndent(p, "", "  ")
		var changed bool
		if changed, err = publishClient(base, releaseDir(dir), b); changed {
			log.Printf("客户端 %s 已生成，连接地址 %s:%d", loadRelease(dir).Version, c.PublicHost, c.PublicPort)
		}
	}
	if err != nil {
		log.Printf("生成客户端失败: %v", err)
	}
}
