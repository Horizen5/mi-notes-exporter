// Package pathx 统一管理运行期数据目录。
//
// 默认根目录固定为 %LocalAppData%\MiNotesOffline，桌面与 exe 同级不落任何文件。
// 用户在设置中心迁移目录后，根目录改由默认位置下的 root.txt 指向，迁移前后都能找到数据。
package pathx

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

const (
	appDirName  = "MiNotesOffline"
	pointerName = "root.txt"
)

// Layout 描述一个具体的数据根目录。
type Layout struct {
	Root string
}

// DefaultRoot 返回 %LocalAppData%\MiNotesOffline。
func DefaultRoot() (string, error) {
	lad := os.Getenv("LOCALAPPDATA")
	if lad == "" {
		return "", errors.New("LOCALAPPDATA 未设置，无法确定数据目录")
	}
	return filepath.Join(lad, appDirName), nil
}

// Current 解析当前生效的数据根目录。
func Current() (Layout, error) {
	def, err := DefaultRoot()
	if err != nil {
		return Layout{}, err
	}
	// 指针文件只存在于默认根目录，内容为自定义根目录的绝对路径
	if b, err := os.ReadFile(filepath.Join(def, pointerName)); err == nil {
		custom := strings.TrimSpace(string(b))
		if custom != "" {
			if abs, err := filepath.Abs(custom); err == nil {
				custom = abs
			}
			return Layout{Root: custom}, nil
		}
	}
	return Layout{Root: def}, nil
}

// CurrentOrFallback 同 Current，失败时退到用户目录，保证主窗口一定有缓存目录。
func CurrentOrFallback() Layout {
	l, err := Current()
	if err == nil {
		return l
	}
	if home, err := os.UserHomeDir(); err == nil {
		return At(filepath.Join(home, appDirName))
	}
	return At(filepath.Join(os.TempDir(), appDirName))
}

// At 用指定根目录构造 Layout。
func At(root string) Layout {
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	return Layout{Root: root}
}

// SetRoot 把数据根目录指向 root，并在默认位置写指针文件。
func SetRoot(root string) error {
	def, err := DefaultRoot()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(def, 0o755); err != nil {
		return err
	}
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	return os.WriteFile(filepath.Join(def, pointerName), []byte(root), 0o644)
}

func (l Layout) ConfigDir() string  { return filepath.Join(l.Root, "config") }
func (l Layout) DataDir() string    { return filepath.Join(l.Root, "data") }
func (l Layout) ImagesDir() string  { return filepath.Join(l.Root, "data", "images") }
func (l Layout) WebviewDir() string { return filepath.Join(l.Root, "webview2_cache") }
func (l Layout) DBPath() string     { return filepath.Join(l.DataDir(), "notes.db") }
func (l Layout) SyncConfig() string { return filepath.Join(l.ConfigDir(), "sync_config.json") }

// AvatarPath 是本机缓存的账号头像，前端走 /avatar 读它，断网也有图。
func (l Layout) AvatarPath() string { return filepath.Join(l.ConfigDir(), "user_avatar.jpg") }

// LegacyAvatarPath 是另一款同作者的离线工具留下的头像，允许直接复用。
func LegacyAvatarPath() string {
	lad := os.Getenv("LOCALAPPDATA")
	if lad == "" {
		return ""
	}
	return filepath.Join(lad, "MiHealthOffline", "config", "user_avatar.jpg")
}

// LegacySyncConfig 是兄弟工具 MiHealth Offline 的凭据文件。
// 只在本地 passToken 为空时以只读方式探测一次，把还有效的 passToken 借过来免扫码。
func LegacySyncConfig() string {
	lad := os.Getenv("LOCALAPPDATA")
	if lad == "" {
		return ""
	}
	return filepath.Join(lad, "MiHealthOffline", "config", "sync_config.json")
}
func (l Layout) AppSettings() string {
	return filepath.Join(l.ConfigDir(), "app_settings.json")
}

// FolderLockPath 是隐私锁配置。单独一个文件是为了不让 SaveSettings
// （整份 app_settings.json 覆盖写）把锁状态顺手抹掉。
func (l Layout) FolderLockPath() string {
	return filepath.Join(l.ConfigDir(), "folder_lock.json")
}

// Ensure 建好所有子目录。
func (l Layout) Ensure() error {
	for _, d := range []string{l.ConfigDir(), l.DataDir(), l.ImagesDir(), l.WebviewDir()} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	return nil
}

// Usage 统计目录占用，用于设置页显示。
func (l Layout) Usage() (bytes int64, files int) {
	_ = filepath.WalkDir(l.Root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			bytes += info.Size()
			files++
		}
		return nil
	})
	return
}
