package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// execCommand 启动子进程且不弹控制台窗口。
func execCommand(name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	return cmd
}

// ensureFolder 清理路径并确保目录存在。
// 空路径直接拒绝：filepath.Clean("") 会变成 "."，安静地打开当前工作目录
// 比报错更让人困惑。
func ensureFolder(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", errors.New("目录为空")
	}
	path = filepath.Clean(path)
	if err := os.MkdirAll(path, 0o755); err != nil {
		return "", err
	}
	return path, nil
}

// openFolder 用资源管理器打开目录。
//
// 这里刻意不复用 execCommand：带 HideWindow / CREATE_NO_WINDOW 启动的
// explorer.exe 在部分系统上会因为「请求转交给已有资源管理器实例」而静默
// 失败，用户看到的就是「点了打开目录没反应」。explorer 自己不会弹控制台
// 黑框，不需要藏窗口。
func openFolder(path string) error {
	target, err := ensureFolder(path)
	if err != nil {
		return err
	}
	return exec.Command("explorer.exe", target).Start()
}
