import { getLang, onLangChange, t, type Lang } from "../i18n";
import { AppService } from "../mygo";
import { isMyGo } from "../runtime";
import { getEffectiveTheme, onThemeChange } from "../theme";
import { expandVars, inspectVarRefs } from "../vars";

type VditorModule = typeof import("vditor");
type VditorInstance = InstanceType<VditorModule["default"]>;
type MarkdownViewMode = "edit" | "split" | "preview";

export interface MarkdownVarsSource {
  get: () => Readonly<Record<string, string>>;
  subscribe: (listener: () => void) => () => void;
}

// Vditor 只在第一次切到 Markdown 条目时才需要：JS 与样式都走动态 import，
// 启动时主包不再带它（首次加载约几百 KB + 本地 lute 约 3.6M）。
let vditorModule: Promise<VditorModule> | null = null;
let loadedVditor: VditorModule["default"] | null = null;

function loadVditor(): Promise<VditorModule> {
  vditorModule ??= Promise.all([import("vditor"), import("vditor/dist/index.css")])
    .then(([module]) => {
      loadedVditor = module.default;
      return module;
    })
    .catch((error: unknown) => {
      // 失败不缓存：下次切回文档条目还能重试。
      vditorModule = null;
      throw error;
    });
  return vditorModule;
}

const VIEW_MODES: { value: MarkdownViewMode; labelKey: string }[] = [
  { value: "edit", labelKey: "markdown.modeEdit" },
  { value: "split", labelKey: "markdown.modeSplit" },
  { value: "preview", labelKey: "markdown.modePreview" },
];

const VALUE_PREVIEW_MAX = 48;
const HINT_LIMIT = 8;
const PREVIEW_DEBOUNCE_MS = 150;
const COPY_FLASH_MS = 1200;

function escapeHTML(text: string): string {
  return text
    .replaceAll("&", "&amp;")
    .replaceAll("<", "&lt;")
    .replaceAll(">", "&gt;")
    .replaceAll('"', "&quot;")
    .replaceAll("'", "&#39;");
}

function previewValueText(value: string): string {
  if (value === "") return '""';
  const collapsed = value.replace(/\s+/g, " ").trim();
  if (collapsed === "") return '""';
  return collapsed.length > VALUE_PREVIEW_MAX
    ? `${collapsed.slice(0, VALUE_PREVIEW_MAX)}…`
    : collapsed;
}

async function copyText(text: string): Promise<boolean> {
  try {
    await navigator.clipboard.writeText(text);
    return true;
  } catch {
    const area = document.createElement("textarea");
    area.value = text;
    area.setAttribute("readonly", "");
    area.style.position = "fixed";
    area.style.top = "-1000px";
    area.style.left = "-1000px";
    document.body.append(area);
    area.select();
    let copied = false;
    try {
      copied = document.execCommand("copy");
    } catch {
      copied = false;
    }
    area.remove();
    return copied;
  }
}

/**
 * Markdown 文档编辑器（Vditor，即时渲染模式），支持工作区变量系统（`{{var}}`）：
 * - get 读外部源文档（始终保留 `{{var}}` 模板，唯一真相）
 * - set 把源文档写回外部状态
 * - subscribe 外部文档变化时通知，变化来自外部时同步进编辑器（避免回环）
 * - vars 提供工作区变量读取与订阅，仅在预览渲染与「复制结果」时展开
 *
 * Vditor 初始化要加载本地 lute（约 3.6M），所以惰性创建：ensure 在界面第一次
 * 切到 Markdown 条目时调用，之后实例常驻（视图只是 hidden，不销毁重建）。
 * 语言切换时重建实例（Vditor 的界面语言只在初始化时确定）。
 */
