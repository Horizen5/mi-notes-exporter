/* 仅用于 `--serve` 模式的前端截图与联调：伪造 window.go 绑定，不参与正式构建流程。 */
(function () {
  const now = Date.now();
  const qs = new URLSearchParams(location.search);

  // 一个极小的绿色圆点头像，用 data URI 免去网络请求（截图时验证头像/胶囊）
  const AVATAR_DOT = "data:image/svg+xml;utf8," + encodeURIComponent(
    '<svg xmlns="http://www.w3.org/2000/svg" width="64" height="64"><rect width="64" height="64" rx="32" fill="#12a150"/>' +
    '<text x="32" y="42" font-size="30" text-anchor="middle" fill="#fff" font-family="sans-serif">林</text></svg>');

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
    const inline = qs.get("img") === "1"
      ? '<p class="gap">&nbsp;</p><img class="att note-inline-img" src="appicon.png" alt="">' +
        '<p>图片下面还有正文，段落没有被挤掉，说明图文混排是通的。</p>'
      : "";
    return "<p>" + paragraphs.join("</p><p>") + "</p>" +
      '<p style="margin-left:18px">· 把「完成」定义成用户可以验证的状态</p>' +
      '<p style="margin-left:18px">· 延期要提前说，不要等到当天</p>' +
      '<p class="gap">&nbsp;</p><hr><p><strong>附：</strong>周五下午留一小时清空收件箱，比加班两小时有效。</p>' +
      inline;
  };

  // 会话三态：?expired=1 过期、?avatar=1 有真实头像、?nick=0 没有昵称、?guest=1 未登录
  function mockSession() {
    const s = {
      loggedIn: true, userId: "6238419201", nickname: "林一",
      avatar: qs.get("avatar") === "1" ? AVATAR_DOT : "",
      expired: qs.get("expired") === "1",
      lastError: qs.get("expired") === "1" ? '{"R":401,"S":"Err","D":"https://i.mi.com/note/h5"}' : "",
      lastSyncAt: Math.floor((now - 7200e3) / 1000), loginMode: "qr",
    };
    if (qs.get("nick") === "0") s.nickname = "";
    if (qs.get("guest") === "1") { s.loggedIn = false; s.userId = ""; s.nickname = ""; s.expired = false; }
    return s;
  }

  // autook 之后，Account/RefreshAccount 也要跟着变成「已登录」，否则
  // 前端补资料时会把刚转绿的胶囊又刷回过期态（演示数据自相矛盾）
  let liveOverride = null;
  const liveSession = () => liveOverride || mockSession();

  // 截图时可指定初始排序：?sort=created&order=asc
  const mockSortBy = qs.get("sort") === "created" ? "created" : "modified";
  const mockSortOrder = qs.get("order") === "asc" ? "asc" : "desc";

  const bootstrap = () => ({
    version: "1.13.9",
    stats: { notes: 128, private: 6, folders: 4, images: 87, lastSync: Math.floor((now - 7200e3) / 1000), dbBytes: 2457600, localOnly: 6 },
    session: liveSession(),
    settings: { exportDir: "D:\\Obsidian\\inbox", concurrency: 4, throttleMs: 120, imageFolder: "images", theme: "light", titleStyle: "placeholder", customDataDir: "", lastExportMode: "merge", lastExportAt: 0, syncRange: "latest10", syncFolder: "", sortBy: mockSortBy, sortOrder: mockSortOrder },
    lock: mockLock,
    folders: folders,
    dataDir: "C:\\Users\\Administrator\\AppData\\Local\\MiNotesOffline",
    dbPath: "C:\\Users\\Administrator\\AppData\\Local\\MiNotesOffline\\data\\notes.db",
    adb: true,
  });

  // 演示模式下的隐私锁状态：截图时能验证锁标、设置区块与解锁弹窗
  let mockLock = { hasPassword: false, unlocked: false, lockedFolders: [] };

  const api = {
    Bootstrap: async () => bootstrap(),
    ListNotes: async (folder, q, sortBy, order) => {
      let list = folder === "all" ? notes.slice() : notes.filter((n) => n.folderId === folder);
      if (q) list = list.filter((n) => (n.title + n.snippet).includes(q));
      // 演示模式也要真的按排序参数走，否则点了控件看不出变化
      const key = sortBy === "created" ? "createdAt" : "modifiedAt";
      const dir = order === "asc" ? 1 : -1;
      list.sort((a, b) => ((a[key] || 0) - (b[key] || 0)) * dir);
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
    Account: async () => liveSession(),
    RefreshAccount: async () => liveSession(),
    VerifyNow: async () => liveSession(),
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
    LockStatus: async () => mockLock,
    SetLockPassword: async (oldPwd, newPwd) => {
      const on = !!newPwd;
      mockLock = { hasPassword: on, unlocked: on, lockedFolders: on ? mockLock.lockedFolders : [] };
      return mockLock;
    },
    SetFolderLocked: async (id, locked) => {
      const set = new Set(mockLock.lockedFolders || []);
      if (locked) set.add(id); else set.delete(id);
      mockLock = Object.assign({}, mockLock, { lockedFolders: Array.from(set) });
      return mockLock;
    },
    UnlockFolders: async () => {
      mockLock = Object.assign({}, mockLock, { unlocked: true });
      return mockLock;
    },
    LockNow: async () => {
      mockLock = Object.assign({}, mockLock, { unlocked: false });
      return mockLock;
    },
    RestartApp: async () => {},
  };

  window.go = { main: { App: api } };
  // 记下前端注册的事件回调，截图脚本可以手动触发，验证「登录成功 → 收红字 + 转绿」这条链
  const handlers = {};
  window.runtime = {
    EventsOn: (name, fn) => { (handlers[name] = handlers[name] || []).push(fn); },
    EventsEmit: () => {},
    __fire: (name, data) => (handlers[name] || []).forEach((fn) => fn(data)),
  };

  // 截图辅助：?note=1 自动打开第一条；?modal=export|login|account|settings|import；
  // ?theme=dark；?expired=1 / ?avatar=1 / ?guest=1 切会话态；?autook=1 模拟登录成功；
  // ?forceaccount=1 强制打开同步面板；?longerr=1 往提示条塞超长文案验证边界。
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
      // 越过三态路由，强制打开同步面板：验证「面板开着的时候账号过期」按钮会不会变
      if (p.get("forceaccount") === "1" && window.openModal && window.renderAccountPanel) {
        window.openModal("mdAccount");
        window.renderAccountPanel();
      }
      if (p.get("syncing") === "1" && window.setSyncBusy) window.setSyncBusy(true);
      // 验证提示条边界：塞一段 200 字的长文案，看它会不会撑破卡片
      if (p.get("longerr") === "1" && window.setBanner) {
        window.setBanner("loginBanner", "err",
          "登录凭证已过期，重新扫码或网页登录后即可继续同步。（诊断信息已写入日志：HTTP 401 {\"R\":401,\"S\":\"Err\",\"D\":\"https://i.mi.com/note/h5\"}）"
          + "这段文字故意写得非常长，用来验证提示条只占两行、超出的部分被省略号截断，而不是把弹窗顶宽或者溢出卡片边界。");
      }
      // 模拟登录成功：后端的 auth:ok 事件应该让胶囊转绿、横幅清空、登录弹窗自动关
      if (p.get("autook") === "1") {
        const fixed = Object.assign({}, mockSession(), {
          expired: false, lastError: "", nickname: "林一", avatar: AVATAR_DOT, loginMode: "qr",
        });
        liveOverride = fixed;
        window.runtime.__fire("auth:ok", { session: fixed });
      }
      if (modal === "settings" && window.openSettings) window.openSettings();
      if (modal === "import" && window.openModal) window.openModal("mdImport");
    }, 700);
  });
})();
