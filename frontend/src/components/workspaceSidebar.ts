import { onLangChange, t } from "../i18n";
import {
  METHODS,
  emptyRow,
  getImportSummary,
  getVars,
  getWorkspace,
  getWorkspaceGeneration,
  setVars,
  subscribe,
  subscribeVars,
  type KVRow,
  type Method,
  type RequestKind,
} from "../state";
import type { SavedFolder, SavedRequest } from "../mygo";
import { mountKVTable } from "./kvTable";

export interface WorkspaceHandlers {
  open: () => void;
  save: () => void;
  saveAs: () => void;
  /** 新建一个空工作区（脏时会先走未保存守卫）。 */
  newWorkspace: () => void;
  newRequest: (kind: RequestKind) => void;
  load: (id: string) => void;
  remove: (id: string) => void;
  rename: (id: string, name: string) => void;
  /** 新建文件夹；parentId 为 null = 根目录。 */
  addFolder: (parentId: string | null) => void;
  removeFolder: (id: string) => void;
  renameFolder: (id: string, name: string) => void;
  /** 把请求移动到文件夹末尾；folderId 为 null = 移回根目录。 */
  moveRequest: (requestId: string, folderId: string | null) => void;
  renameWorkspace: (name: string) => void;
  /** 打开设置页（左下角齿轮）。 */
  openSettings: () => void;
  /** 选一个 tlsdump JSONL 文件并并入当前工作区。 */
  importJSONL: () => void;
}

const METHOD_CLASSES: Record<Method, string> = {
  GET: "m-get",
  POST: "m-post",
  PUT: "m-put",
  PATCH: "m-patch",
  DELETE: "m-delete",
  HEAD: "m-head",
  OPTIONS: "m-options",
};

const UNTITLED_REQUEST = "sidebar.untitledRequest";
const UNTITLED_FOLDER = "sidebar.untitledFolder";

const NEW_OPTIONS: { kind: RequestKind; labelKey: string }[] = [
  { kind: "http", labelKey: "sidebar.newHttp" },
  { kind: "websocket", labelKey: "sidebar.newWebSocket" },
  { kind: "socketio", labelKey: "sidebar.newSocketIO" },
  { kind: "tcp", labelKey: "sidebar.newTcp" },
  { kind: "grpc", labelKey: "sidebar.newGrpc" },
  { kind: "composer", labelKey: "sidebar.newComposer" },
  { kind: "markdown", labelKey: "sidebar.newMarkdown" },
];

/** 连接类请求在列表里的类型徽标；HTTP 用方法名，见 entryRow。 */
const SOCKET_BADGES: Record<string, { className: string; text: string }> = {
  websocket: { className: "m-badge m-ws", text: "WS" },
  socketio: { className: "m-badge m-sio", text: "IO" },
  tcp: { className: "m-badge m-tcp", text: "TCP" },
  grpc: { className: "m-badge m-rpc", text: "RPC" },
  composer: { className: "m-badge m-cmp", text: "CMP" },
  markdown: { className: "m-badge m-md", text: "MD" },
};

function methodClass(method: string): string {
  const known = METHODS.find((name) => name === method);
  return known === undefined ? "" : METHOD_CLASSES[known];
}

function displayOf(entry: SavedRequest): string {
  if (entry.name.trim() !== "") return entry.name;
  // 空名按当前语言回显：请求「未命名请求」，文档类条目按 kind 给默认名
  // （数据里存空串，与工作区名的约定一致，换语言不会把旧译名写成用户数据）。
  if (entry.kind === "markdown") return t("sidebar.untitledMarkdown");
  if (entry.kind === "composer") return t("sidebar.untitledComposer");
  return t(UNTITLED_REQUEST);
}

function displayFolder(folder: SavedFolder): string {
  return folder.name.trim() === "" ? t(UNTITLED_FOLDER) : folder.name;
}

