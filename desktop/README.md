# MiNotes Offline

Windows 上的小米笔记离线工作台：本地优先浏览、全文检索、批量导出，外加一条「私密笔记解密」的通路。非官方开源工具，MIT 授权。

![版本](https://img.shields.io/badge/版本-v1.13.9-1d76db)
![License](https://img.shields.io/badge/License-MIT-2ea44f)
![Go](https://img.shields.io/badge/Go-1.26%2B-00ADD8?logo=go&logoColor=white)
![Windows](https://img.shields.io/badge/Windows-10%20%7C%2011-0078D4?logo=windows&logoColor=white)

打开就是笔记工作台，不是登录页。本地库没有数据时也能正常进入，只是列表为空；云端同步、扫码登录都在后台跑。断网、退出登录、服务不可用，都不影响已经落到本机的正文和图片。

## 三条数据通路

| 通路 | 做什么 | 什么时候用 |
|---|---|---|
| A · 扫码登录 | 手机扫码确认，Go 直接完成换票，拿会话 Cookie | 日常首选 |
| B · 网页登录 | 独立 WebView2 内核窗口加载官方站点，登录后自动读取 Cookie | 遇到验证码、滑块、风控 |
| C · 本地库导入 | 读手机上的 `note.db`，私密笔记用 AES-256-CBC 本机解密 | 有 root、要连私密笔记一起导出 |

三种方式写进同一个本地索引库，互不覆盖：云端笔记 `source=cloud`，本地导入 `source=localdb` 或 `adb`。

## 界面

三栏工作台，浅色 / 深色一键切换，顶栏控件统一 36px 高、10px 圆角、1px 细边。

- **左栏**：全部笔记、未分类、自建文件夹、私密笔记，各自带条数。
- **中栏**：标题与正文的秒级搜索，笔记卡片显示修改时间、图片数与私密徽标。
- **右栏**：图文阅读器，直接读本地缓存的原图；标题按「真实标题 / 四档占位样式」渲染，一键复制 Markdown。
- **隐私锁与网址跳转**：右键文件夹可设本地隐私锁，正文网址支持 Ctrl + 点击在默认浏览器打开。

![工作台](../docs/images/desktop-workbench.png)

<details>
<summary>更多截图</summary>

导出弹窗：

![导出](../docs/images/desktop-workbench.png)

登录弹窗（扫码 / 网页双 Tab）：

![登录](../docs/images/desktop-workbench.png)

深色主题：

![深色](../docs/images/desktop-dark.png)

</details>

## 导出

顶栏「导出」→ 用 Windows 原生目录选择器指定输出目录（可以直接选 Obsidian 仓库）→ 选范围和模式。

| 模式 | 产物 |
|---|---|
| 按文件夹合并 | 每个文件夹一个 `.md` + `images/`，附 `index.md` |
| 逐条 Markdown | 一条笔记一个 `.md` + 共用 `images/`，文件名 `日期_标题` |
| 标准 ZIP | Go 的 `archive/zip` 直接写盘，包内同样是文件夹 + 图片，不会被浏览器改成「下载.zip」 |

选项：是否复制图片、是否写 YAML frontmatter、图片目录名、标题样式。图片按内容哈希命名并去重，同一张图不会在导出目录里堆多份。

## 数据都在哪

默认全部放在 `%LocalAppData%\MiNotesOffline\`，桌面和 exe 同级零残留：

```
%LocalAppData%\MiNotesOffline\
├── config\
│   ├── sync_config.json      # AES-256-GCM 加密的账号凭据与 Cookie
│   └── app_settings.json     # 导出目录、并发、间隔、主题、自定义 DB 路径
├── data\
│   ├── notes.db              # 本地 SQLite 索引（正文 + 元数据）
│   └── images\               # 去重的原图缓存
└── webview2_cache\           # WebView2 用户数据
```

设置里可以把 `config` 与 `data` 迁到别的盘（比如 D 盘），迁移完成后需要重启；旧目录会保留一份，确认无误再手动删除。WebView 缓存不随迁，重启后自动重建。

## 编译

环境：Go 1.26+、Wails CLI v2、WebView2 运行时（Win10/11 自带）。`x/sys` 目前要求 go ≥ 1.26，`GOTOOLCHAIN=auto` 会自动拉工具链。

```bash
wails build -clean -ldflags="-s -w"
```

零 CGO：SQLite 用 `modernc.org/sqlite`，产物是单个 exe。输出在 `build\bin\`。

本机自用想要官方图标，把图放进 `desktop\.local-assets\mi-icons\`（已被 `.gitignore` 排除），然后跑：

```powershell
pwsh -File desktop\scripts\build_local.ps1 -Clean
```

脚本先备份仓库里的原创图标，临时覆盖三处构建输入，编译结束（包括编译失败）在 finally 里还原，最后调 `check_icons.ps1` 确认没有官方图混进被跟踪的文件。提交前也可以单独跑一次这个检查。目录里每个文件叫什么，见 `.local-assets\mi-icons\README.txt`。

自检（不建窗口，纯控制台）：

```bash
MiNotesOffline_v1.13.9.exe --selftest
```

会检查数据目录、凭据加密、本地库读写、时间戳精度、私密笔记解密、四档标题、三种导出。退出码非 0 表示有失败项。

## 核心模块

```
main.go                 窗口、内嵌前端、/img/ 本地图片路由
app.go                  绑定给前端的全部方法（同步 / 登录 / 导出 / 导入 / 迁移）
selftest.go             无窗口自检
serve.go               --serve 本地预览（截图与调试用，不启动 WebView2）
internal\
  pathx\                数据目录解析、自定义根目录指针、占用统计
  config\               AES-GCM 凭据、会话状态机、app_settings
  minote\
    client.go           带 Cookie 的 HTTP 客户端、结构化错误（HTTP 状态 + 业务码）
    auth.go             扫码长轮询（单实例互斥）、会话票据交换与校验
    sync.go             云端清单、modifyDate 增量、并发图片下载与去重
    decrypt.go          AES-256-CBC、note.db 导入、ADB 拉取与解包
    render.go           XML/纯文本 → Markdown / HTML、四档标题
    export.go           三种导出模式、文件名清洗、ZIP 写盘
    db.go               SQLite schema 与查询
  weblogin\             WebView2 profile 的 Cookie 读取（DPAPI + AES-GCM）
frontend\dist\index.html  单文件前端（内联 CSS/JS，避免子资源加载不到）
```

## 合规与隐私

- 只读取用户自己的笔记数据，不写云端、不修改远端内容。
- 凭据用 AES-256-GCM 加密，密钥由本机标识派生；换一台电脑解不开。
- 私密笔记的解密全部在本机完成，不上传任何密文或密钥。
- 仓库不含任何官方素材：桌面端和扩展的图标都由 `scripts/gen_icons.py` 生成。本机自用要套官方图标，走 `scripts/build_local.ps1`，它只在编译期间覆盖，结束后还原，不会进提交。
- 请自行遵守小米账号的服务条款，不要把这套工具用于批量抓取他人数据。

## 已知限制

- 云端同步依赖官方页面当前使用的接口形态；改版后可能需要在 `internal/minote/sync.go` 里调整字段映射，界面会提示「响应结构不认识」。
- 网页登录走 Edge 的独立 profile。如果 Cookie 采用 App-Bound 加密（`v20`），本工具会明确报错，此时请用扫码登录。
- ADB 通路需要手机已 root 并授权调试；未 root 的设备只能用扫码或本地库导入。
- 本地库导入按 `mime_type='vnd.android.cursor.item/text_note'` 取正文，语音、手写等类型目前只统计不渲染。

## License

MIT。见 [LICENSE](../LICENSE)。
