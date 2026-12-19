import { Channel } from "mygo-runtime";
import { t } from "./i18n";
import type { KeyValue, SocketConnectParams, SocketEvent, SocketScriptReport } from "./mygo";
import { SocketService } from "./mygo";
import { requireScriptTrust } from "./scriptGate";
import {
  getRequest,
  getVars,
  setVars,
  updateResponse,
  wireValues,
  type RequestKind,
  type RequestState,
} from "./state";

export type SocketStatus = "idle" | "connecting" | "open" | "closed";

/** 脚本执行的阶段：预连接脚本、发送脚本、接收脚本。 */
export type ScriptPhase = "pre" | "send" | "receive";

export interface SocketLogEntry {
  id: string;
  at: number;
  /** send/receive 是收发消息；system 是连接状态、被后端拒绝的行与脚本输出。 */
  direction: "send" | "receive" | "system";
  payload: string;
  isBinary: boolean;
  /** Socket.IO 的事件名（收发 message 与 ack 回答都带）；ws/tcp 没有。 */
  event?: string;
  /** 这条 receive 是 Socket.IO 的 ack 回答（发送时勾了 Ack 才有）。 */
  isAck?: boolean;
  /** 系统行的着色：错误红、提示/日志灰、脚本警告橙、脚本测试通过绿。 */
  tone?: "error" | "muted" | "warn" | "pass";
  /** 脚本行的阶段徽标（预连接/发送/接收）；非脚本行为 undefined。 */
  phase?: ScriptPhase;
  /** 系统行的词典键与插值变量：存结构而不是成品文案，切语言后按当前语言显示。 */
  i18n?: { key: string; vars?: Record<string, string | number> };
}

// 连接建立时给「已连接」行用的类型名：用户认的是产品名，不是 kind 字面量。
// 键按 string 索引：SocketConnectParams.kind 是字符串，HTTP 用不到这里。
const KIND_LABEL: Record<string, string> = {
  websocket: "WebSocket",
  tcp: "TCP",
  socketio: "Socket.IO",
};

/** 日志行的显示文案：系统行按当前语言现取，收发消息是用户数据。 */
export function logText(entry: SocketLogEntry): string {
  return entry.i18n === undefined ? entry.payload : t(entry.i18n.key, entry.i18n.vars);
}

export interface SocketSession {
  connId: string | null;
  kind: RequestKind;
  /** 建立连接时编辑器里的地址，断开时凭它判断编辑器是否已经换了一条请求。 */
  url: string;
  /** 发起连接的编辑器对象：换条目/载入工作区之后迟到的错误与事件凭它隔离。 */
  editor: RequestState | null;
  status: SocketStatus;
  log: SocketLogEntry[];
  handshakeHeaders: KeyValue[] | null;
  protocol: string;
  stoppedByUser: boolean;
}

export const SOCKET_LOG_LIMIT = 500;

const session: SocketSession = {
  connId: null,
  kind: "http",
  url: "",
  editor: null,
  status: "idle",
  log: [],
  handshakeHeaders: null,
  protocol: "",
  stoppedByUser: false,
};

type Listener = () => void;
const listeners = new Set<Listener>();

export function getSocketSession(): SocketSession {
  return session;
}

export function subscribeSocket(listener: Listener): () => void {
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
  };
}

function notifySocket(): void {
  for (const listener of listeners) listener();
}

let sequence = 0;

// Webview 不一定是安全上下文，randomUUID 可能缺席；退回时间戳 + 序号。
function newId(): string {
  if (typeof crypto !== "undefined" && typeof crypto.randomUUID === "function") {
    return crypto.randomUUID();
  }
  sequence += 1;
  return `${Date.now().toString(36)}-${sequence.toString(36)}`;
}

function systemLine(payload: string, tone?: "error" | "muted"): SocketLogEntry {
  return { id: newId(), at: Date.now(), direction: "system", payload, isBinary: false, tone };
}

// 系统行的固定文案（连接状态等）走词典：payload 留空，显示时按当前语言取。
function systemMessage(
  key: string,
  vars?: Record<string, string | number>,
  tone?: "error" | "muted",
): SocketLogEntry {
  return { id: newId(), at: Date.now(), direction: "system", payload: "", isBinary: false, tone, i18n: { key, vars } };
}

