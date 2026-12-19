# NetDream × tlsdump 联动 TODO

> 来源：2026-12-19 对两个项目做的一次只读调研（tlsdump：`C:\Users\chen\Desktop\sliver-wolf\tlsdump`）。
> 结论：两边互补，且已有共用历史——tlsdump 的 `internal/script/tdapi_crypto.go` / `tdapi_time.go`
> （`td.crypto` / `td.time`）是从 NetDream 的 `backend/ndapi/crypto.go` / `time.go` 移植过去再补齐的，
> 同一个 goja 引擎、同一套 API 语义。

## 联动清单

| # | 事项 | 状态 |
|---|------|------|
| 1 | 抓包记录 → 工作区：把 tlsdump 的 JSONL 导入成 NetDream 请求条目（含响应示例） | 已完成 |
| 2 | NetDream 挂 tlsdump 做 MITM 调试：给 HTTP / SSE / WS / Socket.IO 补自定义 CA、跳过校验、自定义 SNI | 已完成 |
| 3 | `ndapi` 与 `tdapi` 合并成共享包，脚本 API 收敛（tlsdump 侧多出 aes ecb / des / 3des / rsa PSS / jwt 等） | 待办 |
| 4 | 协议层共享：tlsdump 的 gRPC trailer 丢失、客户端流/双向流卡死、WebSocket 帧不解析，NetDream `backend/protocol/` 已有成熟实现 | 待办 |

## 本轮交付（2026-12-19，未提交）

**#1 JSONL 导入**：`backend/import_jsonl.go` + `import_jsonl_test.go`，`WorkspaceService.PickJSONL` / `ImportJSONL`；
前端侧栏「导入」按钮、`state.ts` 的 `importEntries` / `ImportSummary`、三语文案。
截断与编码都有可见标记：条目名后缀 ` [base64]` / ` [req truncated]` / ` [resp gzip]`，响应示例名如 `tlsdump (gzip, base64)`；
截断的请求体不做结构化解析，只保留 `Raw` 原文；不写任何脚本字段，避开 `.band` 脚本信任门。

**#2 请求级 TLS 选项**：`tlsSkipVerify` / `tlsServerName` / `tlsCAFile`（`APIRequest`、`SavedRequest`、`SocketConnectParams`、
`protocol.HTTPRequest`、`protocol.ConnectParams`）；`backend/protocol/tls.go` 按选项组合缓存独立 transport，
共享 `proxiedTransport()` 不被污染；CA 读不到或解析失败直接报错，不静默回退系统根证书；
覆盖 HTTP / SSE / WebSocket / Socket.IO / HTTP3 与 Composer 的 HTTP 及后台连接；gRPC 未动；前端 `components/tlsSettings.ts`。

已知取舍：自定义 CA **替换**系统根证书（需要同时访问公网服务时得把根证书合并进同一个 PEM 文件）；
CA 文件内容变更后需重启应用才生效；CA 路径是文本输入框，没有文件选择按钮；
导入的 `binary` 请求体无法直接重发（`BinaryPath` 为空）。

调研中确认的现状（改动前的事实依据）：

- tlsdump 只输出 JSONL（`internal/record/record.go` 的 `Entry`），无 HAR / pcap / curl，也无任何导入能力。
- NetDream 无 HAR / curl / Postman / JSONL 导入导出，只有 `.band` 自身；`.band` 解析会丢弃未知字段。
- NetDream 的 HTTP / WS 走共享 `proxiedTransport()`（`backend/protocol/proxy.go`），用系统根证书，
  不支持自定义 CA / 跳过校验 / 自定义 SNI；只有 gRPC 有 `TLSSkipVerify` / `ServerName`（`backend/protocol/grpc.go`）。
- NetDream 已有系统代理跟随（环境变量 → 系统代理，bypass 支持通配 / `<local>` / CIDR），
  所以 tlsdump 以 proxy 模式跑在 `127.0.0.1:8080` 时，HTTP / SSE / WS / Socket.IO / h2c / gRPC 会自动经过它。

## 本次范围

### 1. JSONL 导入（tlsdump 记录 → 工作区条目）

tlsdump 记录格式（每行一个 JSON 对象，`internal/record/record.go`）：

