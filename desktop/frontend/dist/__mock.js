/* 仅用于 `--serve` 模式的前端截图与联调：伪造 window.go 绑定，不参与正式构建流程。 */
(function () {
  const now = Date.now();
  const folders = [
    { id: "all", name: "全部笔记", kind: "all", count: 128, icon: "list" },
    { id: "0", name: "未分类", kind: "uncategorized", count: 9, icon: "doc" },
    { id: "101", name: "工作", kind: "user", count: 42, icon: "folder" },
    { id: "102", name: "生活", kind: "user", count: 31, icon: "folder" },
    { id: "103", name: "灵感", kind: "user", count: 12, icon: "folder" },
    { id: "104", name: "阅读摘录", kind: "user", count: 34, icon: "folder" },
    { id: "-4", name: "私密笔记", kind: "private", count: 6, icon: "lock" },
  ];
  const notes = [
    { id: "n1", folderId: "101", folderName: "工作", title: "季度复盘：把节奏拉回来", snippet: "这一季最重要的事不是加了几个功能，而是把发布节奏从两周一次稳到一周一次……", modifiedAt: now - 3600e3, createdAt: now - 86400e3 * 12, imageCount: 3, private: false, decrypted: false, source: "cloud" },
    { id: "n2", folderId: "103", folderName: "灵感", title: "离线优先的产品观", snippet: "用户打开软件的第一秒，不应该看到登录页。先给能用的东西，再谈同步……", modifiedAt: now - 86400e3, createdAt: now - 86400e3 * 4, imageCount: 0, private: false, decrypted: false, source: "cloud" },
    { id: "n3", folderId: "102", folderName: "生活", title: "周六的菜市场", snippet: "八点半到，卖豆腐的摊子已经排了六个人。买了茴香、嫩豆腐和两斤小番茄……", modifiedAt: now - 86400e3 * 2, createdAt: now - 86400e3 * 2, imageCount: 2, private: false, decrypted: false, source: "cloud" },
    { id: "n4", folderId: "-4", folderName: "私密笔记", title: "明年的三个决定", snippet: "一、把周末还给自己。二、不再接超出能力的活。三、把存款目标写下来……", modifiedAt: now - 86400e3 * 3, createdAt: now - 86400e3 * 40, imageCount: 0, private: true, decrypted: true, source: "localdb" },
    { id: "n5", folderId: "104", folderName: "阅读摘录", title: "《系统之美》摘录", snippet: "系统的行为来自结构，而不是来自单个组件。换人不换结构，问题还会回来……", modifiedAt: now - 86400e3 * 6, createdAt: now - 86400e3 * 60, imageCount: 1, private: false, decrypted: false, source: "cloud" },
    { id: "n6", folderId: "101", folderName: "工作", title: "接口契约笔记", snippet: "所有 id 一律按字符串处理，JSON 解析必须开 UseNumber，否则 10 位整数会变成科学计数法……", modifiedAt: now - 86400e3 * 9, createdAt: now - 86400e3 * 20, imageCount: 0, private: false, decrypted: false, source: "cloud" },
  ];

  const doc = (n) => {
    const paragraphs = [
      "这一季最重要的事不是加了几个功能，而是把发布节奏从两周一次稳到一周一次。节奏稳了，讨论才会落在具体问题上。",
      "复盘时把三件事分开看：哪些是必须做的，哪些是顺手做的，哪些只是看起来忙。第二类最容易被当成成绩。",
      "下季度的三条约束：需求进入前先写验收标准；每周只允许一个「插入」；发布前一天不再合并新代码。",
    ];
    return "<p>" + paragraphs.join("</p><p>") + "</p>" +
      '<p style="margin-left:18px">· 把「完成」定义成用户可以验证的状态</p>' +
      '<p style="margin-left:18px">· 延期要提前说，不要等到当天</p>' +
      '<p class="gap">&nbsp;</p><hr><p><strong>附：</strong>周五下午留一小时清空收件箱，比加班两小时有效。</p>';
  };

  const bootstrap = () => ({
    version: "1.13.1",
    stats: { notes: 128, private: 6, folders: 4, images: 87, lastSync: Math.floor((now - 7200e3) / 1000), dbBytes: 2457600, localOnly: 6 },
    session: { loggedIn: true, userId: "6238419201", nickname: "林一", avatar: "", expired: false, lastError: "", lastSyncAt: Math.floor((now - 7200e3) / 1000), loginMode: "qr" },
    settings: { exportDir: "D:\\Obsidian\\inbox", concurrency: 4, throttleMs: 120, imageFolder: "images", theme: "light", titleStyle: "placeholder", customDataDir: "", lastExportMode: "merge", lastExportAt: 0, syncRange: "latest10", syncFolder: "" },
    folders: folders,
    dataDir: "C:\\Users\\Administrator\\AppData\\Local\\MiNotesOffline",
    dbPath: "C:\\Users\\Administrator\\AppData\\Local\\MiNotesOffline\\data\\notes.db",
    adb: true,
  });

  const api = {
    Bootstrap: async () => bootstrap(),
    ListNotes: async (folder, q) => {
      let list = folder === "all" ? notes.slice() : notes.filter((n) => n.folderId === folder);
      if (q) list = notes.filter((n) => (n.title + n.snippet).includes(q));
      return list;
    },
    GetNote: async (id) => {
      const n = notes.find((x) => x.id === id) || notes[0];
      return {
        note: Object.assign({}, n, { content: "", plain: n.snippet, color: "", fetchedAt: now }),
        html: doc(n),
        markdown: "## " + n.title + "\n\n" + n.snippet + "\n",
        images: [],
        folderName: n.folderName,
      };
    },
    CopyMarkdown: async (id) => "## " + id,
    SyncNow: async (opt) => ({ range: (opt && opt.range) || "latest10", message: "同步完成：新增 2，更新 1，跳过 7，图片 4 张" }),
    CancelSync: async () => true,
    Account: async () => bootstrap().session,
    RefreshAccount: async () => bootstrap().session,
    VerifyNow: async () => bootstrap().session,
    LoginQRStart: async () => ({ image: "", imageOk: false, login: "", seq: 1, hint: "演示模式" }),
    LoginQRStop: async () => {},
    LoginWebStart: async () => {},
    LoginWebStop: async () => {},
    Logout: async () => {},
    GetSettings: async () => bootstrap().settings,
    SaveSettings: async (s) => s,
    PickExportDir: async () => "D:\\Obsidian\\inbox",
    RevealDir: async () => {},
    Export: async () => ({ message: "已导出 6 条笔记、3 张图片", notes: 6, images: 3, path: "D:\\Obsidian\\inbox", bytes: 52100, duration: "1.2s" }),
    PickNoteDB: async () => "",
    ImportLocalDB: async () => ({ message: "导入 26 条（私密 6 条，解开 6 条），图片 12 张", notes: 26, private: 6, decrypted: 6, images: 12 }),
    ADBDevices: async () => [{ serial: "a1b2c3d4", state: "device" }],
    ADBPull: async () => ({ message: "导入 128 条（私密 6 条，解开 6 条），图片 87 张", notes: 128, private: 6, decrypted: 6, images: 87 }),
    MigrateDataDir: async (p) => p,
    ReloadDB: async () => bootstrap(),
    RestartApp: async () => {},
  };

  window.go = { main: { App: api } };
  window.runtime = { EventsOn: () => {}, EventsEmit: () => {} };

  // 截图辅助：?note=1 自动打开第一条，?modal=export|login|settings|import，?theme=dark
  document.addEventListener("DOMContentLoaded", function () {
    const p = new URLSearchParams(location.search);
    // 无头截屏时动画常常停在半帧，注入一段关掉过渡的样式，截出来才是最终态
    if (p.get("anim") === "0") {
      const st = document.createElement("style");
      st.textContent = "*{animation:none!important;transition:none!important}";
      document.head.appendChild(st);
    }
    setTimeout(function () {
      if (p.get("theme") === "dark" && window.setTheme) window.setTheme("dark", false);
      if (p.get("note") === "1") {
        const c = document.querySelector(".card");
        if (c) c.click();
      }
      const modal = p.get("modal");
      if (modal === "export" && window.openExport) window.openExport();
      if (modal === "login" && window.openLogin) window.openLogin();
      if (modal === "account" && window.openAccount) window.openAccount();
      if (p.get("syncing") === "1" && window.setSyncBusy) window.setSyncBusy(true);
      if (modal === "settings" && window.openSettings) window.openSettings();
      if (modal === "import" && window.openModal) window.openModal("mdImport");
    }, 700);
  });
})();
