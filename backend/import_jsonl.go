package main

import (
	"bufio"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/egoist/mygo"
)

// tlsdumpEntry is one line of a tlsdump JSONL capture
// (tlsdump/internal/record/record.go). It is read-only input.
type tlsdumpEntry struct {
	Time        time.Time   `json:"time"`
	Client      string      `json:"client"`
	Mode        string      `json:"mode"` // "mitm" | "http"
	Host        string      `json:"host"`
	Method      string      `json:"method"`
	URI         string      `json:"uri"`
	Status      int         `json:"status"`
	ReqHeaders  http.Header `json:"req_headers"`
	RespHeaders http.Header `json:"resp_headers"`
	ReqBody     string      `json:"req_body"`
	RespBody    string      `json:"resp_body"`
	ReqTrunc    bool        `json:"req_body_truncated"`
	RespTrunc   bool        `json:"resp_body_truncated"`
}

// JSONLImportError names a line that was skipped and why.
type JSONLImportError struct {
	Line   int    `json:"line"`
	Reason string `json:"reason"`
}

// JSONLImportResult is what ImportJSONL returns: the mapped requests plus the
// line-level statistics.
type JSONLImportResult struct {
	Requests []SavedRequest     `json:"requests"`
	Imported int                `json:"imported"`
	Skipped  int                `json:"skipped"`
	Errors   []JSONLImportError `json:"errors"`
}

// PickJSONL asks the user for a tlsdump JSONL capture and returns its path, or
// "" when they cancel the dialog.
func (WorkspaceService) PickJSONL() (string, error) {
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
		Title:   "导入 tlsdump JSONL",
		Filters: []mygo.FileFilter{{Name: "tlsdump JSONL", Extensions: []string{"jsonl"}}},
	})
	if err != nil {
		return "", fmt.Errorf("opening the import dialog failed: %w", err)
	}
	if len(paths) == 0 || paths[0] == "" {
		return "", nil
	}
	return paths[0], nil
}

