package main

import (
	"os/exec"
	"syscall"
)

// execCommand 启动子进程且不弹控制台窗口。
func execCommand(name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	return cmd
}

// openFolder 用资源管理器打开目录。
func openFolder(path string) {
	_ = execCommand("explorer.exe", path).Start()
}
