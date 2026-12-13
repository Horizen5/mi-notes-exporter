// Package config 负责两类持久化：
//
//	app_settings.json  明文设置（导出目录、并发、主题等）
//	sync_config.json   AES-256-GCM 加密的登录凭据
package config

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// Settings 对应 config\app_settings.json。
type Settings struct {
	ExportDir      string `json:"exportDir"`
	Concurrency    int    `json:"concurrency"`
	ThrottleMs     int    `json:"throttleMs"`
	ImageFolder    string `json:"imageFolder"`
	Theme          string `json:"theme"`
	TitleStyle     string `json:"titleStyle"`
	CustomDataDir  string `json:"customDataDir"`
	LastExportMode string `json:"lastExportMode"`
	LastExportAt   int64  `json:"lastExportAt"`
	// 同步拉取范围：latest10 / latest30 / folder / all。默认只拉最新 10 条，防测试期风控。
	SyncRange  string `json:"syncRange"`
	SyncFolder string `json:"syncFolder"`
	// 第二栏排序：modified / created，方向 desc / asc。默认修改时间倒序。
	SortBy    string `json:"sortBy"`
	SortOrder string `json:"sortOrder"`
}

// Defaults 返回出厂设置。
func Defaults() Settings {
	return Settings{
		ExportDir:      "",
		Concurrency:    4,
		ThrottleMs:     120,
		ImageFolder:    "images",
		Theme:          "light",
		TitleStyle:     "placeholder",
		LastExportMode: "merge",
		SyncRange:      "latest10",
		SortBy:         "modified",
		SortOrder:      "desc",
	}
}

// Normalize 把越界字段拉回安全范围。
func (s *Settings) Normalize() {
	if s.Concurrency < 1 {
		s.Concurrency = 1
	}
	if s.Concurrency > 8 {
		s.Concurrency = 8
	}
	if s.ThrottleMs < 0 {
		s.ThrottleMs = 0
	}
	if s.ImageFolder == "" {
		s.ImageFolder = "images"
	}
	switch s.TitleStyle {
	case "placeholder", "blank", "plain", "none":
	default:
		s.TitleStyle = "placeholder"
	}
	switch s.Theme {
	case "light", "dark":
	default:
		s.Theme = "light"
	}
	switch s.LastExportMode {
	case "merge", "single", "zip":
	default:
		s.LastExportMode = "merge"
	}
	switch s.SyncRange {
	case "latest10", "latest30", "folder", "all":
	default:
		s.SyncRange = "latest10"
	}
	switch s.SortBy {
	case "modified", "created":
	default:
		s.SortBy = "modified"
	}
	switch s.SortOrder {
	case "desc", "asc":
	default:
		s.SortOrder = "desc"
	}
}

// LoadSettings 读取设置，文件不存在或损坏时返回默认值。
func LoadSettings(path string) (Settings, error) {
	s := Defaults()
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return s, err
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return Defaults(), err
	}
	s.Normalize()
	return s, nil
}

// SaveSettings 原子写入设置。
func SaveSettings(path string, s Settings) error {
	s.Normalize()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(path, b)
}

// WriteFileAtomic 先写临时文件再替换，避免半截 JSON。
func WriteFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}