// ImportJSONL reads the tlsdump JSONL capture at path and maps every record to
// a SavedRequest with its response as the first example. Blank and malformed
// lines are skipped and reported in the result; only an unreadable file fails
// the import as a whole.
func (WorkspaceService) ImportJSONL(path string) (JSONLImportResult, error) {
	if strings.TrimSpace(path) == "" {
		return JSONLImportResult{}, fmt.Errorf("importing JSONL needs a path")
	}
	name := filepath.Base(path)
	file, err := os.Open(path)
	if err != nil {
		return JSONLImportResult{}, fmt.Errorf("opening %s failed: %w", name, err)
	}
	defer file.Close()

	result := JSONLImportResult{
		Requests: []SavedRequest{},
		Errors:   []JSONLImportError{},
	}
	reader := bufio.NewReader(file)
	lineNo := 0
	for {
		line, readErr := reader.ReadString('\n')
		if len(line) > 0 {
			lineNo++
			line = strings.TrimRight(line, "\r\n")
			if lineNo == 1 {
				line = strings.TrimPrefix(line, "\ufeff")
			}
			if strings.TrimSpace(line) == "" {
				result.Skipped++
			} else {
				entry, reason := parseJSONLLine(line)
				if reason != "" {
					result.Skipped++
					result.Errors = append(result.Errors, JSONLImportError{Line: lineNo, Reason: reason})
				} else {
					req, mapReason := mapTlsdumpEntry(entry)
					if mapReason != "" {
						result.Skipped++
						result.Errors = append(result.Errors, JSONLImportError{Line: lineNo, Reason: mapReason})
					} else {
						result.Requests = append(result.Requests, req)
						result.Imported++
					}
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return JSONLImportResult{}, fmt.Errorf("reading %s failed: %w", name, readErr)
		}
	}
	return result, nil
}

// parseJSONLLine decodes one non-blank line; a non-empty reason means the line
// cannot be used.
func parseJSONLLine(line string) (tlsdumpEntry, string) {
	var entry tlsdumpEntry
	if err := json.Unmarshal([]byte(line), &entry); err != nil {
		return tlsdumpEntry{}, fmt.Sprintf("invalid JSON: %v", err)
	}
	return entry, ""
}

// mapTlsdumpEntry maps one decoded record to a workspace request. A non-empty
// reason means the record is unusable (for example it has no completable URL).
func mapTlsdumpEntry(entry tlsdumpEntry) (SavedRequest, string) {
	fullURL, rawQuery, err := resolveEntryURL(entry)
	if err != nil {
		return SavedRequest{}, err.Error()
	}
	method := strings.ToUpper(strings.TrimSpace(entry.Method))
	if method == "" {
		method = http.MethodGet
	}

	reqHeaders := headerPairs(entry.ReqHeaders)
	bodyType, rawType, urlEncoded, formData, reqBase64 := mapRequestBody(entry.ReqBody, entry.ReqHeaders, entry.ReqTrunc)
	respHeaders := headerPairs(entry.RespHeaders)
	respBase64 := bodyBase64Hint(entry.RespBody, headerValue(entry.RespHeaders, "Content-Type"))
	respEncoding := responseEncoding(entry.RespHeaders)
	id := importID()

	suffixes := []string{}
	if reqBase64 || respBase64 {
		suffixes = append(suffixes, " [base64]")
	}
	if entry.ReqTrunc {
		suffixes = append(suffixes, " [req truncated]")
	}
	if respBase64 && respEncoding != "" {
		suffixes = append(suffixes, " [resp "+respEncoding+"]")
	}

	req := SavedRequest{
		ID:         id,
		Name:       importEntryName(method, fullURL) + strings.Join(suffixes, ""),
		Kind:       "http",
		Method:     method,
		URL:        fullURL,
		Params:     parseQueryPairs(rawQuery),
		Headers:    reqHeaders,
		BodyType:   bodyType,
		FormData:   formData,
		URLEncoded: urlEncoded,
		// Raw always keeps the body as recorded: form/urlencoded fields are a
		// structured view, while binary bodies have no other place to live.
		Raw:        entry.ReqBody,
		RawType:    rawType,
		Auth:       AuthInfo{Type: "none"},
		Cookies:    []KeyValue{},
		Assertions: []SavedAssertion{},
		Examples: []SavedExample{{
			ID:      id + "-example",
			Name:    importExampleName(respEncoding, respBase64),
			SavedAt: entrySavedAt(entry.Time),
			Response: APIResponse{
				Status:      entry.Status,
				StatusText:  http.StatusText(entry.Status),
				Headers:     respHeaders,
				Cookies:     []ResponseCookie{},
				Body:        entry.RespBody,
				SizeBytes:   len(entry.RespBody),
				Truncated:   entry.RespTrunc,
				FinalURL:    fullURL,
				Vars:        map[string]string{},
				ScriptLogs:  []ScriptLog{},
				ScriptTests: []ScriptTest{},
			},
		}},
	}
	return filled(req), ""
}

// responseEncoding returns the response's Content-Encoding (lowercased), or ""
// when the response is unencoded.
func responseEncoding(headers http.Header) string {
	encoding := strings.ToLower(strings.TrimSpace(headerValue(headers, "Content-Encoding")))
	if encoding == "identity" {
		return ""
	}
	return encoding
}

// importExampleName marks response examples whose body is compressed and/or
// stored as base64 so the gibberish in the example tab has a visible cause.
func importExampleName(encoding string, base64 bool) string {
	parts := []string{}
	if encoding != "" {
		parts = append(parts, encoding)
	}
	if base64 {
		parts = append(parts, "base64")
	}
	if len(parts) == 0 {
		return "tlsdump"
	}
	return "tlsdump (" + strings.Join(parts, ", ") + ")"
}

// importID names a request imported from a capture. crypto/rand keeps two
// imports in the same session from colliding.
func importID() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return "tlsdump-" + hex.EncodeToString(buf[:])
	}
	return fmt.Sprintf("tlsdump-%d", time.Now().UnixNano())
}

