// Package protocol speaks the wire protocols the debug page drives: HTTP
// (event streams included), WebSocket, raw TCP and Socket.IO. It knows nothing
// about the IPC surface — the main package maps its own contract types onto the
// ones here, so a change to the page's contract never reaches this package.
package protocol

// KeyValue is one key/value pair: a query parameter, a header or a cookie.
type KeyValue struct {
	Key   string
	Value string
}

// FormField is one field of a multipart/form-data body.
type FormField struct {
	Key   string
	Value string
	// ContentType overrides the Content-Type of this field's part; empty keeps
	// the default.
	ContentType string
	// Description is a note for the user, not sent.
	Description string
	// Kind 是字段类型："text"（默认，空同义）| "file"。
	Kind string
	// FilePath 是 Kind="file" 时文件的绝对路径；发送时读盘作为文件 part 上传
	//（单文件上限同 binary 的 100MB）。
	FilePath string
}

// AuthInfo is the authentication a request carries.
type AuthInfo struct {
	Type     string
	Username string
	Password string
	Token    string
}

// HTTPRequest is one request to send.
type HTTPRequest struct {
	Method     string
	URL        string
	Params     []KeyValue
	Headers    []KeyValue
	BodyType   string // "none" | "formData" | "urlencoded" | "raw" | "binary"
	FormData   []FormField
	URLEncoded []KeyValue
	Raw        string
	RawType    string // "json" | "text" | "xml" | "html"
	BinaryPath string
	Auth       AuthInfo
	Cookies    []KeyValue
	Timeout    int  // seconds; 0 uses the default
	HTTP2      bool // h2c：对 http:// 明文强制 HTTP/2
	// HTTP3 控制 HTTP/3 (QUIC) 传输："off"（默认，空同义）| "auto"（先尝试 HTTP/3，
	// 仅在 QUIC 连接建立失败时回退 h2/h1）| "force"（仅 HTTP/3，失败即报错）。
	HTTP3 string
	// TLS 选项：零值使用系统根证书、校验证书、ServerName 取目标主机。
	// 适用于 HTTP/SSE/WebSocket/Socket.IO/HTTP3；h2c 与 TCP 明文不受影响。
	TLSSkipVerify bool   // 跳过证书校验
	TLSServerName string // TLS server name（SNI）覆盖
	TLSCAFile     string // 自定义 CA 证书 PEM 文件路径；非空时替换系统根证书
}

// ResponseCookie is one cookie the response set.
type ResponseCookie struct {
	Name     string
	Value    string
	Path     string
	Domain   string
	Expires  string // RFC3339; empty means a session cookie
	Secure   bool
	HttpOnly bool
}

// HTTPResponse is what Do hands back for one request.
type HTTPResponse struct {
	Status     int
	StatusText string
	Proto      string
	Headers    []KeyValue
	Cookies    []ResponseCookie
	Body       string
	TimeMS     int64
	SizeBytes  int
	Truncated  bool
	// What was actually sent, for the page's "actual request" tab.
	FinalURL    string
	SentHeaders []KeyValue
	SentBody    string
}

// SSEOpen is the head of an event stream: what the response answered with.
type SSEOpen struct {
	Status     int
	StatusText string
	Proto      string
	Headers    []KeyValue
}

// SSEEvent is one dispatched event of an event stream.
type SSEEvent struct {
	N     int    // 从 1 开始的序号
	ID    string // 事件 id（服务器未给为空）
	Event string // 事件名（默认 "message"）
	Data  string // data 字段，多行以 \n 拼接
}

// SSEMessage is one message of the stream: Open is set when the response head
// arrived, Event when an event was dispatched.
type SSEMessage struct {
	Open  *SSEOpen
	Event *SSEEvent
}

// Emit is where an event stream pushes its messages, head first. It replaces
// the page's channel here, so that this package needs no IPC type; an error it
// returns ends the stream and is handed back unwrapped (the page closed its
// channel, it did not fail).
type Emit func(SSEMessage) error