export function mountWorkspaceSidebar(host: HTMLElement, handlers: WorkspaceHandlers): () => void {
  host.textContent = "";

  let editing = false;
  let editingGeneration = -1;
  let cancelRename: (() => void) | null = null;
  let lastStructure = "";
  let lastCurrent: string | null = null;
  let menuRoot: HTMLElement | null = null;
  let varsCollapsed = false;
  let disposeVars: (() => void) | null = null;
  // 正在被拖动的请求 id：HTML5 DnD 在 dragover 里读不到 payload，只能自己记。
  let dragging: string | null = null;
  // 折叠状态是组件内的：只活到这次会话，不随工作区落盘。
  const collapsed = new Set<string>();
  // 行 -> 内容容器，折叠时直接改 hidden，不重画整棵树（免得丢滚动位置）。
  const folderBodies = new Map<string, { body: HTMLElement; toggle: HTMLElement }>();

  // 拖入 .band 由 mygo 原生拖放拿路径（main.ts 订阅 onFileDrop），这里只把
  // 虚线框高亮当作视觉反馈，不再消费 drop 事件。拖动列表里的请求行是页面内的
  // 拖放，不走原生层，别把它也画成「要打开文件」。
  const highlight = (event: DragEvent): void => {
    if (dragging !== null) return;
    event.preventDefault();
    host.classList.add("ws-drop");
  };
  host.addEventListener("dragenter", highlight);
  host.addEventListener("dragover", highlight);
  host.addEventListener("dragleave", (event) => {
    if (event.relatedTarget instanceof Node && host.contains(event.relatedTarget)) return;
    host.classList.remove("ws-drop");
  });
  host.addEventListener("drop", () => host.classList.remove("ws-drop"));

  const rowsFromVars = (source: Record<string, string>): KVRow[] =>
    Object.entries(source).map(([key, value]) => ({
      key,
      value,
      description: "",
      enabled: true,
    }));

  const recordFromRows = (rows: readonly KVRow[]): Record<string, string> => {
    const next: Record<string, string> = {};
    for (const row of rows) {
      const key = row.key.trim();
      if (key === "") continue;
      next[key] = row.value;
    }
    return next;
  };

  const sameRecord = (left: Record<string, string>, right: Record<string, string>): boolean => {
    const keys = Object.keys(left);
    if (keys.length !== Object.keys(right).length) return false;
    return keys.every((key) => left[key] === right[key]);
  };

  // 变量表：kvTable 编辑的是行数组，提交时折叠成 Record 写进 vars store；
  // 脚本写回的变量（setVars）会让行数组换一份，表格随之重建。
  const mountVarsEditor = (host: HTMLElement): () => void => {
    let rows = rowsFromVars(getVars());

    const commit = (): void => setVars(recordFromRows(rows));

    const apply = (): void => {
      const incoming = getVars();
      // 本表自己写入的记录与 rows 一致：不重建，避免打断正在输入的单元格。
      if (sameRecord(incoming, recordFromRows(rows))) return;
      rows = rowsFromVars(incoming);
    };

    const unsubscribe = subscribeVars(apply);

    const disposeTable = mountKVTable(host, {
      rows: () => rows,
      append: () => {
        rows = [...rows, emptyRow()];
        commit();
      },
      remove: (index) => {
        rows = rows.filter((_, position) => position !== index);
        commit();
      },
      addLabel: () => t("sidebar.addVar"),
      withEnabled: false,
      withDescription: false,
      hint: () => t("sidebar.varsHint"),
      commit,
      subscribe: subscribeVars,
    });

    return () => {
      unsubscribe();
      disposeTable();
    };
  };

  const varsSection = (): HTMLElement => {
    const section = document.createElement("div");
    section.className = "ws-vars";

    const header = document.createElement("button");
    header.type = "button";
    header.className = "ws-section";
    header.setAttribute("aria-expanded", varsCollapsed ? "false" : "true");
    const label = document.createElement("span");
    label.textContent = t("sidebar.vars");
    const chevron = document.createElement("span");
    chevron.className = "chevron";
    chevron.textContent = "▾";
    header.append(label, chevron);

    const body = document.createElement("div");
    body.className = "ws-vars-body";
    body.hidden = varsCollapsed;

    header.addEventListener("click", () => {
      varsCollapsed = !varsCollapsed;
      body.hidden = varsCollapsed;
      header.setAttribute("aria-expanded", varsCollapsed ? "false" : "true");
    });

    disposeVars?.();
    disposeVars = mountVarsEditor(body);

    section.append(header, body);
    return section;
  };

  const closeMenu = (): void => {
    const menu = menuRoot?.querySelector<HTMLElement>(".ws-new-menu");
    if (menu !== null && menu !== undefined) menu.hidden = true;
    menuRoot?.querySelector<HTMLElement>(".ws-new")?.setAttribute("aria-expanded", "false");
  };

  const onDocumentClick = (event: MouseEvent): void => {
    if (!(event.target instanceof Node)) return;
    if (menuRoot !== null && menuRoot.contains(event.target)) return;
    closeMenu();
  };

  const onDocumentKey = (event: KeyboardEvent): void => {
    if (event.key === "Escape") closeMenu();
  };

  document.addEventListener("click", onDocumentClick);
  document.addEventListener("keydown", onDocumentKey);

  const structure = (): string => {
    const state = getWorkspace();
    return JSON.stringify([
      state.path,
      state.entries.map((entry) => [entry.id, entry.kind, entry.method]),
      // 树本身：文件夹的归属与顺序变了就要重画（名字不进来，行内改名不重画）。
      state.folders.map((folder) => [folder.id, folder.parentId, folder.requests]),
      getImportSummary(),
    ]);
  };

  const liveEntry = (id: string): SavedRequest | undefined =>
    getWorkspace().entries.find((entry) => entry.id === id);

  const liveFolder = (id: string): SavedFolder | undefined =>
    getWorkspace().folders.find((folder) => folder.id === id);

  // 同级顺序 = folders 数组里的先后（后端保证 parentId 都有落脚点）。
  const childrenOf = (parentId: string): SavedFolder[] =>
    getWorkspace().folders.filter((folder) => folder.parentId === parentId);

  const toggleFolder = (id: string): void => {
    if (collapsed.has(id)) collapsed.delete(id);
    else collapsed.add(id);
    const node = folderBodies.get(id);
    if (node === undefined) return;
    const folded = collapsed.has(id);
    node.body.hidden = folded;
    node.toggle.textContent = folded ? "▸" : "▾";
    node.toggle.setAttribute("aria-expanded", folded ? "false" : "true");
  };

  const beginRename = (anchor: HTMLElement, value: string, apply: (name: string) => void): void => {
    if (editing) return;
    editing = true;
    const startGen = getWorkspaceGeneration();
    editingGeneration = startGen;
    const input = document.createElement("input");
    input.type = "text";
    input.className = "ws-edit";
    input.value = value;
    input.spellcheck = false;
    input.autocomplete = "off";
    anchor.replaceWith(input);
    input.focus();
    input.select();

    let done = false;
    const finish = (commit: boolean): void => {
      if (done) return;
      done = true;
      editing = false;
      cancelRename = null;
      const sameWorkspace = getWorkspaceGeneration() === startGen;
      const next = input.value.trim();
      const accepted = sameWorkspace && commit && next !== "";
      // Restore the label in place: redrawing here would take the button under
      // the pointer away before its click lands.
      anchor.textContent = accepted ? next : value;
      input.replaceWith(anchor);
      if (accepted && next !== value) apply(next);
      else sync();
    };
    cancelRename = () => finish(false);

    input.addEventListener("keydown", (event) => {
      if (event.key === "Enter") {
        event.preventDefault();
        finish(true);
      } else if (event.key === "Escape") {
        event.preventDefault();
        finish(false);
      }
    });
    input.addEventListener("blur", () => finish(true));
  };

  const entryRow = (entry: SavedRequest, currentId: string | null, depth: number): HTMLElement => {
    const row = document.createElement("div");
    row.className = entry.id === currentId ? "ws-entry active" : "ws-entry";
    row.dataset.id = entry.id;
    // 缩进与「是不是根目录的落点」都看这一层：0 = 平铺在根目录。
    row.dataset.depth = String(depth);
    row.style.setProperty("--ws-depth", String(depth));
    row.title = entry.url;
    row.draggable = true;
    row.addEventListener("click", () => {
      if (getWorkspace().currentId === entry.id) return;
      handlers.load(entry.id);
    });
    row.addEventListener("dragstart", (event) => {
      dragging = entry.id;
      row.classList.add("dragging");
      event.dataTransfer?.setData("text/plain", entry.id);
      if (event.dataTransfer !== null) event.dataTransfer.effectAllowed = "move";
    });
    row.addEventListener("dragend", () => {
      dragging = null;
      row.classList.remove("dragging");
      host.querySelectorAll(".drag-over").forEach((item) => item.classList.remove("drag-over"));
    });

    const badge = document.createElement("span");
    // 旧 .band 里 HTTP 条目的 kind 是空串：查不到就走下面的方法名分支。
    const socketBadge = SOCKET_BADGES[entry.kind];
    if (socketBadge !== undefined) {
      badge.className = socketBadge.className;
      badge.textContent = socketBadge.text;
    } else {
      badge.className = `m-badge ${methodClass(entry.method)}`.trim();
      badge.textContent = entry.method || "GET";
    }

    const name = document.createElement("span");
    name.className = "ws-entry-name";
    name.textContent = displayOf(entry);
    name.addEventListener("dblclick", (event) => {
      event.stopPropagation();
      const live = liveEntry(entry.id);
      if (live === undefined) return;
      beginRename(name, live.name, (next) => handlers.rename(entry.id, next));
    });

    const remove = document.createElement("button");
    remove.type = "button";
    remove.className = "ws-del";
    remove.textContent = "×";
    remove.title = t("sidebar.deleteRequest");
    remove.addEventListener("click", (event) => {
      event.stopPropagation();
      const live = liveEntry(entry.id);
      if (live !== undefined && window.confirm(t("sidebar.deleteConfirm", { name: displayOf(live) }))) {
        handlers.remove(entry.id);
      }
    });

    row.append(badge, name, remove);
    return row;
  };

  // 新建文件夹后直接进改名态：名字由用户当场给，取消就保留「新建文件夹」这个默认名。
  const createFolder = (parentId: string | null): void => {
    // 父级折叠着的话新行是看不见的，先展开它。
    if (parentId !== null) collapsed.delete(parentId);
    handlers.addFolder(parentId);
    // addFolder 把新文件夹追加到 folders 末尾，也就是它那一级的最后一行。
    const created = getWorkspace().folders.at(-1);
    if (created === undefined || created.parentId !== (parentId ?? "")) return;
    const target = host.querySelector<HTMLElement>(
      `.ws-folder[data-id="${CSS.escape(created.id)}"] .ws-folder-name`,
    );
    if (target === null) return;
    beginRename(target, created.name, (next) => handlers.renameFolder(created.id, next));
  };

  // 文件夹的落点：行本身和它的内容区空白都算。自己 stopPropagation，免得
  // 事件冒到列表根部被当成「移回根目录」。
  const wireFolderDrop = (target: HTMLElement, folderId: string, highlight: HTMLElement): void => {
    target.addEventListener("dragover", (event) => {
      if (dragging === null) return;
      event.preventDefault();
      event.stopPropagation();
      highlight.classList.add("drag-over");
    });
    target.addEventListener("dragleave", (event) => {
      if (event.relatedTarget instanceof Node && target.contains(event.relatedTarget)) return;
      highlight.classList.remove("drag-over");
    });
    target.addEventListener("drop", (event) => {
      if (dragging === null) return;
      event.preventDefault();
      event.stopPropagation();
      highlight.classList.remove("drag-over");
      const moved = dragging;
      dragging = null;
      handlers.moveRequest(moved, folderId);
    });
  };

  // 一个文件夹 = 一行 + 自己的内容容器；容器里放子文件夹（同样的行 + 容器）和请求。
  // 行与容器是扁平兄弟，缩进靠 --ws-depth，折叠就是给容器加 hidden。
  const folderNode = (folder: SavedFolder, depth: number, branch: HTMLElement): HTMLElement => {
    const body = document.createElement("div");
    body.className = "ws-folder-body";
    body.hidden = collapsed.has(folder.id);

    const row = document.createElement("div");
    row.className = "ws-folder";
    row.dataset.id = folder.id;
    row.dataset.depth = String(depth);
    row.style.setProperty("--ws-depth", String(depth));

    const toggle = document.createElement("button");
    toggle.type = "button";
    toggle.className = "ws-folder-toggle";
    const folded = collapsed.has(folder.id);
    toggle.textContent = folded ? "▸" : "▾";
    toggle.setAttribute("aria-expanded", folded ? "false" : "true");

    const name = document.createElement("span");
    name.className = "ws-folder-name";
    name.textContent = displayFolder(folder);
    name.addEventListener("dblclick", (event) => {
      event.stopPropagation();
      const live = liveFolder(folder.id);
      if (live === undefined) return;
      beginRename(name, live.name, (next) => handlers.renameFolder(folder.id, next));
    });

    const add = document.createElement("button");
    add.type = "button";
    add.className = "ws-folder-add";
    add.textContent = "＋";
    add.title = t("sidebar.newSubfolder");
    add.setAttribute("aria-label", t("sidebar.newSubfolder"));
    add.addEventListener("click", (event) => {
      event.stopPropagation();
      createFolder(folder.id);
    });

    const remove = document.createElement("button");
    remove.type = "button";
    remove.className = "ws-del";
    remove.textContent = "×";
    remove.title = t("sidebar.deleteFolder");
    remove.addEventListener("click", (event) => {
      event.stopPropagation();
      const live = liveFolder(folder.id);
      if (
        live !== undefined &&
        window.confirm(t("sidebar.deleteFolderConfirm", { name: displayFolder(live) }))
      ) {
        handlers.removeFolder(folder.id);
      }
    });

    // 整行点击折叠/展开（点在名字或行内改名输入框上不算：名字那里双击是改名）。
    row.addEventListener("click", (event) => {
      const target = event.target;
      if (target instanceof Element && target.closest(".ws-folder-name, .ws-edit") !== null) return;
      toggleFolder(folder.id);
    });

    // 拖进来的请求落到这个文件夹末尾：整行和它的内容区空白都算落点
    //（落在内容区里某条请求上，也是「放进这个文件夹」）。
    wireFolderDrop(row, folder.id, row);
    wireFolderDrop(body, folder.id, row);

    row.append(toggle, name, add, remove);
    folderBodies.set(folder.id, { body, toggle });
    branch.append(row, body);
    return body;
  };

  // 树：文件夹在前、请求在后，同一级都按顺序；根目录的请求就是没归任何文件夹的那些。
  const drawBranch = (branch: HTMLElement, parentId: string, depth: number, placed: Set<string>): void => {
    const state = getWorkspace();
    for (const folder of childrenOf(parentId)) {
      const body = folderNode(folder, depth, branch);
      drawBranch(body, folder.id, depth + 1, placed);
      for (const id of folder.requests) {
        const entry = state.entries.find((item) => item.id === id);
        if (entry !== undefined) body.append(entryRow(entry, state.currentId, depth + 1));
      }
    }
    if (parentId !== "") return;
    for (const entry of state.entries) {
      if (placed.has(entry.id)) continue;
      branch.append(entryRow(entry, state.currentId, 0));
    }
  };

  // 列表本身是根目录的落点。文件夹行/内容区自己的落点已经 stopPropagation，
  // 能冒到这里的只有列表空白和请求行——根目录的请求行当作根目录
  //（文件夹里的请求行由所属文件夹的内容区接住了）。
  const rootDropAllowed = (event: DragEvent): boolean => {
    const target = event.target instanceof Element ? event.target.closest(".ws-folder, .ws-folder-body") : null;
    return target === null;
  };

  const wireRootDrop = (list: HTMLElement): void => {
    list.addEventListener("dragover", (event) => {
      if (dragging === null || !rootDropAllowed(event)) return;
      event.preventDefault();
      list.classList.add("drag-over");
    });
    list.addEventListener("dragleave", (event) => {
      if (event.relatedTarget instanceof Node && list.contains(event.relatedTarget)) return;
      list.classList.remove("drag-over");
    });
    list.addEventListener("drop", (event) => {
      if (dragging === null || !rootDropAllowed(event)) return;
      event.preventDefault();
      list.classList.remove("drag-over");
      const moved = dragging;
      dragging = null;
      handlers.moveRequest(moved, null);
    });
  };

  const draw = (): void => {
    const state = getWorkspace();
    lastStructure = structure();
    lastCurrent = state.currentId;
    host.textContent = "";
    folderBodies.clear();

    const panel = document.createElement("div");
    panel.className = "ws-panel";

    const title = document.createElement("div");
    title.className = "ws-title";
    title.textContent = state.name.trim() === "" ? t("sidebar.untitledWorkspace") : state.name;
    title.title = state.path ?? t("sidebar.unsavedWorkspace");
    title.addEventListener("dblclick", () => beginRename(title, getWorkspace().name, handlers.renameWorkspace));

    const actions = document.createElement("div");
    actions.className = "ws-actions";
    // 五个按钮挤在 240px 的侧栏里：文案一律两字，全名放 title。
    for (const [labelKey, hintKey, run] of [
      ["sidebar.open", "sidebar.openTitle", handlers.open],
      ["sidebar.save", "sidebar.saveTitle", handlers.save],
      ["sidebar.saveAs", "sidebar.saveAsTitle", handlers.saveAs],
      ["sidebar.newWorkspace", "sidebar.newWorkspaceTitle", handlers.newWorkspace],
      ["sidebar.import", "sidebar.importTitle", handlers.importJSONL],
    ] as const) {
      const button = document.createElement("button");
      button.type = "button";
      button.className = "ws-btn";
      button.textContent = t(labelKey);
      button.title = t(hintKey);
      button.addEventListener("click", () => run());
      actions.append(button);
    }

    const create = document.createElement("div");
    create.className = "ws-create";
    const createButton = document.createElement("button");
    createButton.type = "button";
    createButton.className = "ws-new";
    createButton.textContent = t("sidebar.newRequest");
    createButton.setAttribute("aria-haspopup", "menu");
    createButton.setAttribute("aria-expanded", "false");

    const menu = document.createElement("div");
    menu.className = "ws-new-menu";
    menu.setAttribute("role", "menu");
    menu.hidden = true;
    for (const option of NEW_OPTIONS) {
      const item = document.createElement("button");
      item.type = "button";
      item.className = "ws-new-item";
      item.setAttribute("role", "menuitem");
      item.dataset.kind = option.kind;
      item.textContent = t(option.labelKey);
      item.addEventListener("click", () => {
        closeMenu();
        handlers.newRequest(option.kind);
      });
      menu.append(item);
    }
    // 文件夹和请求不是一类东西：隔一条线，免得点错。
    const separator = document.createElement("div");
    separator.className = "ws-new-sep";
    separator.setAttribute("role", "separator");
    const folderItem = document.createElement("button");
    folderItem.type = "button";
    folderItem.className = "ws-new-item";
    folderItem.setAttribute("role", "menuitem");
    folderItem.dataset.action = "newFolder";
    folderItem.textContent = t("sidebar.newFolder");
    folderItem.addEventListener("click", () => {
      closeMenu();
      createFolder(null);
    });
    menu.append(separator, folderItem);
    createButton.addEventListener("click", (event) => {
      event.stopPropagation();
      if (!menu.hidden) {
        closeMenu();
        return;
      }
      menu.hidden = false;
      createButton.setAttribute("aria-expanded", "true");
      menu.querySelector<HTMLButtonElement>(".ws-new-item")?.focus();
    });
    create.append(createButton, menu);
    menuRoot = create;

    panel.append(title, actions, create, varsSection());

    const summary = getImportSummary();
    if (summary !== null) {
      const box = document.createElement("div");
      box.className = "ws-notice";
      const head = document.createElement("div");
      head.textContent = t("sidebar.importSummary", {
        imported: String(summary.imported),
        skipped: String(summary.skipped),
        errors: String(summary.errors.length),
      });
      box.append(head);
      if (summary.errors.length > 0) {
        const detail = document.createElement("div");
        detail.className = "ws-notice-error";
        detail.textContent = summary.errors
          .map((item) => t("sidebar.importErrorLine", { line: String(item.line), reason: item.reason }))
          .join("\n");
        box.append(detail);
      }
      panel.append(box);
    }

    if (state.entries.length === 0 && state.folders.length === 0) {
      const empty = document.createElement("p");
      empty.className = "ws-empty";
      empty.textContent = t("sidebar.empty");
      panel.append(empty);
    } else {
      const list = document.createElement("div");
      list.className = "ws-list";
      wireRootDrop(list);
      // 折叠状态只留还存在的文件夹：换工作区后旧 id 自然被丢掉。
      for (const id of [...collapsed]) {
        if (!state.folders.some((folder) => folder.id === id)) collapsed.delete(id);
      }
      // 已经在某个文件夹里的请求不再在根目录出现（Go 侧已保证一个请求只归一处）。
      const placed = new Set<string>();
      for (const folder of state.folders) {
        for (const id of folder.requests) placed.add(id);
      }
      drawBranch(list, "", 0, placed);
      panel.append(list);
    }

    host.append(panel);

    // 左下角设置入口：不参与工作区结构比较，每次重绘一并重建。
    const footer = document.createElement("div");
    footer.className = "ws-footer";
    const gear = document.createElement("button");
    gear.type = "button";
    gear.className = "ws-settings";
    gear.title = t("common.settings");
    gear.setAttribute("aria-label", t("common.settings"));
    gear.dataset.i18nAttr = "title:common.settings;aria-label:common.settings";
    gear.innerHTML =
      '<svg viewBox="0 0 24 24" width="16" height="16" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><circle cx="12" cy="12" r="3"/><path d="M19.4 15a1.65 1.65 0 0 0 .33 1.82l.06.06a2 2 0 1 1-2.83 2.83l-.06-.06a1.65 1.65 0 0 0-1.82-.33 1.65 1.65 0 0 0-1 1.51V21a2 2 0 1 1-4 0v-.09A1.65 1.65 0 0 0 9 19.4a1.65 1.65 0 0 0-1.82.33l-.06.06a2 2 0 1 1-2.83-2.83l.06-.06a1.65 1.65 0 0 0 .33-1.82 1.65 1.65 0 0 0-1.51-1H3a2 2 0 1 1 0-4h.09A1.65 1.65 0 0 0 4.6 9a1.65 1.65 0 0 0-.33-1.82l-.06-.06a2 2 0 1 1 2.83-2.83l.06.06a1.65 1.65 0 0 0 1.82.33H9a1.65 1.65 0 0 0 1-1.51V3a2 2 0 1 1 4 0v.09a1.65 1.65 0 0 0 1 1.51 1.65 1.65 0 0 0 1.82-.33l.06-.06a2 2 0 1 1 2.83 2.83l-.06.06a1.65 1.65 0 0 0-.33 1.82V9a1.65 1.65 0 0 0 1.51 1H21a2 2 0 1 1 0 4h-.09a1.65 1.65 0 0 0-1.51 1z"/></svg>';
    gear.addEventListener("click", () => handlers.openSettings());
    footer.append(gear);
    host.append(footer);
  };

  const sync = (): void => {
    if (editing) {
      if (getWorkspaceGeneration() === editingGeneration) return;
      cancelRename?.();
      if (editing) return;
    }
    const state = getWorkspace();
    if (structure() !== lastStructure) {
      draw();
      return;
    }

    const title = host.querySelector<HTMLElement>(".ws-title");
    if (title !== null) {
      const name = state.name.trim() === "" ? t("sidebar.untitledWorkspace") : state.name;
      if (title.textContent !== name) title.textContent = name;
      const hint = state.path ?? t("sidebar.unsavedWorkspace");
      if (title.title !== hint) title.title = hint;
    }

    for (const row of host.querySelectorAll<HTMLElement>(".ws-entry")) {
      const entry = state.entries.find((item) => item.id === row.dataset.id);
      if (entry === undefined) continue;
      const name = row.querySelector<HTMLElement>(".ws-entry-name");
      const label = displayOf(entry);
      if (name !== null && name.textContent !== label) name.textContent = label;
      if (row.title !== entry.url) row.title = entry.url;
    }

    // 只改了名字的文件夹不重画：就地刷标签，别打断用户接着操作的那一行。
    for (const row of host.querySelectorAll<HTMLElement>(".ws-folder")) {
      const folder = liveFolder(row.dataset.id ?? "");
      if (folder === undefined) continue;
      const name = row.querySelector<HTMLElement>(".ws-folder-name");
      const label = displayFolder(folder);
      if (name !== null && name.textContent !== label) name.textContent = label;
    }

    if (state.currentId !== lastCurrent) {
      lastCurrent = state.currentId;
      for (const row of host.querySelectorAll<HTMLElement>(".ws-entry")) {
        row.classList.toggle("active", row.dataset.id === state.currentId);
      }
    }
  };

  // beginRename's finish runs after mount, when sync is defined.
  const unsubscribe = subscribe(sync);
  // 语言切换：整块侧栏重画（工作区名、请求名是用户数据，保持原样）。
  const unsubscribeLang = onLangChange(() => {
    if (!editing) draw();
  });

  draw();

  return () => {
    unsubscribe();
    unsubscribeLang();
    document.removeEventListener("click", onDocumentClick);
    document.removeEventListener("keydown", onDocumentKey);
    disposeVars?.();
    disposeVars = null;
    host.textContent = "";
  };
}
