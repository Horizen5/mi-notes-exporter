<div align="center">

<img src="desktop/build/appicon.png" width="84" alt="MiNotes Offline Logo">

# MiNotes Offline · 小米笔记导出工具

把小米笔记完整搬到本地——支持离线三栏阅读、全文检索、批量导出 Markdown / ZIP 与私密笔记解密。

[![GitHub release](https://img.shields.io/github/v/release/Horizen5/mi-notes-exporter?style=flat-square&color=ff6a1f)](https://github.com/Horizen5/mi-notes-exporter/releases)
[![GitHub downloads](https://img.shields.io/github/downloads/Horizen5/mi-notes-exporter/total?style=flat-square&label=downloads)](https://github.com/Horizen5/mi-notes-exporter/releases)
[![GitHub stars](https://img.shields.io/github/stars/Horizen5/mi-notes-exporter?style=flat-square)](https://github.com/Horizen5/mi-notes-exporter/stargazers)
[![License](https://img.shields.io/github/license/Horizen5/mi-notes-exporter?style=flat-square)](LICENSE)

**简体中文** | [English](docs/README_en.md) · [更新日志](CHANGELOG.md) · [问题反馈](https://github.com/Horizen5/mi-notes-exporter/issues)

<br>

<img src="docs/images/desktop-workbench.png" alt="MiNotes Offline 工作台" width="880">

</div>

> 非官方开源工具，与小米公司无关联。所有笔记、图片与凭据仅在本地处理，不上传任何第三方服务器。

---

## 下载与使用方式

提供三种互不依赖的备份方案，按手头设备条件选择即可：

| 方案 | 形态 | 需要 Root | 适用场景 | 入口 |
|---|---|---|---|---|
| **桌面客户端（推荐）** | Windows 单文件免安装 `.exe` | 否 | 日常离线阅读、全文检索、批量导出 Obsidian | **[下载 v1.13.9](https://github.com/Horizen5/mi-notes-exporter/releases/download/v1.13.9/MiNotesOffline_v1.13.9.exe)**（15.7 MB） |
| **Chrome / Edge 扩展** | 浏览器侧边栏扩展 | 否 | 临时导出一次，不想运行桌面程序 | [安装与使用说明](docs/使用说明.md) |
| **Root 直读脚本** | Python + ADB 拉取手机库 | 是 | 手机已 Root，需完整导出并解密本地私密笔记 | [Root 导出教程](docs/使用说明-root.md) |

全部历史版本与三端产物包均托管在 [Releases](https://github.com/Horizen5/mi-notes-exporter/releases)。

---

## 桌面客户端特性

- **三栏离线工作台**：左栏文件夹分类与计数，中栏毫秒级全文搜索与排序切换（修改时间 / 创建时间、正倒序），右栏图文阅读器与一键复制 Markdown。
- **双模登录与静默续期**：支持扫码登录与内置 WebView2 官方网页登录；接口遇 `401 / 70016` 自动用 `passToken` 静默续期，不打断批量同步。
- **可控增量同步**：提供「最新 10 条 / 30 条 / 指定文件夹 / 全量」四档范围，支持随时中断；同步期间自动锁定正在阅读的列表位置并做滚动锚定，防止卡片跳动。
- **图文原子落盘**：正文与图片同一事务入库，图片按内容 SHA-256 去重缓存；断网同样可读原图，点击支持大图预览。
- **本地文件夹隐私锁**：支持左栏右键为敏感文件夹加锁（设置页统一管理口令），一次解锁全部加锁文件夹，重启软件自动上锁；未解锁前从后端拦截列表、全局搜索与导出。
- **正文网址安全跳转**：自动识别正文 `http(s)://` 与 `www.` 网址并规避中文粘连与版本号误判，支持 `Ctrl + 左键` 或右键直接唤起默认浏览器。
- **三种无损导出**：按文件夹合并、逐条 Markdown（适配 Obsidian 双链）或 Go 直接打包标准 ZIP，支持自定义标题占位样式与 YAML frontmatter。
- **私密笔记本地解密**：支持导入手机 `note.db` 或通过 ADB 拉取，使用本机密钥文件进行 AES-256-CBC 离线解密。

<details>
<summary>更多界面截图（深色主题 / 账号与同步面板）</summary>

<br>

**深色主题**

![深色主题](docs/images/desktop-dark.png)

**账号与同步范围面板**

![账号面板](docs/images/desktop-account.png)

</details>

---

## 本地数据与安全

桌面端所有数据默认保存在 `%LocalAppData%\MiNotesOffline\`（可在设置中迁移至其他盘符），桌面与安装目录零残留：

```text
%LocalAppData%\MiNotesOffline\
├── config\sync_config.json      登录凭据（AES-256-GCM 加密，密钥绑定当前设备）
├── config\app_settings.json     界面主题、排序偏好、并发与导出配置
├── config\folder_lock.json      文件夹隐私锁（随机盐 + 多轮 SHA-256 摘要，不存明文）
├── data\notes.db                本地 SQLite 笔记与文件夹索引
├── data\images\                 按内容哈希去重的原图缓存
└── webview2_cache\              内置登录窗口缓存
```

---

## 详细文档与仓库结构

各模块的完整教程与技术原理已拆分为独立文档，不再堆砌在主页：

- [桌面客户端详细说明](desktop/README.md) — 界面交互、导出规格与接口自检
- [浏览器扩展使用说明](docs/使用说明.md) — Chrome / Edge 扩展安装、防风控配置与常见问题
- [Root 直读导出教程](docs/使用说明-root.md) — ADB 拉取、脚本参数与 HTML 归档说明
- [私密笔记加密原理](docs/原理-私密笔记加密.md) — AES-256-CBC 参数实测、IV 推导与安全性分析
- [版本更新日志](CHANGELOG.md) — `v1.0.0` 至最新版本的完整变更记录

<details>
<summary>仓库目录与源码编译说明（面向开发者）</summary>

```text
├── desktop/            桌面客户端（Go + Wails v2 + 单文件前端）
│   ├── internal/minote/   云端同步、SQLite 索引、解密、渲染与导出
│   ├── internal/weblogin/ WebView2 网页登录接管
│   └── frontend/dist/     三栏工作台界面
├── manifest.json 等    Chrome / Edge 扩展（Manifest V3）
├── root/               Root 直读手机 note.db 的 Python 脚本
└── docs/               使用指南、加密原理与截图资源
```

**从源码编译桌面端**（需 Go 1.26+、Wails CLI v2、Windows WebView2 运行时）：

```bash
cd desktop
go test ./...
wails build -clean -ldflags="-s -w"
```

输出产物位于 `desktop/build/bin/`；登录通道连通性自检可执行 `MiNotesOffline_v1.13.9.exe --probe-qr`。

</details>

---

## 免责声明与许可

本项目基于 [MIT License](LICENSE) 开源，仅用于个人备份与离线管理自己的小米笔记。使用前建议妥善保留原始云端或手机备份，因使用本工具产生的风险由使用者自行承担。