package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// jsonlFixture 是 3~5 行左右的 tlsdump 样例：绝对 URL、origin-form + Host 头、
// 多值 header、base64 二进制 body、截断标记、空行与一行非法 JSON。
const jsonlFixture = `{"time":"2026-12-19T10:00:00Z","client":"127.0.0.1:5000","mode":"mitm","host":"api.example.com","method":"POST","uri":"https://api.example.com/v1/users?role=admin&tag=a&tag=b","status":201,"req_headers":{"Content-Type":["application/json"],"X-Trace":["t1","t2"]},"resp_headers":{"Set-Cookie":["a=1","b=2"],"Content-Type":["application/json"]},"req_body":"{\"name\":\"alice\"}","resp_body":"{\"ok\":true}","resp_body_truncated":true}
{"time":"2026-12-19T10:01:00Z","client":"127.0.0.1:5000","mode":"mitm","host":"","method":"GET","uri":"/items/42?q=hello%20world","status":404,"req_headers":{"Host":["shop.example.com"],"Accept":["text/html"]},"resp_headers":{"Content-Type":["text/plain"]},"resp_body":"not found"}

{"time":"2026-12-19T10:02:00Z","client":"127.0.0.1:5000","mode":"http","host":"files.example.com","method":"POST","uri":"/upload","status":200,"req_headers":{"Content-Type":["application/octet-stream"]},"resp_headers":{"Content-Type":["image/png"]},"req_body":"//4AAQ==","resp_body":"iVBORw0KGgo="}
{"time":"2026-12-19T10:03:00Z","client":"127.0.0.1:5000","mode":"http","host":"form.example.com","method":"POST","uri":"/submit","status":204,"req_headers":{"Content-Type":["application/x-www-form-urlencoded"]},"req_body":"a=1&b=two%20words"}
{not json at all}
`

func TestImportJSONLMapsTlsdumpEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "capture.jsonl")
	if err := os.WriteFile(path, []byte(jsonlFixture), 0o600); err != nil {
		t.Fatalf("writing fixture failed: %v", err)
	}

	result, err := (WorkspaceService{}).ImportJSONL(path)
	if err != nil {
		t.Fatalf("ImportJSONL failed: %v", err)
	}
	if result.Imported != 4 || result.Skipped != 2 || len(result.Requests) != 4 {
		t.Fatalf("got imported=%d skipped=%d requests=%d, want 4/2/4", result.Imported, result.Skipped, len(result.Requests))
	}
	if len(result.Errors) != 1 || result.Errors[0].Line != 6 || !strings.Contains(result.Errors[0].Reason, "invalid JSON") {
		t.Fatalf("unexpected errors: %+v", result.Errors)
	}

	seen := map[string]bool{}
	for _, req := range result.Requests {
		if req.ID == "" || seen[req.ID] {
			t.Fatalf("request id %q is missing or duplicated", req.ID)
		}
		seen[req.ID] = true
		if req.Kind != "http" {
			t.Fatalf("kind = %q, want http", req.Kind)
		}
		if req.PreScript != "" || req.PostScript != "" || req.SendScript != "" || req.ReceiveScript != "" || req.ComposerScript != "" {
			t.Fatalf("imported request %q must not carry scripts", req.Name)
		}
		if len(req.Examples) != 1 {
			t.Fatalf("request %q has %d examples, want 1", req.Name, len(req.Examples))
		}
	}

	// 第 1 条：绝对 URL、query 进 Params、多值 header 展开、JSON body、响应示例。
	first := result.Requests[0]
	if first.URL != "https://api.example.com/v1/users" || first.Method != "POST" || first.BodyType != "raw" || first.RawType != "json" {
		t.Fatalf("first request = %+v", first)
	}
	if len(first.Params) != 3 || first.Params[0] != (KeyValue{"role", "admin"}) || first.Params[1] != (KeyValue{"tag", "a"}) || first.Params[2] != (KeyValue{"tag", "b"}) {
		t.Fatalf("params = %+v", first.Params)
	}
	if countHeader(first.Headers, "X-Trace") != 2 {
		t.Fatalf("multi-value request header was not expanded: %+v", first.Headers)
	}
	if first.Raw != `{"name":"alice"}` {
		t.Fatalf("raw = %q", first.Raw)
	}
	example := first.Examples[0]
	if example.SavedAt != time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC).UnixMilli() {
		t.Fatalf("savedAt = %d", example.SavedAt)
	}
	if example.Response.Status != 201 || example.Response.StatusText != "Created" || !example.Response.Truncated || example.Response.Body != `{"ok":true}` {
		t.Fatalf("response example = %+v", example.Response)
	}
	if countHeader(example.Response.Headers, "Set-Cookie") != 2 {
		t.Fatalf("multi-value response header was not expanded: %+v", example.Response.Headers)
	}

	// 第 2 条：origin-form URI 用 Host 头补全，默认 https（mitm）。
	second := result.Requests[1]
	if second.URL != "https://shop.example.com/items/42" || second.Method != "GET" || second.BodyType != "none" {
		t.Fatalf("second request = %+v", second)
	}
	if len(second.Params) != 1 || second.Params[0] != (KeyValue{"q", "hello world"}) {
		t.Fatalf("second params = %+v", second.Params)
	}
	if second.Examples[0].Response.Status != 404 || second.Examples[0].Response.StatusText != "Not Found" {
		t.Fatalf("second response = %+v", second.Examples[0].Response)
	}

	// 第 3 条：base64 二进制 body 原样保留并给出提示，scheme 跟随 mode=http。
	third := result.Requests[2]
	if third.URL != "http://files.example.com/upload" || third.BodyType != "binary" {
		t.Fatalf("third request = %+v", third)
	}
	if third.Raw != "//4AAQ==" {
		t.Fatalf("base64 request body was altered: %q", third.Raw)
	}
	if !strings.HasSuffix(third.Name, " [base64]") {
		t.Fatalf("base64 hint missing from name %q", third.Name)
	}
	if third.Examples[0].Response.Body != "iVBORw0KGgo=" {
		t.Fatalf("base64 response body was altered: %q", third.Examples[0].Response.Body)
	}

	// 第 4 条：urlencoded body 拆进 URLEncoded，同时 Raw 留原文。
	fourth := result.Requests[3]
	if fourth.BodyType != "urlencoded" || len(fourth.URLEncoded) != 2 || fourth.URLEncoded[1] != (KeyValue{"b", "two words"}) {
		t.Fatalf("fourth request = %+v", fourth)
	}
	if fourth.Raw != "a=1&b=two%20words" {
		t.Fatalf("fourth raw = %q", fourth.Raw)
	}
	if strings.Contains(fourth.Name, "[base64]") {
		t.Fatalf("text body should not be marked base64: %q", fourth.Name)
	}
}

