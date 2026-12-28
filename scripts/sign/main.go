// 发布签名工具，只由 scripts/publish.sh 在开发机上使用。
//
//	go run ./scripts/sign keygen 私钥文件     生成一对密钥，输出公钥（已经有私钥时拒绝覆盖）
//	go run ./scripts/sign pubkey 私钥文件     输出公钥，要和 server/update.go 里的 updateKey 一致
//	go run ./scripts/sign sign   私钥文件 文件  输出这个文件的签名
package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误:", err)
		os.Exit(1)
	}
}

func main() {
	if len(os.Args) < 3 {
		must(fmt.Errorf("用法见 scripts/sign/main.go 开头"))
	}
	cmd, path := os.Args[1], os.Args[2]
	if cmd == "keygen" {
		_, key, err := ed25519.GenerateKey(nil)
		must(err)
		must(os.MkdirAll(filepath.Dir(path), 0o700))
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		must(err)
		fmt.Fprintln(f, base64.StdEncoding.EncodeToString(key.Seed()))
		must(f.Close())
	}
	raw, err := os.ReadFile(path)
	must(err)
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	must(err)
	if len(seed) != ed25519.SeedSize {
		must(fmt.Errorf("%s 不是签名私钥", path))
	}
	key := ed25519.NewKeyFromSeed(seed)
	if cmd != "sign" {
		fmt.Println(base64.StdEncoding.EncodeToString(key.Public().(ed25519.PublicKey)))
		return
	}
	data, err := os.ReadFile(os.Args[3])
	must(err)
	fmt.Println(base64.StdEncoding.EncodeToString(ed25519.Sign(key, data)))
}