export function mountMarkdownEditor(
  host: HTMLElement,
  get: () => string,
  set: (value: string) => void,
  subscribe: (listener: () => void) => () => void,
  vars: MarkdownVarsSource,
): { ensure: () => void; dispose: () => void } {
  host.textContent = "";

  // 界面语言 → Vditor 语言包（Vditor 只认下划线命名）。
  const VDITOR_LANGS: Record<Lang, "zh_CN" | "en_US" | "ja_JP"> = {
    "zh-CN": "zh_CN",
    "en-US": "en_US",
    ja: "ja_JP",
  };

  const editorTheme = (): "dark" | "classic" => (getEffectiveTheme() === "dark" ? "dark" : "classic");
  const contentTheme = (): "dark" | "light" => (getEffectiveTheme() === "dark" ? "dark" : "light");
  const codeTheme = (): "github-dark" | "github" => (getEffectiveTheme() === "dark" ? "github-dark" : "github");

  // ---- 顶部工具条 ----
  const toolbar = document.createElement("div");
  toolbar.className = "md-toolbar";

  const modeSeg = document.createElement("div");
  modeSeg.className = "seg";
  const modeButtons = new Map<MarkdownViewMode, HTMLButtonElement>();
  for (const item of VIEW_MODES) {
    const btn = document.createElement("button");
    btn.type = "button";
    btn.className = "seg-btn";
    btn.textContent = t(item.labelKey);
    btn.addEventListener("click", () => setMode(item.value));
    modeButtons.set(item.value, btn);
    modeSeg.append(btn);
  }

  // 「插入变量」下拉选择器
  const varPicker = document.createElement("div");
  varPicker.className = "md-var-picker";

  const varBtn = document.createElement("button");
  varBtn.type = "button";
  varBtn.className = "md-var-btn";
  varBtn.textContent = t("markdown.insertVar");
  varBtn.title = t("markdown.insertVarTitle");
  varBtn.setAttribute("aria-haspopup", "menu");
  varBtn.setAttribute("aria-expanded", "false");

  const varMenu = document.createElement("div");
  varMenu.className = "md-var-menu";
  varMenu.setAttribute("role", "menu");
  varMenu.hidden = true;

  varPicker.append(varBtn, varMenu);

  // 变量引用状态提示
  const varStatus = document.createElement("span");
  varStatus.className = "md-var-status";
  varStatus.hidden = true;

  const spacer = document.createElement("span");
  spacer.className = "spacer";

  // 复制展开后的最终结果
  const copyBtn = document.createElement("button");
  copyBtn.type = "button";
  copyBtn.className = "copy-btn";
  copyBtn.textContent = t("markdown.copyResult");
  copyBtn.title = t("markdown.copyResultTitle");

  toolbar.append(modeSeg, varPicker, varStatus, spacer, copyBtn);

  // ---- 主舞台（编辑区 + 最终结果预览区） ----
  const stage = document.createElement("div");
  stage.className = "md-stage";

  const box = document.createElement("div");
  box.className = "md-editor";

  const previewPane = document.createElement("div");
  previewPane.className = "md-preview";
  previewPane.hidden = true;

  stage.append(box, previewPane);
  host.append(toolbar, stage);

  let mode: MarkdownViewMode = "edit";
  let instance: VditorInstance | null = null;
  let creating = false;
  let disposed = false;
  let applying = false;
  let errorBox: HTMLElement | null = null;
  let lastSource = get();
  let menuOpen = false;
  let copyFlashTimer: ReturnType<typeof setTimeout> | null = null;
  let copyFlashLabel: string | null = null;

  // 每次创建换一个 token：超时、销毁、语言重建都让它作废。Vditor 的 after() 与
  // watchdog 都是异步的，迟到的那些只能凭 token + disposed 判断自己还该不该动
  // 界面——旧实例既不能复活，也不能把新实例盖掉。
  let token = 0;
  // 最近一次真正建过实例的 token。Vditor 的 destroy() 会把「构造它的那个元素」
  // 的 innerHTML 还原，盒子已经交给更新的实例时再去 destroy 旧实例会把它删掉。
  let builtToken = 0;

  // 预览渲染竞态令牌与缓存
  let previewToken = 0;
  let previewDirty = true;
  let previewTimer: ReturnType<typeof setTimeout> | null = null;
  let lastPreviewKey = "";

  const valid = (mine: number): boolean => !disposed && mine === token;

  const clearPreviewTimer = (): void => {
    if (previewTimer === null) return;
    clearTimeout(previewTimer);
    previewTimer = null;
  };

  const closeVarMenu = (): void => {
    if (!menuOpen) return;
    menuOpen = false;
    varMenu.hidden = true;
    varBtn.setAttribute("aria-expanded", "false");
  };

  const isSelectionInEditor = (vditor: VditorInstance): boolean => {
    const modeNow = vditor.getCurrentMode();
    if (modeNow === "sv") {
      return document.activeElement === vditor.vditor.sv?.element;
    }
    const selection = window.getSelection();
    const el = modeNow === "ir" ? vditor.vditor.ir?.element : vditor.vditor.wysiwyg?.element;
    if (!selection || selection.rangeCount === 0 || !el) return false;
    const node = selection.getRangeAt(0).startContainer;
    return el === node || el.contains(node);
  };

  const insertVarToken = (name: string): void => {
    const placeholder = `{{${name}}}`;
    if (instance === null) {
      set(`${get()}${placeholder}`);
      lastSource = get();
      closeVarMenu();
      syncStatus();
      if (mode !== "edit" && !host.hidden) void renderFinalPreview(false);
      else previewDirty = true;
      return;
    }
    if (!isSelectionInEditor(instance)) {
      instance.focus();
    }
    // sv 模式按纯文本粘贴；ir/wysiwyg 模式内部用 template.innerHTML 解析，先做转义。
    const payload = instance.getCurrentMode() === "sv" ? placeholder : escapeHTML(placeholder);
    instance.insertValue(payload, true);
    const nextValue = instance.getValue();
    if (nextValue !== get()) {
      lastSource = nextValue;
      set(nextValue);
    }
    closeVarMenu();
    syncStatus();
    if (mode === "split" && !host.hidden) void renderFinalPreview(false);
  };

  const renderVarMenu = (): void => {
    varMenu.textContent = "";
    const entries = Object.entries(vars.get());
    if (entries.length === 0) {
      const empty = document.createElement("div");
      empty.className = "md-var-empty";
      empty.textContent = t("markdown.noVars");
      varMenu.append(empty);
      return;
    }
    for (const [name, value] of entries) {
      const item = document.createElement("button");
      item.type = "button";
      item.className = "md-var-item";
      item.setAttribute("role", "menuitem");

      const nameEl = document.createElement("span");
      nameEl.className = "md-var-item-name";
      nameEl.textContent = `{{${name}}}`;

      const valEl = document.createElement("span");
      valEl.className = "md-var-item-val";
      valEl.textContent = previewValueText(value);
      valEl.title = value;

      item.append(nameEl, valEl);
      // mousedown 阻止默认行为，避免点击菜单项时 Vditor 丢失选区。
      item.addEventListener("mousedown", (event) => {
        event.preventDefault();
      });
      item.addEventListener("click", () => {
        insertVarToken(name);
      });
      varMenu.append(item);
    }
  };

  varBtn.addEventListener("mousedown", (event) => {
    event.preventDefault();
  });

  varBtn.addEventListener("click", () => {
    if (menuOpen) {
      closeVarMenu();
      return;
    }
    renderVarMenu();
    menuOpen = true;
    varMenu.hidden = false;
    varBtn.setAttribute("aria-expanded", "true");
  });

  const onDocPointerDown = (event: PointerEvent): void => {
    if (!menuOpen) return;
    const target = event.target;
    if (target instanceof Node && varPicker.contains(target)) return;
    closeVarMenu();
  };

  const onDocKeyDown = (event: KeyboardEvent): void => {
    if (menuOpen && event.key === "Escape") {
      event.stopPropagation();
      closeVarMenu();
    }
  };

  document.addEventListener("pointerdown", onDocPointerDown);
  document.addEventListener("keydown", onDocKeyDown);

  copyBtn.addEventListener("click", () => {
    const expanded = expandVars(get(), vars.get());
    void copyText(expanded).then((ok) => {
      if (disposed || !copyBtn.isConnected) return;
      if (copyFlashTimer !== null) clearTimeout(copyFlashTimer);
      copyFlashLabel = ok ? t("common.copied") : t("common.copyFailed");
      copyBtn.textContent = copyFlashLabel;
      copyFlashTimer = setTimeout(() => {
        copyFlashTimer = null;
        copyFlashLabel = null;
        if (!disposed && copyBtn.isConnected) copyBtn.textContent = t("markdown.copyResult");
      }, COPY_FLASH_MS);
    });
  });

  const syncToolbarText = (): void => {
    for (const item of VIEW_MODES) {
      const btn = modeButtons.get(item.value);
      if (btn) btn.textContent = t(item.labelKey);
    }
    varBtn.textContent = t("markdown.insertVar");
    varBtn.title = t("markdown.insertVarTitle");
    copyBtn.textContent = copyFlashLabel ?? t("markdown.copyResult");
    copyBtn.title = t("markdown.copyResultTitle");
    if (menuOpen) renderVarMenu();
  };

  const syncStatus = (): void => {
    const source = get();
    const { resolved, missing } = inspectVarRefs(source, vars.get());
    const total = resolved.length + missing.length;
    if (total === 0) {
      varStatus.hidden = true;
      varStatus.textContent = "";
      varStatus.title = "";
      varStatus.classList.remove("has-missing");
    } else if (missing.length === 0) {
      varStatus.hidden = false;
      varStatus.classList.remove("has-missing");
      varStatus.textContent = t("markdown.varsResolved", { resolved: String(resolved.length) });
      varStatus.title = "";
    } else {
      varStatus.hidden = false;
      varStatus.classList.add("has-missing");
      varStatus.textContent = t("markdown.varsPartial", {
        resolved: String(resolved.length),
        total: String(total),
        missing: String(missing.length),
      });
      varStatus.title = t("markdown.varsMissingTitle", {
        names: missing.join(t("common.listSeparator")),
      });
    }
    copyBtn.disabled = source.trim() === "";
  };

  const syncModeUI = (): void => {
    for (const [value, btn] of modeButtons) {
      btn.classList.toggle("active", value === mode);
    }
    varPicker.hidden = mode === "preview";
    if (mode === "preview") closeVarMenu();
    box.hidden = mode === "preview" || errorBox !== null;
    previewPane.hidden = mode === "edit";
    stage.dataset.mode = mode;
  };

  const previewKey = (expanded: string): string =>
    `${contentTheme()}\u0000${codeTheme()}\u0000${getLang()}\u0000${expanded}`;

  const showPreviewError = (error: unknown): void => {
    const detail = error instanceof Error ? error.message : String(error);
    console.error("[markdownEditor] Markdown 预览渲染失败", error);
    const panel = document.createElement("div");
    panel.className = "editor-error";
    const text = document.createElement("p");
    text.className = "editor-error-text";
    text.textContent = t("editor.loadFailed", { error: detail });
    const retry = document.createElement("button");
    retry.type = "button";
    retry.className = "editor-error-retry";
    retry.textContent = t("editor.retry");
    retry.addEventListener("click", () => {
      void renderFinalPreview(false);
    });
    panel.append(text, retry);
    previewPane.replaceChildren(panel);
  };

  const isEditMode = (): boolean => mode === "edit";

  const renderFinalPreview = async (resetScroll: boolean): Promise<void> => {
    clearPreviewTimer();
    const mine = (previewToken += 1);
    const expanded = expandVars(get(), vars.get());
    const key = previewKey(expanded);

    if (expanded.trim() === "") {
      previewDirty = false;
      lastPreviewKey = key;
      const empty = document.createElement("div");
      empty.className = "md-preview-empty";
      empty.textContent = t("markdown.previewEmpty");
      previewPane.replaceChildren(empty);
      if (resetScroll) previewPane.scrollTop = 0;
      return;
    }

    try {
      const module = await loadVditor();
      if (disposed || mine !== previewToken || isEditMode()) return;

      // 每次创建全新容器节点：避免 Vditor.preview 重复向同一个元素绑定 click 监听器。
      const body = document.createElement("div");
      body.className = "md-preview-body";
      await module.default.preview(body, expanded, {
        mode: contentTheme(),
        cdn: "vditor",
        lang: VDITOR_LANGS[getLang()],
        theme: {
          current: contentTheme(),
          path: "vditor/dist/css/content-theme",
        },
        hljs: {
          enable: true,
          style: codeTheme(),
        },
        markdown: {
          inlineMath: false,
          mathBlockPreview: false,
          sanitize: true,
        },
        speech: { enable: false },
        render: { media: { enable: false } },
      });
      if (disposed || mine !== previewToken || isEditMode()) return;

      const prevScroll = previewPane.scrollTop;
      previewPane.replaceChildren(body);
      previewPane.scrollTop = resetScroll ? 0 : prevScroll;
      previewDirty = false;
      lastPreviewKey = key;
    } catch (error: unknown) {
      if (disposed || mine !== previewToken || isEditMode()) return;
      previewDirty = true;
      showPreviewError(error);
    }
  };

  const schedulePreviewRender = (resetScroll = false): void => {
    clearPreviewTimer();
    previewTimer = setTimeout(() => {
      previewTimer = null;
      if (disposed || mode === "edit" || host.hidden) return;
      void renderFinalPreview(resetScroll);
    }, PREVIEW_DEBOUNCE_MS);
  };

  // 外层委托点击拦截：避免预览区 <a> 导航导致 webview 整页跳转，且只允许 http(s) 外部打开。
  previewPane.addEventListener("click", (event) => {
    const target = event.target;
    if (!(target instanceof Element)) return;

    const anchor = target.closest("a");
    if (anchor !== null && previewPane.contains(anchor)) {
      event.preventDefault();
      const href = anchor.getAttribute("href") ?? "";
      if (href.startsWith("#")) {
        const id = decodeURIComponent(href.slice(1));
        if (id !== "") {
          const dest = previewPane.querySelector(`[id="${CSS.escape(id)}"]`);
          dest?.scrollIntoView();
        }
        return;
      }
      if (/^https?:\/\//i.test(href)) {
        if (isMyGo()) {
          void AppService.openURL(href).catch(() => {
            // 外部打开失败不影响当前预览。
          });
        } else {
          window.open(href, "_blank", "noopener,noreferrer");
        }
      }
      return;
    }

    const img = target.closest("img");
    if (img instanceof HTMLImageElement && previewPane.contains(img) && loadedVditor !== null) {
      loadedVditor.previewImage(img, VDITOR_LANGS[getLang()], editorTheme());
    }
  });

  const setMode = (next: MarkdownViewMode): void => {
    if (mode === next) return;
    mode = next;
    syncModeUI();
    if (mode !== "preview") {
      create();
    }
    if (mode !== "edit" && !host.hidden) {
      void renderFinalPreview(false);
    } else if (mode === "edit") {
      clearPreviewTimer();
    }
  };

  const clearError = (): void => {
    errorBox?.remove();
    errorBox = null;
    box.hidden = mode === "preview";
  };

  // 加载或初始化失败时把原因摆在宿主里，而不是吞掉：一条简洁消息 + 「重试」按钮，
  // 完整错误照旧打到控制台。
  const showError = (error: unknown): void => {
    const detail = error instanceof Error ? error.message : String(error);
    console.error("[markdownEditor] Vditor 加载失败", error);
    clearError();
    box.hidden = true;
    const panel = document.createElement("div");
    panel.className = "editor-error";
    const text = document.createElement("p");
    text.className = "editor-error-text";
    text.textContent = t("editor.loadFailed", { error: detail });
    const retry = document.createElement("button");
    retry.type = "button";
    retry.className = "editor-error-retry";
    retry.textContent = t("editor.retry");
    retry.addEventListener("click", () => {
      clearError();
      create();
    });
    panel.append(text, retry);
    stage.prepend(panel);
    errorBox = panel;
  };

  // 收拾一个迟到的实例：只在盒子还归这次创建时才 destroy（见 builtToken）。
  const discard = (vditor: VditorInstance): void => {
    try {
      vditor.destroy();
    } catch {
      // 盒子可能已经被清空过；收拾不掉也不影响新实例。
    }
  };

  // 让当前这次创建作废，放开 creating，好让需要的调用方重来一次。
  const invalidate = (): void => {
    token += 1;
    clearWatchdog();
    creating = false;
    box.textContent = "";
  };

  const build = (Vditor: VditorModule["default"], mine: number): void => {
    // 语言在构造时定死：取此刻的语言，after() 里再看它有没有变。
    const buildLang = getLang();
    // cdn 指向 public/vditor（scripts/prepare-vditor.mjs 同步，dev 与打包同一份），
    // 离线也能加载高亮/i18n/lute 等按需资源。数学公式资源未随包分发，关掉免得去拉。
    // 工具栏在默认的基础上删掉三个：upload（未配上传地址，点了只会报错/卡上传态）、
    // record（录音走 getUserMedia，桌面端没接权限处理会挂起）、export（导出 HTML 与
    // 工作区文档的定位不合，且一样触发下载流程）。
    const vditor = new Vditor(box, {
      mode: "ir",
      lang: VDITOR_LANGS[buildLang],
      cdn: "vditor",
      theme: editorTheme(),
      height: "100%",
      placeholder: t("markdown.placeholder"),
      cache: { enable: false }, // 内容的持久化归 state.ts 管，Vditor 的 localStorage 缓存只会捣乱
      hint: {
        delay: 100,
        extend: [
          {
            key: "{{",
            hint(query: string) {
              const lower = query.toLowerCase();
              const matches: { html: string; value: string }[] = [];
              for (const [name, value] of Object.entries(vars.get())) {
                if (lower !== "" && !name.toLowerCase().includes(lower)) continue;
                const valPreview = escapeHTML(previewValueText(value));
                matches.push({
                  html: `<span class="md-hint-item"><span class="md-hint-name">${escapeHTML(name)}</span><span class="md-hint-val">${valPreview}</span></span>`,
                  value: `{{${name}}}`,
                });
                if (matches.length >= HINT_LIMIT) break;
              }
              return matches;
            },
          },
        ],
      },
      toolbar: [
        "emoji",
        "headings",
        "bold",
        "italic",
        "strike",
        "link",
        "|",
        "list",
        "ordered-list",
        "check",
        "outdent",
        "indent",
        "|",
        "quote",
        "line",
        "code",
        "inline-code",
        "insert-before",
        "insert-after",
        "|",
        "table",
        "|",
        "undo",
        "redo",
        "|",
        "fullscreen",
        "edit-mode",
        {
          name: "more",
          toolbar: ["both", "code-theme", "content-theme", "outline", "preview", "devtools", "info", "help"],
        },
      ],
      preview: {
        theme: { current: contentTheme() },
        hljs: { enable: true, style: codeTheme() },
        markdown: { inlineMath: false, mathBlockPreview: false },
      },
      input(value) {
        if (applying) return;
        lastSource = value;
        if (value !== get()) set(value);
        syncStatus();
        if (mode === "split" && !host.hidden) {
          schedulePreviewRender(false);
        } else {
          previewDirty = true;
        }
      },
      after() {
        // 这次创建已经作废（超时、销毁、语言重建）：绝不写进 instance、也绝不
        // 碰盒子里新实例的内容。
        if (!valid(mine)) {
          // 盒子已经有更新的实例时连 destroy 都不能做：Vditor 的 destroy 会把
          // 「构造它的那个元素」的 innerHTML 还原，等于删掉新实例的 DOM。
          if (builtToken === mine) discard(vditor);
          return;
        }
        if (buildLang !== getLang()) {
          // 初始化期间界面语言又换了：这个实例起来就是旧语言，丢掉按新语言重建。
          discard(vditor);
          invalidate();
          create();
          return;
        }
        clearWatchdog();
        // 包装 Md2HTML，使 Vditor 内置的 sv 分屏预览与「更多 → 预览」也展开 {{var}}。
        const lute = vditor.vditor.lute;
        const rawMd2HTML = lute.Md2HTML.bind(lute);
        lute.Md2HTML = (md: string) => rawMd2HTML(expandVars(md, vars.get()));

        instance = vditor;
        creating = false;
        clearError();
        vditor.setTheme(editorTheme(), contentTheme(), codeTheme());
        applying = true;
        try {
          const initial = get();
          lastSource = initial;
          vditor.setValue(initial);
          vditor.clearStack();
        } finally {
          applying = false;
        }
        syncStatus();
      },
    });
    builtToken = mine;
    // 构造是同步的，初始化（加载 lute 等）异步，完成后进 ir 编辑态；
    // 加载期间盒子保持空，内容在 after 里一次性灌入。
  };

  // Vditor 只会在成功时回调 after()：lute 迟迟加载不出来时实例既没就绪也不会报错，
  // 所以留一个兜底——超时就清空盒子并放开 creating，下次切回文档条目可以重建。
  const CREATE_TIMEOUT_MS = 20_000;
  let watchdog: ReturnType<typeof setTimeout> | null = null;

  const clearWatchdog = (): void => {
    if (watchdog === null) return;
    clearTimeout(watchdog);
    watchdog = null;
  };

  const create = (): void => {
    if (instance !== null || creating || disposed || mode === "preview") return;
    creating = true;
    token += 1;
    const mine = token;
    void loadVditor()
      .then((module) => {
        if (!valid(mine) || mode === "preview") {
          if (valid(mine)) creating = false;
          return;
        }
        watchdog = setTimeout(() => {
          watchdog = null;
          if (!valid(mine)) return;
          // 超时：这次创建作废（迟到的 after 只收拾自己的实例），放开 creating
          // 好让下次切回重试；原因摆到界面上，别让用户对着空盒子等。
          invalidate();
          showError(new Error(t("editor.loadTimeout")));
        }, CREATE_TIMEOUT_MS);
        build(module.default, mine);
      })
      .catch((error: unknown) => {
        // 加载或初始化失败：放开 creating，把原因摆出来（点重试或切走再回来都行）。
        if (!valid(mine)) return;
        invalidate();
        showError(error);
      });
  };

  const sync = (): void => {
    const next = get();
    const changed = next !== lastSource;
    lastSource = next;

    if (instance !== null && !applying && instance.getValue() !== next) {
      // 载入别的条目/工作区：整篇替换，顺带清掉上一篇的撤销栈。
      applying = true;
      try {
        instance.setValue(next);
        instance.clearStack();
      } finally {
        applying = false;
      }
    }

    syncStatus();
    if (!changed) return;

    if (mode !== "edit" && !host.hidden) {
      void renderFinalPreview(true);
    } else {
      previewDirty = true;
    }
  };

  const onVarsChange = (): void => {
    syncStatus();
    if (menuOpen) renderVarMenu();
    if (instance !== null && instance.vditor.preview?.element.style.display !== "none") {
      instance.renderPreview();
    }
    if (mode !== "edit" && !host.hidden) {
      void renderFinalPreview(false);
    } else {
      previewDirty = true;
    }
  };

  const unsubscribeContent = subscribe(sync);
  const unsubscribeVars = vars.subscribe(onVarsChange);

  const unsubscribeTheme = onThemeChange(() => {
    instance?.setTheme(editorTheme(), contentTheme(), codeTheme());
    if (mode !== "edit" && !host.hidden) {
      void renderFinalPreview(false);
    } else {
      previewDirty = true;
    }
  });

  // Vditor 的语言在初始化时定死，切换界面语言只能重建（lute 等脚本已加载，重建很快）。
  // 预览态下不立刻在 display:none 的盒子里重建，留待切回 edit/split 再建。
  const unsubscribeLang = onLangChange(() => {
    syncToolbarText();
    syncStatus();
    if (instance !== null) {
      instance.destroy();
      instance = null;
      if (!host.hidden && mode !== "preview") create();
    }
    if (mode !== "edit" && !host.hidden) {
      void renderFinalPreview(false);
    } else {
      previewDirty = true;
    }
  });

  syncModeUI();
  syncStatus();

  return {
    ensure() {
      syncStatus();
      if (mode !== "preview") create();
      if (mode !== "edit") {
        const expanded = expandVars(get(), vars.get());
        if (previewDirty || previewPane.childElementCount === 0 || lastPreviewKey !== previewKey(expanded)) {
          void renderFinalPreview(false);
        }
      }
    },
    dispose() {
      disposed = true;
      token += 1; // 迟到的 after/watchdog 一律作废
      previewToken += 1;
      clearWatchdog();
      clearPreviewTimer();
      if (copyFlashTimer !== null) {
        clearTimeout(copyFlashTimer);
        copyFlashTimer = null;
      }
      creating = false;
      clearError();
      document.removeEventListener("pointerdown", onDocPointerDown);
      document.removeEventListener("keydown", onDocKeyDown);
      unsubscribeContent();
      unsubscribeVars();
      unsubscribeTheme();
      unsubscribeLang();
      instance?.destroy();
      instance = null;
      host.textContent = "";
    },
  };
}