// ConnectParams opens one connection.
type ConnectParams struct {
	ID       string
	Kind     string // "websocket" | "tcp" | "socketio"
	URL      string // websocket/socketio：ws(s):// 或 http(s):// 地址；tcp：host:port
	Params   []KeyValue
	Headers  []KeyValue
	Protocol string
	// Path 是 Socket.IO 的 Engine.IO 握手路径，空 = "/socket.io/"（仅 socketio）。
	Path string
	// Version 是 Socket.IO 协议版本："4"（默认，EIO4/Socket.IO v3+）| "3"
	//（EIO3/Socket.IO v2），仅 socketio。
	Version string
	// TLS 选项：零值使用系统根证书、校验证书、ServerName 取目标主机；
	// TCP 明文连接忽略这些选项。
	TLSSkipVerify bool
	TLSServerName string
	TLSCAFile     string
}

// SendParams writes one message on an open connection.
type SendParams struct {
	ID       string
	Payload  string
	IsBinary bool
	// Event 是 Socket.IO 事件名，空 = "message"（ws/tcp 忽略）。
	Event string
	// Ack 要求 Socket.IO 服务器回 ack（ws/tcp 忽略）。
	Ack bool
}

// SocketEvent is one connection lifecycle event.
type SocketEvent struct {
	Type      string // "open" | "message" | "error" | "close"
	Direction string // message 专属："send" | "receive"
	Payload   string // message 内容；二进制为 base64
	IsBinary  bool
	At        int64 // Unix 毫秒
	Code      int   // WS 关闭码；握手失败时为 HTTP 状态码
	Reason    string
	Headers   []KeyValue // open：握手响应头（按 key 排序、同名合并）
	Protocol  string     // open：实际协商出的子协议
	Event     string     // socketio：事件名
	IsAck     bool       // socketio：这条 message 是 ack 的回答
}

// Sink is where a connection pushes its events.
type Sink interface {
	Send(SocketEvent) error
}

// GrpcListParams asks what a target serves. Descriptors come from server
// reflection, or from local .proto files when ProtoFiles is non-empty.
type GrpcListParams struct {
	Target        string     // host:port
	Plaintext     bool       // true = 明文 h2c；false = TLS
	TLSSkipVerify bool       // 跳过证书校验
	ServerName    string     // TLS server name 覆盖
	Metadata      []KeyValue // 调用元数据（反射请求同样携带）
	ProtoFiles    []string   // 本地 .proto 绝对路径；空 = 服务器反射
	ImportPaths   []string   // proto 解析的 import 路径（各 proto 文件目录自动加入）
	Timeout       int        // 秒；0 = 默认 30s（List 与一元调用生效，流式不限时）
}

// GrpcConnectParams opens one call.
type GrpcConnectParams struct {
	GrpcListParams
	ID      string
	Method  string // "pkg.Service/Method"（也接受 "pkg.Service.Method"）
	Payload string // 一元/服务端流式的唯一请求消息（JSON）；客户端/双向流式忽略，经 GrpcSend 逐条发
}

// GrpcMethodInfo is one callable method of a service.
type GrpcMethodInfo struct {
	Service         string
	Name            string
	FullName        string // "pkg.Service.Method"
	ClientStreaming bool
	ServerStreaming bool
	InputType       string // 全限定名
	OutputType      string
	InputTemplate   string // 输入消息的 JSON 模板（默认值填充）
}

// GrpcServiceInfo is one service the target serves.
type GrpcServiceInfo struct {
	Name    string // fully-qualified
	Methods []GrpcMethodInfo
}

// GrpcEvent is one call lifecycle event.
type GrpcEvent struct {
	Type      string     // "open" | "message" | "error" | "close"
	Direction string     // message 专属："send" | "receive"
	Payload   string     // message 的 JSON
	At        int64      // Unix 毫秒
	Code      string     // close：gRPC 状态码名（"OK" / "NOT_FOUND" ...）
	Reason    string     // 状态描述/错误原因
	Headers   []KeyValue // open：响应元数据
	Trailers  []KeyValue // close：trailer 元数据
}

// GrpcSink is where a call pushes its events.
type GrpcSink interface {
	Send(GrpcEvent) error
}