func entrySavedAt(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func schemeForMode(mode string) string {
	if strings.EqualFold(strings.TrimSpace(mode), "http") {
		return "http"
	}
	return "https"
}

// resolveEntryURL completes URI to an absolute URL using Host (or the Host
// header) when URI is origin-form, and returns the URL without its query plus
// the raw query string separately.
func resolveEntryURL(entry tlsdumpEntry) (string, string, error) {
	uri := strings.TrimSpace(entry.URI)
	if uri == "" {
		return "", "", fmt.Errorf("record has no URI")
	}
	lower := strings.ToLower(uri)
	full := uri
	switch {
	case strings.HasPrefix(lower, "http://"), strings.HasPrefix(lower, "https://"):
		// Already absolute.
	case strings.HasPrefix(uri, "//"):
		full = schemeForMode(entry.Mode) + ":" + uri
	default:
		host := strings.TrimSpace(entry.Host)
		if host == "" {
			host = strings.TrimSpace(headerValue(entry.ReqHeaders, "Host"))
		}
		if host == "" {
			return "", "", fmt.Errorf("URI %q is not absolute and no Host was recorded", uri)
		}
		host = strings.TrimRight(host, "/")
		if !strings.HasPrefix(uri, "/") {
			uri = "/" + uri
		}
		full = schemeForMode(entry.Mode) + "://" + host + uri
	}
	parsed, err := url.Parse(full)
	if err != nil || parsed.Host == "" {
		if err == nil {
			err = fmt.Errorf("it has no host")
		}
		return "", "", fmt.Errorf("URI %q cannot be completed to a URL: %v", entry.URI, err)
	}
	rawQuery := parsed.RawQuery
	parsed.RawQuery = ""
	parsed.ForceQuery = false
	parsed.Fragment = ""
	return parsed.String(), rawQuery, nil
}

// parseQueryPairs splits a raw query string into ordered key/value pairs,
// keeping repeated keys and unescaping each side.
func parseQueryPairs(raw string) []KeyValue {
	out := []KeyValue{}
	if raw == "" {
		return out
	}
	for _, part := range strings.Split(raw, "&") {
		if part == "" {
			continue
		}
		key, value, _ := strings.Cut(part, "=")
		if decoded, err := url.QueryUnescape(key); err == nil {
			key = decoded
		}
		if decoded, err := url.QueryUnescape(value); err == nil {
			value = decoded
		}
		out = append(out, KeyValue{Key: key, Value: value})
	}
	return out
}

// headerValue looks a header up case-insensitively and returns its first value.
func headerValue(headers http.Header, name string) string {
	for key, values := range headers {
		if !strings.EqualFold(key, name) || len(values) == 0 {
			continue
		}
		return values[0]
	}
	return ""
}

// headerPairs expands a multi-value header map into key/value rows in a stable
// order, one row per value.
func headerPairs(headers http.Header) []KeyValue {
	names := make([]string, 0, len(headers))
	for name := range headers {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		left, right := strings.ToLower(names[i]), strings.ToLower(names[j])
		if left != right {
			return left < right
		}
		return names[i] < names[j]
	})
	out := []KeyValue{}
	for _, name := range names {
		for _, value := range headers[name] {
			out = append(out, KeyValue{Key: name, Value: value})
		}
	}
	return out
}

// looksLikeBase64 reports whether body looks like the base64 form tlsdump
// writes for non-UTF-8 bytes: valid standard base64 that decodes to non-UTF-8
// data. tlsdump stores UTF-8 bodies verbatim, so that combination is a strong
// hint without a marker field.
func looksLikeBase64(body string) bool {
	if len(body) < 4 || len(body)%4 != 0 {
		return false
	}
	decoded, err := base64.StdEncoding.DecodeString(body)
	if err != nil || len(decoded) == 0 {
		return false
	}
	return !utf8.Valid(decoded)
}

// bodyBase64Hint is looksLikeBase64 plus a guard for JSON content: a numeric
// JSON body such as "1234" can happen to be valid base64 of non-UTF-8 bytes.
func bodyBase64Hint(body, contentType string) bool {
	if !looksLikeBase64(body) {
		return false
	}
	mediaType := parseMediaType(contentType)
	if (mediaType == "" || mediaType == "application/json" || mediaType == "text/json" || strings.HasSuffix(mediaType, "+json")) && json.Valid([]byte(body)) {
		return false
	}
	return true
}