function appendLog(entry: SocketLogEntry): void {
  session.log.push(entry);
  if (session.log.length > SOCKET_LOG_LIMIT) session.log.splice(0, session.log.length - SOCKET_LOG_LIMIT);
  notifySocket();
}

// 一批行一次落地、只通知一次：一段脚本可能刷出上千条 console 输出，逐条通知会让
// 日志面板每行都重算一次滚动位置。
function appendLogs(entries: SocketLogEntry[]): void {
  if (entries.length === 0) return;
  session.log.push(...entries);
  if (session.log.length > SOCKET_LOG_LIMIT) session.log.splice(0, session.log.length - SOCKET_LOG_LIMIT);
  notifySocket();
}

export function clearSocketLog(): void {
  if (session.log.length === 0) return;
  session.log = [];
  notifySocket();
}

// urlProblem reports why url cannot be dialed as kind, or null when it can.
function urlProblem(kind: RequestKind, url: string): string | null {
  const target = url.trim();
  if (kind === "websocket") {
    if (target === "" || !/^wss?:\/\//i.test(target)) return t("socket.urlNeedsWs");
    try {
      const parsed = new URL(target);
      if (parsed.host === "") return t("socket.urlNeedsWs");
    } catch {
      return t("socket.urlInvalidWs");
    }
    return null;
  }
  if (kind === "socketio") {
    // 地址是 http(s)://host[:port][/命名空间]：scheme 缺了后端也没法映射成 ws/wss，
    // 所以和前端的 WS 校验同样在本地拦下。
    if (target === "" || !/^https?:\/\//i.test(target)) return t("socket.urlNeedsSocketIO");
    try {
      const parsed = new URL(target);
      if (parsed.host === "") return t("socket.urlNeedsSocketIO");
    } catch {
      return t("socket.urlNeedsSocketIO");
    }
    return null;
  }
  if (kind === "tcp") {
    const marker = target.lastIndexOf(":");
    if (marker <= 0) return t("socket.urlNeedsTcp");
    const host = target.slice(0, marker).trim();
    const port = Number(target.slice(marker + 1));
    if (host === "" || !Number.isInteger(port) || port < 1 || port > 65535) {
      return t("socket.urlNeedsTcp");
    }
    return null;
  }
  return t("socket.httpNoConnect");
}

// socketHasScripts reports whether any of the three connection scripts has code.
function socketHasScripts(request: RequestState): boolean {
  return (
    request.preScript.trim() !== "" ||
    request.sendScript.trim() !== "" ||
    request.receiveScript.trim() !== ""
  );
}

// connectSocket dials the connection the editor describes. Connect stays for
// the life of the connection, so it is not awaited: events arrive on the
// channel and the session shows them.
export function connectSocket(): void {
  const request = getRequest();
  if (session.status === "connecting" || session.status === "open") return;
  const problem = urlProblem(request.kind, request.url);
  if (problem !== null) {
    updateResponse({ error: problem });
    return;
  }

  // 脚本信任门与 HTTP send 共用：打开的 .band 里的预连接脚本能改写连接地址与
  // 请求头，也能把变量发出去，本次载入没确认过信任之前不拨号。确认后从
  // connectSocket() 重来，按当时的编辑器与工作区重新判断（见 scriptGate.ts）。
  if (socketHasScripts(request) && !requireScriptTrust(request, () => connectSocket())) return;

  const kind: RequestKind = request.kind;
  const params: SocketConnectParams = {
    id: newId(),
    kind,
    url: request.url.trim(),
    params: wireValues(request.params),
    headers: wireValues(request.headers),
    protocol: request.socketProtocol.trim(),
    path: request.socketIOPath.trim(),
    version: request.socketIOVersion.trim(),
    // 三个脚本随连接下发（空 = 不执行）；变量取当前 store 的快照，同 HTTP
    // buildRequest() 的取法，脚本经 nd.vars 读到的是发送这一刻的值。
    preScript: request.preScript,
    sendScript: request.sendScript,
    receiveScript: request.receiveScript,
    tlsSkipVerify: request.tlsSkipVerify,
    tlsServerName: request.tlsServerName.trim(),
    tlsCAFile: request.tlsCAFile.trim(),
    vars: { ...getVars() },
  };

  session.connId = params.id;
  session.kind = kind;
  session.url = params.url;
  session.editor = request;
  session.status = "connecting";
  session.log = [];
  session.handshakeHeaders = null;
  session.protocol = "";
  session.stoppedByUser = false;
  updateResponse({
    sending: false,
    streaming: false,
    open: null,
    events: [],
    response: null,
    error: null,
    results: [],
    stopped: false,
  });
  notifySocket();

  let closedByEvent = false;
  const markClosedByEvent = (): void => {
    closedByEvent = true;
  };

  const channel = new Channel<SocketEvent>((event) => handleEvent(params, event, markClosedByEvent));
  channel.onclose = () => {
    if (session.connId !== params.id) return;
    // Connect 返回即通道关闭；正常收尾已由 close/error 事件做完，这里只兜住
    // 没收到任何事件就结束的连接。
    if (session.status === "connecting" || session.status === "open") {
      session.status = "closed";
      appendLog(systemMessage("socket.closedByChannel", undefined, "muted"));
    }
  };
  void SocketService.connect(params, channel).catch((error: unknown) => {
    if (session.connId !== params.id) return;
    if (session.stoppedByUser) return;
    const message = error instanceof Error ? error.message : String(error);
    // 握手失败会先推一条 error 事件，Connect 的拒绝不再重复记一行。
    session.status = "closed";
    if (session.editor === getRequest()) updateResponse({ error: message });
    if (!closedByEvent) appendLog(systemLine(message, "error"));
  });
}

// 事件监听在页面侧判定：「事件」页的勾选决定哪些到达事件进日志。每次到达都现查
// getRequest()，所以切换开关不用重连。
function listening(name: string): boolean {
  if (name === "") return false;
  return getRequest().socketEvents.some((item) => item.enabled && item.name.trim() === name);
}

function handleEvent(params: SocketConnectParams, event: SocketEvent, markClosedByEvent: () => void): void {
  if (session.connId !== params.id || session.editor !== getRequest()) return;
  switch (event.type) {
    case "open": {
      session.status = "open";
      session.handshakeHeaders = event.headers ?? [];
      session.protocol = event.protocol ?? "";
      const label = KIND_LABEL[params.kind] ?? params.kind;
      const protocol = session.protocol === "" ? "" : t("socket.protocolSuffix", { protocol: session.protocol });
      appendLog(systemMessage("socket.connected", { kind: label, url: params.url, protocol }, "muted"));
      // 一个事件都没勾监听时日志会一直空着，容易被当成连接坏了：明说一句。
      if (params.kind === "socketio" && !getRequest().socketEvents.some((item) => item.enabled)) {
        appendLog(systemMessage("socket.noListeners", undefined, "muted"));
      }
      return;
    }
    case "message": {
      const direction = event.direction === "send" ? "send" : "receive";
      const name = event.event ?? "";
      const isAck = event.isAck === true;
      // Socket.IO 的事件监听在页面侧过滤：后端推全部事件，只有「事件」页里勾了监听
      // 的事件才进实时响应；ack 回答是本次发送的直接结果，恒显示。开关即时生效，
      // 不必重连。
      if (params.kind === "socketio" && direction === "receive" && !isAck && !listening(name)) return;
      const entry: SocketLogEntry = {
        id: newId(),
        at: event.at > 0 ? event.at : Date.now(),
        direction,
        payload: event.payload ?? "",
        isBinary: event.isBinary === true,
      };
      if (name !== "") entry.event = name;
      if (isAck) entry.isAck = true;
      appendLog(entry);
      return;
    }
    case "script": {
      // 脚本执行报告：console 输出、nd.test 结果、错误与写回的变量。
      const report = event.script;
      if (report !== undefined) {
        if (report.error !== "" && scriptPhase(report.phase) === "pre") markClosedByEvent();
        handleScriptReport(report);
      }
      return;
    }
    case "error": {
      markClosedByEvent();
      session.status = "closed";
      const reason = event.reason === undefined || event.reason === "" ? t("socket.connectError") : event.reason;
      const message =
        event.code !== undefined && event.code > 0
          ? t("socket.errorWithCode", { reason, code: event.code })
          : reason;
      if (session.editor === getRequest()) updateResponse({ error: message });
      appendLog(systemLine(message, "error"));
      return;
    }
    case "close": {
      markClosedByEvent();
      session.status = "closed";
      appendLog(systemLine(closeText(event), "muted"));
      return;
    }
    default:
      return;
  }
}

function scriptPhase(value: string): ScriptPhase {
  return value === "send" || value === "receive" ? value : "pre";
}

// 一条脚本执行报告 → 若干系统行。console 输出只按级别着色（log 灰 / warn 橙 /
// error 红，同 HTTP 控制台页），阶段靠徽标标注；nd.test 结果 ✓ 绿 / ✗ 红，失败
// 附 error。错误行同时进错误条；预连接脚本出错时后端根本不拨号，会话收尾成 closed。
function handleScriptReport(report: SocketScriptReport): void {
  const phase = scriptPhase(report.phase);
  const entries: SocketLogEntry[] = [];

  for (const log of report.logs) {
    entries.push({
      id: newId(),
      at: log.at > 0 ? log.at : Date.now(),
      direction: "system",
      payload: log.text,
      isBinary: false,
      tone: log.level === "error" ? "error" : log.level === "warn" ? "warn" : "muted",
      phase,
    });
  }

  for (const test of report.tests) {
    const mark = test.pass ? "✓" : "✗";
    const detail = test.pass || test.error === "" ? "" : `\n${test.error}`;
    entries.push({
      id: newId(),
      at: Date.now(),
      direction: "system",
      payload: `${mark} ${test.name}${detail}`,
      isBinary: false,
      tone: test.pass ? "pass" : "error",
      phase,
    });
  }

  if (report.error !== "") {
    entries.push({ ...systemMessage("socket.scriptError", { error: report.error }, "error"), phase });
    // 预连接脚本出错 = 连接不会建立：状态先收尾，下面的通知才会画出「已断开」。
    if (phase === "pre") session.status = "closed";
  }

  appendLogs(entries);

  if (report.error !== "") updateResponse({ error: t("socket.scriptError", { error: report.error }) });

  // 变量写回与 HTTP 同款：后端给的是脚本写回后的全量快照，带脚本时无条件下发
  //（脚本删光变量时的空对象也要生效）；内容真变时 setVars 自己会置脏。
  setVars(report.vars);
}

function closeText(event: SocketEvent): string {
  const details: string[] = [];
  if (event.code !== undefined && event.code > 0) details.push(t("socket.closeCode", { code: event.code }));
  if (event.reason !== undefined && event.reason !== "") details.push(event.reason);
  return details.length === 0
    ? t("socket.closedByPeer")
    : t("socket.closedWithDetails", { details: details.join(t("common.listSeparator")) });
}

// sendSocketMessage writes one message on the live connection; the log line
// comes back from the backend as a direction:"send" event, so it is not faked
// here.
export function sendSocketMessage(message: {
  payload: string;
  isBinary: boolean;
  /** Socket.IO 事件名；空 = "message"（ws/tcp 忽略）。 */
  event?: string;
  /** 要求 Socket.IO 服务器回 ack（ws/tcp 忽略）。 */
  ack?: boolean;
}): void {
  const connId = session.connId;
  if (connId === null || session.status !== "open") {
    updateResponse({ error: t("socket.notConnected") });
    return;
  }
  void SocketService.send({
    id: connId,
    payload: message.payload,
    isBinary: message.isBinary,
    event: message.event ?? "",
    ack: message.ack === true,
  }).catch(
    (error: unknown) => {
      if (session.connId !== connId || session.editor !== getRequest()) return;
      const text = error instanceof Error ? error.message : String(error);
      updateResponse({ error: text });
      appendLog(systemLine(text, "error"));
    },
  );
}

export function disconnectSocket(): void {
  const connId = session.connId;
  if (session.status === "idle" || session.status === "closed") {
    session.connId = null;
    return;
  }
  session.stoppedByUser = true;
  session.connId = null;
  session.status = "closed";
  appendLog(systemMessage("socket.disconnected", undefined, "muted"));
  if (connId === null) return;
  void SocketService.disconnect(connId).catch(() => {
    // 连接已经没了：Disconnect 对未知 id 本就不是错误。
  });
}

// stopSocketIfActive closes a live connection before the editor switches kind
// or loads another entry.
export function stopSocketIfActive(): void {
  if (session.status === "connecting" || session.status === "open") disconnectSocket();
}
