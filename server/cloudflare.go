package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// Cloudflare 自动更新：公网 IP 变了，就把域名的 A 记录改过去，客户端不用重新下载。
// 只会新建或修改「连接地址」对应的那一条 A 记录；名字已经被别的用途占用时停下来报错，绝不覆盖。

const cloudflareURL = "https://api.cloudflare.com/client/v4"

// cloudflareBase 可以用环境变量换掉，只给端到端测试用。
func cloudflareBase() string {
	if u := os.Getenv("VPN_TEST_CLOUDFLARE_URL"); u != "" {
		return u
	}
	return cloudflareURL
}

type cfRecord struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	Proxied bool   `json:"proxied"`
}

// cfPlan 是「如果现在保存，会改什么」。
type cfPlan struct {
	Zone      string `json:"zone"`
	PublicIP  string `json:"public_ip"`
	CurrentIP string `json:"current_ip"`
	Action    string `json:"action"` // create / update / none
	Message   string `json:"message"`
	zoneID    string
	recordID  string
}

func cfCall(ctx context.Context, token, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, cloudflareBase()+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return errors.New("连不上 Cloudflare，请检查这台电脑的网络")
	}
	defer resp.Body.Close()
	var env struct {
		Success bool `json:"success"`
		Errors  []struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
		Result     json.RawMessage `json:"result"`
		ResultInfo struct {
			Count      int `json:"count"`
			TotalCount int `json:"total_count"`
		} `json:"result_info"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&env); err != nil {
		return fmt.Errorf("Cloudflare 返回了看不懂的内容（HTTP %d）", resp.StatusCode)
	}
	if !env.Success {
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusBadRequest && method == "GET" {
			return errors.New("Token 无效，或者权限不够。请确认复制完整，并且有 DNS 的 Edit 和 Zone 的 Read 两项权限")
		}
		if len(env.Errors) > 0 {
			return fmt.Errorf("Cloudflare 拒绝了请求：%s（%d）", env.Errors[0].Message, env.Errors[0].Code)
		}
		return fmt.Errorf("Cloudflare 拒绝了请求（HTTP %d）", resp.StatusCode)
	}
	if env.ResultInfo.TotalCount > env.ResultInfo.Count {
		return errors.New("这个域名的记录太多，没法确认有没有重名，请手动设置")
	}
	return json.Unmarshal(env.Result, out)
}

// cfMakePlan 只查询，不改动任何东西。
func cfMakePlan(ctx context.Context, token, host, ip string) (*cfPlan, error) {
	host = strings.ToLower(host)
	if token == "" {
		return nil, errors.New("请先填写 API Token")
	}
	p := &cfPlan{PublicIP: ip}
	labels := strings.Split(host, ".")
	for i := 0; i+2 <= len(labels) && p.zoneID == ""; i++ { // vpn.a.example.com → 依次找它自己、a.example.com、example.com
		name := strings.Join(labels[i:], ".")
		var zones []struct{ ID, Name string }
		if err := cfCall(ctx, token, "GET", "/zones?name="+url.QueryEscape(name), nil, &zones); err != nil {
			return nil, err
		}
		for _, z := range zones {
			if strings.EqualFold(z.Name, name) {
				p.zoneID, p.Zone = z.ID, z.Name
			}
		}
	}
	if p.zoneID == "" {
		return nil, fmt.Errorf("这个 Token 看不到 %s 所在的域名。请确认 Token 里选的是这个域名，并且勾了 Zone 的 Read", host)
	}
	var recs []cfRecord
	if err := cfCall(ctx, token, "GET", "/zones/"+p.zoneID+"/dns_records?per_page=1000&name="+url.QueryEscape(host), nil, &recs); err != nil {
		return nil, err
	}
	for _, r := range recs {
		if !strings.EqualFold(r.Name, host) { // 不指望查询条件一定生效，自己再核对一遍名字
			continue
		}
		switch {
		case r.Type == "CNAME" || r.Type == "AAAA":
			return nil, fmt.Errorf("%s 已经有一条 %s 记录，可能在给别的服务用。请换一个名字，或者先去 Cloudflare 处理掉它", host, r.Type)
		case r.Type != "A":
			continue
		case r.Proxied:
			return nil, fmt.Errorf("%s 开着 Cloudflare 代理（橙色云朵），可能在给别的网站用。确认是给 VPN 用的话，先把它改成 DNS only", host)
		case p.recordID != "":
			return nil, fmt.Errorf("%s 有好几条 A 记录，请先在 Cloudflare 里只留一条", host)
		}
		p.recordID, p.CurrentIP = r.ID, r.Content
	}
	switch p.CurrentIP {
	case "":
		p.Action, p.Message = "create", fmt.Sprintf("将新建 A 记录 %s → %s", host, ip)
	case ip:
		p.Action, p.Message = "none", fmt.Sprintf("%s 已经指向 %s，不需要改动", host, ip)
	default:
		p.Action, p.Message = "update", fmt.Sprintf("将把 %s 从 %s 改为 %s", host, p.CurrentIP, ip)
	}
	return p, nil
}

// cfApply 执行计划。修改时只改 IP，记录的其他设置保持原样。
func cfApply(ctx context.Context, token, host string, p *cfPlan) error {
	var done cfRecord
	switch p.Action {
	case "create":
		return cfCall(ctx, token, "POST", "/zones/"+p.zoneID+"/dns_records", map[string]any{
			"type": "A", "name": strings.ToLower(host), "content": p.PublicIP, "ttl": 60, "proxied": false}, &done)
	case "update":
		return cfCall(ctx, token, "PATCH", "/zones/"+p.zoneID+"/dns_records/"+p.recordID, map[string]any{"content": p.PublicIP}, &done)
	}
	return nil
}