func countHeader(headers []KeyValue, name string) int {
	count := 0
	for _, header := range headers {
		if strings.EqualFold(header.Key, name) {
			count++
		}
	}
	return count
}

func TestImportJSONLTruncatedBodyAndEncodedResponse(t *testing.T) {
	fixture := strings.Join([]string{
		`{"time":"2026-12-19T11:00:00Z","mode":"mitm","host":"api.example.com","method":"POST","uri":"/submit","status":200,"req_headers":{"Content-Type":["application/x-www-form-urlencoded"]},"req_body":"a=1&b=tw","req_body_truncated":true}`,
		`{"time":"2026-12-19T11:01:00Z","mode":"mitm","host":"api.example.com","method":"POST","uri":"/upload","status":200,"req_headers":{"Content-Type":["multipart/form-data; boundary=X"]},"req_body":"--X\r\nContent-Disposition: form-data; name=\"field\"\r\n\r\nvalue","req_body_truncated":true}`,
		`{"time":"2026-12-19T11:02:00Z","mode":"mitm","host":"static.example.com","method":"GET","uri":"/app.js","status":200,"req_headers":{"Accept":["*/*"]},"resp_headers":{"Content-Encoding":["gzip"],"Content-Type":["application/javascript"]},"resp_body":"iVBORw0KGgo="}`,
	}, "\n") + "\n"
	path := filepath.Join(t.TempDir(), "trunc.jsonl")
	if err := os.WriteFile(path, []byte(fixture), 0o600); err != nil {
		t.Fatalf("writing fixture failed: %v", err)
	}

	result, err := (WorkspaceService{}).ImportJSONL(path)
	if err != nil {
		t.Fatalf("ImportJSONL failed: %v", err)
	}
	if result.Imported != 3 || result.Skipped != 0 || len(result.Requests) != 3 {
		t.Fatalf("got imported=%d skipped=%d errors=%+v, want 3/0/0", result.Imported, result.Skipped, result.Errors)
	}

	// 截断的 urlencoded body：条目名带标记，结构化字段留空，只保留 Raw 原文。
	urlEncoded := result.Requests[0]
	if !strings.HasSuffix(urlEncoded.Name, " [req truncated]") {
		t.Fatalf("truncated marker missing from name %q", urlEncoded.Name)
	}
	if urlEncoded.BodyType != "urlencoded" || len(urlEncoded.URLEncoded) != 0 || len(urlEncoded.FormData) != 0 {
		t.Fatalf("truncated urlencoded body must not be parsed: %+v", urlEncoded)
	}
	if urlEncoded.Raw != "a=1&b=tw" {
		t.Fatalf("truncated raw body was altered: %q", urlEncoded.Raw)
	}

	// 截断的 multipart body：同样不解析 FormData。
	formData := result.Requests[1]
	if !strings.HasSuffix(formData.Name, " [req truncated]") {
		t.Fatalf("truncated marker missing from name %q", formData.Name)
	}
	if formData.BodyType != "formData" || len(formData.FormData) != 0 || len(formData.URLEncoded) != 0 {
		t.Fatalf("truncated multipart body must not be parsed: %+v", formData)
	}
	if !strings.Contains(formData.Raw, "--X") {
		t.Fatalf("truncated raw body was altered: %q", formData.Raw)
	}

	// Content-Encoding + base64 响应：条目名与示例名都给出可识别提示。
	encoded := result.Requests[2]
	if !strings.Contains(encoded.Name, " [base64] [resp gzip]") {
		t.Fatalf("response encoding hint missing from name %q", encoded.Name)
	}
	if encoded.Examples[0].Name != "tlsdump (gzip, base64)" {
		t.Fatalf("example name = %q, want \"tlsdump (gzip, base64)\"", encoded.Examples[0].Name)
	}
	if encoded.Examples[0].Response.Body != "iVBORw0KGgo=" {
		t.Fatalf("encoded response body was altered: %q", encoded.Examples[0].Response.Body)
	}
}

func TestImportJSONLMissingFile(t *testing.T) {
	_, err := (WorkspaceService{}).ImportJSONL(filepath.Join(t.TempDir(), "missing.jsonl"))
	if err == nil || !strings.Contains(err.Error(), "opening missing.jsonl failed") {
		t.Fatalf("err = %v, want an opening error", err)
	}
	if _, err := (WorkspaceService{}).ImportJSONL("  "); err == nil {
		t.Fatal("empty path should fail")
	}
}
