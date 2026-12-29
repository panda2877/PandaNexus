// p115_dirs_settings.go 115 目录纳管（LitePan/OpenList 模式）的持久化读取 helper：
// 三个目录槽位（云下载 / 待整理 / 已整理）的选定值存 app_setting，config.yaml 里的
// netdisk.p115_organize_cid 与 organize.inbox_dir 保留为兜底/默认（优先级：app_setting > config 兜底）。
package server

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
)

// 三个目录槽位（BR-1 云下载 / BR-3 待整理 / BR-3 已整理媒体库根）。
const (
	p115SlotDownload = "download"
	p115SlotInbox    = "inbox"
	p115SlotLibrary  = "library"
)

// app_setting 键名（值为 JSON {"cid":"…","path":"…"}）。
func p115SettingKey(slot string) string {
	return "netdisk.p115.dir." + slot
}

// p115DirEntry 是一个目录选定的持久化值。
type p115DirEntry struct {
	CID  string `json:"cid"`
	Path string `json:"path"`
}

// p115DirSetting 读取某槽位的选定目录（cid + path）；未设置返回 ok=false。
func (s *Server) p115DirSetting(ctx context.Context, slot string) (cid, path string, ok bool) {
	if s.st == nil {
		return "", "", false
	}
	raw, err := s.st.GetSetting(ctx, p115SettingKey(slot))
	if err != nil {
		return "", "", false // sql.ErrNoRows 或读失败都视为未设置（走 config 兜底）
	}
	var e p115DirEntry
	if err := json.Unmarshal([]byte(raw), &e); err != nil {
		return "", "", false
	}
	cid = strings.TrimSpace(e.CID)
	path = strings.TrimSpace(e.Path)
	if cid == "" {
		return "", "", false
	}
	return cid, path, true
}

// p115SetDirSetting 校验并写入某槽位的选定目录。
func (s *Server) p115SetDirSetting(ctx context.Context, slot, cid, path string) error {
	switch slot {
	case p115SlotDownload, p115SlotInbox, p115SlotLibrary:
	default:
		return errors.New("无效的目录槽位: " + slot)
	}
	cid = strings.TrimSpace(cid)
	if cid == "" {
		return errors.New("目录 cid 不能为空")
	}
	raw, err := json.Marshal(p115DirEntry{CID: cid, Path: strings.TrimSpace(path)})
	if err != nil {
		return err
	}
	return s.st.SetSetting(ctx, p115SettingKey(slot), string(raw))
}

// p115DownloadCID 解析云下载目录 cid（BR-1 云离线提交 wp_path_id）：
// app_setting netdisk.p115.dir.download 优先，取不到用 config netdisk.p115_organize_cid 兜底（再兜底 "0"）。
func (s *Server) p115DownloadCID(ctx context.Context) string {
	if cid, _, ok := s.p115DirSetting(ctx, p115SlotDownload); ok {
		return cid
	}
	if cid := strings.TrimSpace(s.cfg.Netdisk.P115OrganizeCID); cid != "" {
		return cid
	}
	return "0"
}

// p115InboxCID 解析待整理目录 cid（BR-3 扫描入口）：
// app_setting netdisk.p115.dir.inbox 优先，取不到用 config netdisk.p115_organize_cid 兜底（"0" 视为未配置）。
func (s *Server) p115InboxCID(ctx context.Context) string {
	if cid, _, ok := s.p115DirSetting(ctx, p115SlotInbox); ok && cid != "0" {
		return cid
	}
	cid := strings.TrimSpace(s.cfg.Netdisk.P115OrganizeCID)
	if cid == "0" {
		return ""
	}
	return cid
}

// p115LibraryCID 解析已整理目录（媒体库根）cid：app_setting netdisk.p115.dir.library 优先；
// config 不加字段，取不到回退空（= 从 115 根解析 targetDir，行为不变）。
func (s *Server) p115LibraryCID(ctx context.Context) string {
	cid, _, _ := s.p115DirSetting(ctx, p115SlotLibrary)
	return cid
}

// p115InboxDirName 解析待整理目录名（移动源路径前缀）：config organize.inbox_dir，默认 "待整理"。
// 目录名不属于界面选择范围（源目录跟随扫描入口 cid），保持 config 语义。
func (s *Server) p115InboxDirName() string {
	inboxDir := strings.TrimSpace(s.cfg.Organize.InboxDir)
	if inboxDir == "" {
		inboxDir = "待整理"
	}
	return inboxDir
}