// mapRequestBody infers the body type from the request's Content-Type and
// fills the matching structured field. It returns whether the recorded body
// looks like base64. A truncated body is never parsed into structured fields:
// a partial form/urlencoded view would silently misrepresent it.
func mapRequestBody(body string, headers http.Header, truncated bool) (bodyType, rawType string, urlEncoded []KeyValue, formData []FormField, base64Hint bool) {
	urlEncoded = []KeyValue{}
	formData = []FormField{}
	rawType = "json"
	if body == "" {
		return "none", rawType, urlEncoded, formData, false
	}
	contentType := headerValue(headers, "Content-Type")
	mediaType := parseMediaType(contentType)
	base64Hint = bodyBase64Hint(body, contentType)

	tryURLEncoded := func() {
		bodyType = "urlencoded"
		rawType = "text"
		if base64Hint || truncated {
			return
		}
		urlEncoded = parseQueryPairs(body)
	}
	tryFormData := func() {
		bodyType = "formData"
		rawType = "text"
		if base64Hint || truncated {
			return
		}
		formData = parseMultipartFields(body, contentType)
	}

	switch {
	case mediaType == "multipart/form-data":
		tryFormData()
	case mediaType == "application/x-www-form-urlencoded":
		tryURLEncoded()
	case mediaType == "application/json", mediaType == "text/json", strings.HasSuffix(mediaType, "+json"):
		bodyType, rawType = "raw", "json"
	case mediaType == "application/xml", mediaType == "text/xml", strings.HasSuffix(mediaType, "+xml"):
		bodyType, rawType = "raw", "xml"
	case mediaType == "text/html", mediaType == "application/xhtml+xml":
		bodyType, rawType = "raw", "html"
	case mediaType == "":
		bodyType, rawType = "raw", "text"
		switch {
		case base64Hint:
			bodyType = "binary"
		case json.Valid([]byte(body)):
			rawType = "json"
		case looksLikeHTML(body):
			rawType = "html"
		case looksLikeXML(body):
			rawType = "xml"
		}
	case strings.HasPrefix(mediaType, "text/"),
		mediaType == "application/javascript",
		mediaType == "application/x-javascript",
		mediaType == "application/graphql":
		bodyType, rawType = "raw", "text"
	default:
		bodyType, rawType = "binary", "text"
	}
	return bodyType, rawType, urlEncoded, formData, base64Hint
}

func parseMediaType(contentType string) string {
	if strings.TrimSpace(contentType) == "" {
		return ""
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		mediaType = strings.TrimSpace(strings.Split(contentType, ";")[0])
	}
	return strings.ToLower(mediaType)
}

func looksLikeHTML(body string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(body))
	return strings.HasPrefix(trimmed, "<!doctype html") || strings.HasPrefix(trimmed, "<html")
}

func looksLikeXML(body string) bool {
	return strings.HasPrefix(strings.TrimSpace(body), "<")
}

// parseMultipartFields turns a multipart body into form-data fields. File
// parts keep a placeholder row (Kind "file") so the user knows a file was
// there, without pretending to have a local path.
func parseMultipartFields(body, contentType string) []FormField {
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return []FormField{}
	}
	boundary := params["boundary"]
	if boundary == "" {
		return []FormField{}
	}
	reader := multipart.NewReader(strings.NewReader(body), boundary)
	fields := []FormField{}
	for {
		part, err := reader.NextPart()
		if err != nil {
			return fields
		}
		name := part.FormName()
		if name == "" {
			part.Close()
			continue
		}
		data, _ := io.ReadAll(part)
		part.Close()
		filename := part.FileName()
		if filename != "" {
			fields = append(fields, FormField{
				Key:         name,
				ContentType: part.Header.Get("Content-Type"),
				Description: fmt.Sprintf("file part: %s (%d bytes)", filename, len(data)),
				Kind:        "file",
			})
			continue
		}
		value := string(data)
		if !utf8.Valid(data) {
			value = base64.StdEncoding.EncodeToString(data)
		}
		fields = append(fields, FormField{
			Key:         name,
			Value:       value,
			ContentType: part.Header.Get("Content-Type"),
			Kind:        "text",
		})
	}
}

func importEntryName(method, fullURL string) string {
	host := fullURL
	path := ""
	if parsed, err := url.Parse(fullURL); err == nil && parsed.Host != "" {
		host = parsed.Host
		path = parsed.EscapedPath()
		if path == "" {
			path = "/"
		}
	}
	return strings.TrimSpace(method + " " + host + path)
}