```go
type Entry struct {
    Time        time.Time   `json:"time"`
    Client      string      `json:"client"`
    Mode        string      `json:"mode"` // "mitm" | "http"
    Host        string      `json:"host"`
    Method      string      `json:"method,omitempty"`
    URI         string      `json:"uri,omitempty"`
    Status      int         `json:"status,omitempty"`
    ReqHeaders  http.Header `json:"req_headers,omitempty"`  // map[string][]string
    RespHeaders http.Header `json:"resp_headers,omitempty"`
    ReqBody     string      `json:"req_body,omitempty"`
    RespBody    string      `json:"resp_body,omitempty"`
    ReqTrunc    bool        `json:"req_body_truncated,omitempty"`
    RespTrunc   bool        `json:"resp_body_truncated,omitempty"`
}
```

要求：

- 后端新增导入能力（`package main`，新文件，不动 `workspace.go` 的读写实现），读 JSONL 文件，
  映射成 `[]SavedRequest` 交给前端并入当前内存工作区，标记工作区为脏。
- 映射：method / URL（`URI` 可能是绝对 URL，也可能是 origin-form 路径，需用 `Host` 字段或 `Host` 头补全）/
  headers（多值展开成多个 `KeyValue`）/ query 参数拆进 `Params` / 按 `Content-Type` 推断 `BodyType` 与 `RawType`。
- 响应写进 `Examples[0]`（`SavedExample.Response` 为 `APIResponse`）；`resp_body_truncated` 映射到 `Truncated`。
- body 非 UTF-8 时 tlsdump 存的是 base64 且**没有编码标记字段**——导入时按原字符串保留，并在条目上给出可识别的提示。
- **不写 `PreScript` / `PostScript` / 连接脚本**，避免触发 `.band` 的脚本信任门（`WorkspaceService.ResolveTrust`）。
- 跳过空行与非法行，返回统计（导入条数、跳过行数、出错行号与原因），不因单行坏数据整体失败。
- 前端：侧栏加导入入口（选 `.jsonl` 文件），导入结果进入当前工作区。

### 2. 自定义 CA / 跳过校验 / 自定义 SNI（HTTP、SSE、WS、Socket.IO）

要求：

- `protocol.HTTPRequest` 增加 TLS 选项；`APIRequest` 与 `SavedRequest` 增加对应字段（旧 `.band` 无该字段时取零值，保持兼容）。
- 覆盖 HTTP / SSE / WebSocket / Socket.IO；gRPC 已有同类能力，不动。
- **不得污染共享的 `proxiedTransport()` 单例**：带自定义 TLS 选项时用独立 transport（连接池可复用，但不影响其他请求）。
- HTTP/3（`protocol/http3.go`）的 QUIC transport 同样要支持自定义根证书与跳过校验；h2c 是明文，不涉及。
- 前端给最小可用的请求级开关（可参照 `frontend/src/components/grpcSettings.ts` 的做法）。
- 目标场景：tlsdump proxy 模式 + `ca/ca.crt`，无需把 CA 装进系统信任库即可在 NetDream 里调试被 MITM 的 HTTPS。

## 验证

```bash
go build ./...                 # 后端编译
go test ./backend/...          # 后端测试
bun run generate               # 后端方法/类型变更后重新生成 frontend/src/mygo.ts（该文件禁止手改）
bun run --cwd frontend typecheck
```

端到端：起 tlsdump proxy（`-mode proxy -listen 127.0.0.1:8080 -domains <域名> -record rec.jsonl`），
用 `HTTPS_PROXY` 指向它，在 NetDream 里发一次请求，确认抓到的记录能导入成条目并能复跑。

## 约束

- 本轮只改 NetDream，不改 tlsdump 仓库。
- tlsdump 的 `ca/` 目录含本机根 CA 私钥（`ca.key`），任何导出物、示例、提交都不得带上它。
- `frontend/src/mygo.ts` 是 `mygo generate` 产物，只能重新生成，不能手写。
- 新增 `SavedRequest` 字段时注意：`.band` 读取会丢弃未知字段，数组字段 nil 落盘补 `[]`（生成 TS 类型的要求）。
