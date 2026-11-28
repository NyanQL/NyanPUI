package main

import (
	"bufio"
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"math"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	mcpjsonrpc "github.com/modelcontextprotocol/go-sdk/jsonrpc"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dop251/goja"
	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/parser"
	"github.com/dop251/goja/token"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/natefinch/lumberjack"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"golang.org/x/crypto/argon2"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/transform"
)

// ReceiveLimitsConfig bounds incoming byte counts and JSON nesting depth.
// Zero keeps a safe default; negative limits are configuration errors.
type ReceiveLimitsConfig struct {
	HTTPBodyBytes         int64 `json:"httpBodyBytes"`
	WebSocketMessageBytes int64 `json:"webSocketMessageBytes"`
	MaxJSONDepth          int64 `json:"maxJSONDepth"`
}

const defaultReceiveBytes int64 = 20 << 20
const defaultMaxJSONDepth int64 = 64

// receiveByteCount accepts legacy byte counts and human-readable binary units.
type receiveByteCount int64

func (count *receiveByteCount) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	var value int64
	if len(data) > 0 && data[0] == '"' {
		var text string
		if err := json.Unmarshal(data, &text); err != nil {
			return err
		}
		text = strings.ToUpper(strings.TrimSpace(text))
		end := 0
		for end < len(text) && text[end] >= '0' && text[end] <= '9' {
			end++
		}
		if end == 0 {
			return fmt.Errorf("receiveLimits requires a non-negative integer with an optional B, KB, MB or GB unit")
		}
		parsed, err := strconv.ParseInt(text[:end], 10, 64)
		if err != nil {
			return fmt.Errorf("receiveLimits byte count is out of range")
		}
		var multiplier int64
		switch strings.TrimSpace(text[end:]) {
		case "", "B":
			multiplier = 1
		case "KB", "KIB":
			multiplier = 1 << 10
		case "MB", "MIB":
			multiplier = 1 << 20
		case "GB", "GIB":
			multiplier = 1 << 30
		default:
			return fmt.Errorf("receiveLimits has an invalid size unit (use B, KB, MB or GB)")
		}
		if parsed > math.MaxInt64/multiplier {
			return fmt.Errorf("receiveLimits byte count is out of range")
		}
		value = parsed * multiplier
	} else if err := json.Unmarshal(data, &value); err != nil {
		return fmt.Errorf("receiveLimits requires an integer byte count or a size string: %w", err)
	}
	if value < 0 {
		return fmt.Errorf("receiveLimits values must be non-negative byte counts")
	}
	*count = receiveByteCount(value)
	return nil
}

func (limits *ReceiveLimitsConfig) UnmarshalJSON(data []byte) error {
	var decoded struct {
		HTTPBodyBytes         receiveByteCount `json:"httpBodyBytes"`
		WebSocketMessageBytes receiveByteCount `json:"webSocketMessageBytes"`
		MaxJSONDepth          json.RawMessage  `json:"maxJSONDepth"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	var maxDepth int64
	if len(decoded.MaxJSONDepth) > 0 {
		if err := json.Unmarshal(decoded.MaxJSONDepth, &maxDepth); err != nil || maxDepth < 0 {
			return fmt.Errorf("receiveLimits.maxJSONDepth requires a non-negative integer within int64 range")
		}
	}
	*limits = ReceiveLimitsConfig{HTTPBodyBytes: int64(decoded.HTTPBodyBytes), WebSocketMessageBytes: int64(decoded.WebSocketMessageBytes), MaxJSONDepth: maxDepth}
	return nil
}

func (limits ReceiveLimitsConfig) httpBodyBytes() int64 {
	if limits.HTTPBodyBytes > 0 {
		return limits.HTTPBodyBytes
	}
	return defaultReceiveBytes
}

func (limits ReceiveLimitsConfig) webSocketMessageBytes() int64 {
	if limits.WebSocketMessageBytes > 0 {
		return limits.WebSocketMessageBytes
	}
	return defaultReceiveBytes
}

func (limits ReceiveLimitsConfig) maxJSONDepth() int64 {
	if limits.MaxJSONDepth > 0 {
		return limits.MaxJSONDepth
	}
	return defaultMaxJSONDepth
}

type jsonDepthError struct{ limit int64 }

func (err *jsonDepthError) Error() string {
	return fmt.Sprintf("JSON nesting depth exceeds limit %d", err.limit)
}

// Check the wire document before decoding containers or duplicate keys. This
// scan uses constant space, ignores delimiters inside strings, and stops at the
// first excessive opening delimiter. Syntax validation remains with the decoder.
func validateIncomingJSONDepth(data []byte) error {
	limit := globalConfig.ReceiveLimits.maxJSONDepth()
	var depth int64
	inString, escaped := false, false
	for _, char := range data {
		if inString {
			if escaped {
				escaped = false
			} else if char == '\\' {
				escaped = true
			} else if char == '"' {
				inString = false
			}
			continue
		}
		switch char {
		case '"':
			inString = true
		case '{', '[':
			depth++
			if depth > limit {
				return &jsonDepthError{limit: limit}
			}
		case '}', ']':
			if depth == 0 {
				// An unmatched close is invalid JSON; the decoder will reject it.
				return nil
			}
			depth--
		}
	}
	return nil
}

func jsonInputErrorMessage(err error, fallback string) string {
	var depthError *jsonDepthError
	if errors.As(err, &depthError) {
		return depthError.Error()
	}
	return fallback
}

// Avoid net/http draining a body that the rejected client may never send.
func closeUnreadRequestBody(w http.ResponseWriter, r *http.Request) {
	if r.Body != nil && r.Body != http.NoBody && r.ContentLength != 0 {
		r.Close = true
		if r.ProtoMajor < 2 {
			w.Header().Set("Connection", "close")
			// Stop net/http's post-response body drain without expiring writes.
			// ResponseController also unwraps Gin's response writer.
			_ = http.NewResponseController(w).SetReadDeadline(time.Now())
		}
	}
}

// Read only after the route's header-based authentication and admission checks.
// Never close a partially read server body here: Close can drain unread bytes
// and delay an error response while the peer has stopped sending.
func readBoundedRequestBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	var body []byte
	var err error
	if r.ContentLength > limit {
		err = &http.MaxBytesError{Limit: limit}
	} else if r.Body != nil {
		body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	}
	if err != nil {
		// Gin's writer does not expose net/http's private requestTooLarge hook.
		// Explicitly disable HTTP/1 reuse so the server does not drain the body
		// before flushing a rejection. HTTP/2 closes only the affected stream.
		r.Close = true
		if w != nil && r.ProtoMajor < 2 {
			w.Header().Set("Connection", "close")
			// Stop net/http's post-response body drain without expiring writes.
			// ResponseController also unwraps Gin's response writer.
			_ = http.NewResponseController(w).SetReadDeadline(time.Now())
		}
	}
	return body, err
}

func enforceReceiveBodyLimit(w http.ResponseWriter, r *http.Request) bool {
	limit := globalConfig.ReceiveLimits.httpBodyBytes()
	body, err := readBoundedRequestBody(w, r, limit)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "request body is too large", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "failed to read request body", http.StatusBadRequest)
		}
		return false
	}
	// Keep MaxBytesReader visible to ParseForm, which otherwise adds a 10 MiB cap.
	r.Body = http.MaxBytesReader(w, io.NopCloser(bytes.NewReader(body)), limit)
	return true
}

// HTTPTimeoutsConfig controls HTTP transport deadlines; zero uses defaults.
type HTTPTimeoutsConfig struct {
	ReadHeaderTimeout httpTimeoutDuration `json:"readHeaderTimeout"`
	ReadTimeout       httpTimeoutDuration `json:"readTimeout"`
	WriteTimeout      httpTimeoutDuration `json:"writeTimeout"`
	IdleTimeout       httpTimeoutDuration `json:"idleTimeout"`
}

type httpTimeoutDuration time.Duration

func (duration *httpTimeoutDuration) UnmarshalJSON(data []byte) error {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		*duration = 0
		return nil
	}
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return fmt.Errorf("httpTimeouts requires a duration string such as 30s or 20m: %w", err)
	}
	value, err := time.ParseDuration(strings.TrimSpace(text))
	if err != nil || value < 0 {
		return fmt.Errorf("httpTimeouts requires a non-negative duration such as 30s or 20m")
	}
	*duration = httpTimeoutDuration(value)
	return nil
}

func (duration httpTimeoutDuration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(duration).String())
}

func (duration httpTimeoutDuration) orDefault(fallback time.Duration) time.Duration {
	if duration > 0 {
		return time.Duration(duration)
	}
	return fallback
}

func newConfiguredHTTPServer(address string, handler http.Handler, timeouts HTTPTimeoutsConfig) *http.Server {
	return &http.Server{
		Addr:              address,
		Handler:           handler,
		ReadHeaderTimeout: timeouts.ReadHeaderTimeout.orDefault(30 * time.Second),
		ReadTimeout:       timeouts.ReadTimeout.orDefault(20 * time.Minute),
		WriteTimeout:      timeouts.WriteTimeout.orDefault(30 * time.Minute),
		IdleTimeout:       timeouts.IdleTimeout.orDefault(5 * time.Minute),
		MaxHeaderBytes:    1 << 20,
	}
}

type Config struct {
	HTTPTimeouts           HTTPTimeoutsConfig  `json:"httpTimeouts"`
	ReceiveLimits          ReceiveLimitsConfig `json:"receiveLimits"`
	Name                   string              `json:"name"`
	Profile                string              `json:"profile"`
	Version                string              `json:"version"`
	Port                   int                 `json:"port"`
	CertFile               string              `json:"certPath"`
	KeyFile                string              `json:"keyPath"`
	JavaScriptInclude      []string            `json:"javascript_include"`
	JavaScriptIncludeCache bool                `json:"javascript_include_cache"`
	Log                    LogConfig           `json:"log"`
	APIHotReload           APIHotReloadConfig  `json:"APIHotReload"`
	OAuthStateRoot         string              `json:"oauth_state_directory"`
	MCPClient              *nyanMCPConfig      `json:"mcpClient,omitempty"`
	// Prepared before serving requests; source text is immutable until restart.
	cachedJavaScriptIncludes *string
}

// LogConfig はログ設定を表します。
type LogConfig struct {
	Filename      string `json:"Filename"`
	MaxSize       int    `json:"MaxSize"`
	MaxBackups    int    `json:"MaxBackups"`
	MaxAge        int    `json:"MaxAge"`
	Compress      bool   `json:"Compress"`
	EnableLogging bool   `json:"EnableLogging"`
	Level         string `json:"Level,omitempty"`
}

// ResponseData はAPIのレスポンスデータを表します。
type ResponseData struct {
	Success bool        `json:"success"`
	Error   *ErrorData  `json:"error,omitempty"`
	Data    interface{} `json:"data,omitempty"`
}

// ErrorData はエラーデータを表します。
type ErrorData struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// EndpointConfig はエンドポイントの設定を表します。
type EndpointConfig struct {
	Type                       string                   `json:"type,omitempty"`
	Script                     string                   `json:"script"`
	HTML                       string                   `json:"html"`
	Path                       string                   `json:"path,omitempty"`
	ParamCheck                 string                   `json:"paramCheck,omitempty"`
	OutCheck                   string                   `json:"outCheck,omitempty"`
	ConnectURL                 string                   `json:"connectURL,omitempty"`
	Trigger                    TriggerConfig            `json:"trigger,omitempty"`
	Description                string                   `json:"description"`
	Title                      string                   `json:"title,omitempty"`
	Push                       string                   `json:"push,omitempty"`
	Transport                  string                   `json:"transport,omitempty"`
	ProtocolVersions           []string                 `json:"protocolVersions,omitempty"`
	Resource                   string                   `json:"resource,omitempty"`
	AllowedOrigins             []string                 `json:"allowedOrigins,omitempty"`
	RateLimit                  *MCPRateLimit            `json:"rateLimit,omitempty"`
	MaxConcurrent              int                      `json:"maxConcurrent,omitempty"`
	OAuth                      MCPOAuthHooks            `json:"oauth,omitempty"`
	Tools                      []MCPToolConfig          `json:"tools,omitempty"`
	Instructions               string                   `json:"instructions,omitempty"`
	RedirectURIAllowedPrefixes []string                 `json:"redirectURIAllowedPrefixes,omitempty"`
	SecuritySchemes            []map[string]interface{} `json:"securitySchemes,omitempty"`
	Scopes                     []string                 `json:"scopes,omitempty"`
	Annotations                map[string]interface{}   `json:"annotations,omitempty"`
	legacyTransports           bool
	unknownFields              []string
	presentFields              map[string]bool
}

type MCPRateLimit struct {
	Requests int    `json:"requests"`
	Window   string `json:"window"`
}

func (limit *MCPRateLimit) UnmarshalJSON(data []byte) error {
	type alias MCPRateLimit
	var decoded alias
	if err := decodeExactAPIFields(data, &decoded); err != nil {
		return err
	}
	*limit = MCPRateLimit(decoded)
	return nil
}

type MCPOAuthHooks struct {
	AuthorizationServerMetadata  string   `json:"authorizationServerMetadata,omitempty"`
	ProtectedResourceMetadataAPI string   `json:"protectedResourceMetadata,omitempty"`
	Authorize                    string   `json:"authorize,omitempty"`
	Token                        string   `json:"token,omitempty"`
	Register                     string   `json:"register,omitempty"`
	VerifyAccess                 string   `json:"verifyAccess,omitempty"`
	Scopes                       []string `json:"scopes,omitempty"`
	RedirectURIAllowedPrefixes   []string `json:"redirectURIAllowedPrefixes,omitempty"`
}

func (oauth *MCPOAuthHooks) UnmarshalJSON(data []byte) error {
	type alias MCPOAuthHooks
	var decoded alias
	if err := decodeExactAPIFields(data, &decoded); err != nil {
		return err
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err != nil {
		return err
	}
	allowed := map[string]bool{"authorizationServerMetadata": true, "protectedResourceMetadata": true, "authorize": true, "token": true, "register": true, "verifyAccess": true}
	for key := range object {
		if !allowed[key] {
			return fmt.Errorf("unknown OAuth field %s", key)
		}
	}
	*oauth = MCPOAuthHooks(decoded)
	return nil
}

type MCPToolConfig struct {
	Name            string                   `json:"name"`
	API             string                   `json:"api"`
	Title           string                   `json:"title"`
	Description     string                   `json:"description"`
	InputSchema     map[string]interface{}   `json:"inputSchema"`
	OutputSchema    map[string]interface{}   `json:"outputSchema"`
	SecuritySchemes []map[string]interface{} `json:"securitySchemes,omitempty"`
	Annotations     map[string]interface{}   `json:"annotations,omitempty"`
	legacyObject    bool
}

func (tool *MCPToolConfig) UnmarshalJSON(data []byte) error {
	var name string
	if err := json.Unmarshal(data, &name); err == nil {
		name = strings.TrimSpace(name)
		tool.Name, tool.API = name, name
		return nil
	}
	type alias MCPToolConfig
	var decoded alias
	if err := decodeExactAPIFields(data, &decoded); err != nil {
		return err
	}
	*tool = MCPToolConfig(decoded)
	tool.legacyObject = true
	return nil
}

type TriggerConfig struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

func (trigger *TriggerConfig) UnmarshalJSON(data []byte) error {
	type alias TriggerConfig
	var decoded alias
	if err := decodeExactAPIFields(data, &decoded); err != nil {
		return err
	}
	*trigger = TriggerConfig(decoded)
	return nil
}

// Decode api.json struct fields by their exact JSON tags. encoding/json's
// case-insensitive struct matching must not turn an unknown key into a setting.
// Targets are flat structs; nested configuration types apply their own decoders.
// Maps (API names, schemas and annotations) retain their original keys.
func decodeExactAPIFields(data []byte, target interface{}) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	value := reflect.ValueOf(target).Elem()
	typ := value.Type()
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		name := strings.SplitN(field.Tag.Get("json"), ",", 2)[0]
		if field.PkgPath != "" || name == "" || name == "-" {
			continue
		}
		if raw, exists := fields[name]; exists {
			if err := json.Unmarshal(raw, value.Field(i).Addr().Interface()); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
	}
	return nil
}

func (e *EndpointConfig) UnmarshalJSON(data []byte) error {
	if err := validateCheckPaths(data); err != nil {
		return err
	}
	type endpointConfigAlias EndpointConfig
	var decoded endpointConfigAlias
	if err := decodeExactAPIFields(data, &decoded); err != nil {
		return err
	}
	var raw struct {
		ParamCheckLower string          `json:"paramcheck"`
		Check           string          `json:"check"`
		OutCheckLower   string          `json:"outcheck"`
		Transports      json.RawMessage `json:"transports"`
	}
	if err := decodeExactAPIFields(data, &raw); err != nil {
		return err
	}

	*e = EndpointConfig(decoded)
	if strings.TrimSpace(e.ParamCheck) == "" {
		e.ParamCheck = raw.ParamCheckLower
	}
	if strings.TrimSpace(e.ParamCheck) == "" {
		e.ParamCheck = raw.Check
	}
	if strings.TrimSpace(e.OutCheck) == "" {
		e.OutCheck = raw.OutCheckLower
	}
	e.legacyTransports = len(raw.Transports) != 0
	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err == nil {
		e.presentFields = make(map[string]bool, len(object))
		for key := range object {
			e.presentFields[key] = true
		}
		allowed := map[string]bool{"type": true, "script": true, "html": true, "path": true, "paramCheck": true, "paramcheck": true, "check": true, "outCheck": true, "outcheck": true, "connectURL": true, "trigger": true, "description": true, "title": true, "push": true, "transport": true, "protocolVersions": true, "allowedOrigins": true, "rateLimit": true, "maxConcurrent": true, "oauth": true, "tools": true, "instructions": true, "redirectURIAllowedPrefixes": true, "securitySchemes": true, "scopes": true, "annotations": true, "transports": true}
		for key := range object {
			if !allowed[key] {
				e.unknownFields = append(e.unknownFields, key)
			}
		}
		sort.Strings(e.unknownFields)
	}
	return nil
}

type APIConfig map[string]EndpointConfig

const apiTypeInclude = "include"

// APIConfigSnapshot is one immutable, fully validated generation of api.json.
// Published snapshots are never mutated after publication.
type APIConfigSnapshot struct {
	RootPath   string
	Config     APIConfig
	Sources    map[string]string
	FileStates map[string]APIFileState
	Schedules  map[string]scheduleJobConfig
	WSClients  map[string]wsClientConfig
}

type APIFileState struct {
	Exists bool
	Hash   [sha256.Size]byte
}

type apiConfigLoadResult struct {
	Snapshot *APIConfigSnapshot
}

const (
	schemaSourceParamCheck   = "paramCheck"
	schemaSourceOutCheck     = "outCheck"
	schemaSourceScriptLegacy = "scriptLegacy"
	schemaSourceUnknown      = "unknown"
	maxMCPToolResultBytes    = 2 << 20
	maxMCPResponseBytes      = 4 << 20
	mcpProtocol20250618      = "2025-06-18"
	mcpProtocol20251125      = "2025-11-25"
)

func validateMCPConfiguration(config APIConfig) error {
	oauthOwners := map[string]string{}
	for name, endpoint := range config {
		if strings.TrimSpace(endpoint.Type) != apiTypeMCP {
			continue
		}
		if _, err := canonicalAPIEndpointPath(name); err != nil {
			return fmt.Errorf("MCP endpoint %s has an invalid API name: %w", name, err)
		}
		if endpoint.legacyTransports {
			return fmt.Errorf("MCP endpoint %s uses removed field transports", name)
		}
		if len(endpoint.unknownFields) != 0 {
			return fmt.Errorf("MCP endpoint %s contains unknown field %s", name, endpoint.unknownFields[0])
		}
		mcpFields := map[string]bool{"type": true, "transport": true, "protocolVersions": true, "allowedOrigins": true, "redirectURIAllowedPrefixes": true, "rateLimit": true, "maxConcurrent": true, "oauth": true, "tools": true, "instructions": true}
		for field := range endpoint.presentFields {
			if !mcpFields[field] {
				return fmt.Errorf("MCP endpoint %s contains unsupported field %s", name, field)
			}
		}
		if strings.TrimSpace(endpoint.Path) != "" || strings.TrimSpace(endpoint.Resource) != "" {
			return fmt.Errorf("MCP endpoint %s must not define path or resource", name)
		}
		if endpoint.Transport != "streamable_http" && endpoint.Transport != "stdio" {
			return fmt.Errorf("MCP endpoint %s must define transport as streamable_http or stdio", name)
		}
		if endpoint.Transport == "streamable_http" && len(endpoint.AllowedOrigins) == 0 {
			return fmt.Errorf("MCP endpoint %s must define allowedOrigins", name)
		}
		if endpoint.Transport == "streamable_http" {
			seenOrigins := map[string]bool{}
			for _, origin := range endpoint.AllowedOrigins {
				parsed, err := url.Parse(origin)
				if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
					return fmt.Errorf("MCP endpoint %s has invalid allowedOrigins", name)
				}
				canonical := strings.ToLower(parsed.Scheme) + "://" + strings.ToLower(parsed.Host)
				if seenOrigins[canonical] {
					return fmt.Errorf("MCP endpoint %s has duplicate allowedOrigins", name)
				}
				seenOrigins[canonical] = true
			}
		}
		if len(endpoint.ProtocolVersions) == 0 {
			endpoint.ProtocolVersions = []string{mcpProtocol20251125, mcpProtocol20250618}
		}
		versions := map[string]struct{}{}
		for _, version := range endpoint.ProtocolVersions {
			if version != mcpProtocol20250618 && version != mcpProtocol20251125 {
				return fmt.Errorf("MCP endpoint %s contains unsupported protocolVersion %s", name, version)
			}
			if _, exists := versions[version]; exists {
				return fmt.Errorf("MCP endpoint %s contains duplicate protocolVersion %s", name, version)
			}
			versions[version] = struct{}{}
		}
		if endpoint.RateLimit != nil {
			window, err := time.ParseDuration(endpoint.RateLimit.Window)
			if endpoint.RateLimit.Requests < 1 || endpoint.RateLimit.Requests > 10000 || err != nil || window < time.Second || window > 24*time.Hour {
				return fmt.Errorf("MCP endpoint %s has an invalid rateLimit", name)
			}
		}
		if endpoint.MaxConcurrent < 0 || endpoint.MaxConcurrent > 256 {
			return fmt.Errorf("MCP endpoint %s has an invalid maxConcurrent", name)
		}
		if len(endpoint.Tools) == 0 {
			return fmt.Errorf("MCP endpoint %s must define at least one Tool", name)
		}
		toolNames := map[string]struct{}{}
		for index, tool := range endpoint.Tools {
			if tool.legacyObject {
				return fmt.Errorf("MCP endpoint %s tools must contain API names, not Tool objects", name)
			}
			if tool.Name == "" || tool.API == "" {
				return fmt.Errorf("MCP endpoint %s contains an incomplete Tool", name)
			}
			if _, exists := toolNames[tool.Name]; exists {
				return fmt.Errorf("MCP endpoint %s contains duplicate Tool %s", name, tool.Name)
			}
			toolNames[tool.Name] = struct{}{}
			backing, ok := config[tool.API]
			if !ok {
				return fmt.Errorf("MCP Tool %s references unknown API %s", tool.Name, tool.API)
			}
			if strings.TrimSpace(backing.Type) != "" && strings.TrimSpace(backing.Type) != "api" {
				return fmt.Errorf("MCP Tool %s must reference a normal API", tool.Name)
			}
			info, err := os.Stat(backing.Script)
			if strings.TrimSpace(backing.Script) == "" || err != nil || !info.Mode().IsRegular() {
				return fmt.Errorf("MCP Tool %s script is not a regular file", tool.Name)
			}
			schema, err := resolveAPISchema(backing)
			if err != nil {
				return fmt.Errorf("MCP Tool %s schema: %w", tool.Name, err)
			}
			if schema.Input == nil {
				schema.Input = map[string]interface{}{"type": "object"}
			}
			tool.Title, tool.Description = backing.Title, backing.Description
			if tool.Title == "" {
				tool.Title = tool.Name
			}
			tool.InputSchema, tool.OutputSchema = normalizedMCPInputSchema(schema.Input), schema.Output
			tool.SecuritySchemes, tool.Annotations = backing.SecuritySchemes, backing.Annotations
			if _, err := compileMCPJSONSchema(tool.InputSchema); err != nil {
				return fmt.Errorf("MCP Tool %s has invalid inputSchema: %w", tool.Name, err)
			}
			if tool.OutputSchema != nil {
				if _, err := compileMCPJSONSchema(tool.OutputSchema); err != nil {
					return fmt.Errorf("MCP Tool %s has invalid outputSchema: %w", tool.Name, err)
				}
			}
			endpoint.Tools[index] = tool
		}
		if mcpOAuthConfigured(endpoint.OAuth) {
			if endpoint.Transport != "streamable_http" {
				return fmt.Errorf("MCP endpoint %s OAuth requires streamable_http", name)
			}
			if len(endpoint.RedirectURIAllowedPrefixes) == 0 {
				return fmt.Errorf("MCP endpoint %s OAuth requires redirectURIAllowedPrefixes", name)
			}
			refs := []struct {
				role, api string
			}{{"authorizationServerMetadata", endpoint.OAuth.AuthorizationServerMetadata}, {"protectedResourceMetadata", endpoint.OAuth.ProtectedResourceMetadataAPI}, {"authorize", endpoint.OAuth.Authorize}, {"token", endpoint.OAuth.Token}, {"register", endpoint.OAuth.Register}, {"verifyAccess", endpoint.OAuth.VerifyAccess}}
			seen := map[string]bool{}
			for _, ref := range refs {
				if ref.api == "" {
					return fmt.Errorf("MCP endpoint %s OAuth requires %s", name, ref.role)
				}
				api, ok := config[ref.api]
				if !ok || (api.Type != "" && api.Type != "api") {
					return fmt.Errorf("MCP endpoint %s OAuth %s references invalid API %s", name, ref.role, ref.api)
				}
				if seen[ref.api] {
					return fmt.Errorf("MCP endpoint %s OAuth roles must reference distinct APIs", name)
				}
				seen[ref.api] = true
				if owner := oauthOwners[ref.api]; owner != "" && owner != name {
					return fmt.Errorf("OAuth API %s is owned by multiple MCP endpoints", ref.api)
				}
				oauthOwners[ref.api] = name
				if ref.role != "authorizationServerMetadata" && ref.role != "protectedResourceMetadata" {
					info, err := os.Stat(api.Script)
					if api.Script == "" || err != nil || !info.Mode().IsRegular() {
						return fmt.Errorf("MCP endpoint %s OAuth %s script is not a regular file", name, ref.role)
					}
				}
			}
			verify := config[endpoint.OAuth.VerifyAccess]
			if err := validateUniqueNonemptyStrings(verify.Scopes); err != nil || len(verify.Scopes) == 0 {
				return fmt.Errorf("MCP endpoint %s verifyAccess must define valid scopes", name)
			}
			endpoint.OAuth.Scopes = append([]string(nil), verify.Scopes...)
			endpoint.OAuth.RedirectURIAllowedPrefixes = append([]string(nil), endpoint.RedirectURIAllowedPrefixes...)
			for _, prefix := range endpoint.RedirectURIAllowedPrefixes {
				u, err := url.Parse(prefix)
				if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path == "" || !strings.HasSuffix(u.Path, "/") || u.EscapedPath() != u.Path {
					return fmt.Errorf("MCP endpoint %s has unsafe redirect URI prefix", name)
				}
			}
			allowedScopes := map[string]bool{}
			for _, scope := range verify.Scopes {
				allowedScopes[scope] = true
			}
			for _, tool := range endpoint.Tools {
				required := mcpToolScopes(tool)
				if len(required) == 0 {
					return fmt.Errorf("MCP Tool %s OAuth securitySchemes must define scopes", tool.Name)
				}
				for _, scope := range required {
					if !allowedScopes[scope] {
						return fmt.Errorf("MCP Tool %s requires unsupported scope %s", tool.Name, scope)
					}
				}
			}
		}
		config[name] = endpoint
	}
	return nil
}

func validateUniqueNonemptyStrings(values []string) error {
	seen := map[string]bool{}
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			return fmt.Errorf("values must be non-empty and unique")
		}
		seen[value] = true
	}
	return nil
}

func mcpOAuthConfigured(oauth MCPOAuthHooks) bool {
	return oauth.AuthorizationServerMetadata != "" || oauth.ProtectedResourceMetadataAPI != "" || oauth.Authorize != "" || oauth.Token != "" || oauth.Register != "" || oauth.VerifyAccess != ""
}

func canonicalAPIEndpointPath(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") || strings.ContainsAny(name, "\\?#\r\n\t") {
		return "", fmt.Errorf("invalid API name")
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || part == "." || part == ".." {
			return "", fmt.Errorf("invalid API name")
		}
	}
	path := "/" + name
	if (&url.URL{Path: path}).EscapedPath() != path {
		return "", fmt.Errorf("invalid API name")
	}
	switch path {
	case "/", "/favicon.ico", "/nyan", "/nyan-rpc":
		return "", fmt.Errorf("reserved API name")
	}
	return path, nil
}

type rejectingMCPJSONSchemaLoader struct{}

func (rejectingMCPJSONSchemaLoader) Load(location string) (interface{}, error) {
	return nil, fmt.Errorf("external JSON Schema resource is not allowed: %s", location)
}

func compileMCPJSONSchema(schema map[string]interface{}) (*jsonschema.Schema, error) {
	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft2020)
	compiler.UseLoader(rejectingMCPJSONSchemaLoader{})
	const location = "urn:nyanpui:mcp-schema"
	if err := compiler.AddResource(location, schema); err != nil {
		return nil, err
	}
	return compiler.Compile(location)
}

func validateMCPJSONSchemaValue(schema map[string]interface{}, value interface{}) error {
	compiled, err := compileMCPJSONSchema(schema)
	if err != nil {
		return err
	}
	return compiled.Validate(value)
}

type APISchema struct {
	Input        map[string]interface{}
	Output       map[string]interface{}
	InputSource  string
	OutputSource string
}

type NyanResponse struct {
	Name    string             `json:"name"`
	Profile string             `json:"profile"`
	Version string             `json:"version"`
	Apis    map[string]ApiData `json:"apis"`
}

type ApiData struct {
	Description string `json:"description"`
	Push        string `json:"push,omitempty"`
}

type ExecResult struct {
	Success  bool   `json:"success"`
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
}

type JSONRPCResponse struct {
	JSONRPC string        `json:"jsonrpc"`
	Result  interface{}   `json:"result,omitempty"`
	Error   *JSONRPCError `json:"error,omitempty"`
	ID      interface{}   `json:"id"`
}

type JSONRPCRequest struct {
	JSONRPC string                 `json:"jsonrpc"`
	Method  string                 `json:"method"`
	Params  map[string]interface{} `json:"params"`
	ID      json.RawMessage        `json:"id"`
}

type JSONRPCError struct {
	Code    int         `json:"code"`
	Message string      `json:"message"`
	Data    interface{} `json:"data,omitempty"`
}

type ParamCheckResponse struct {
	Success bool        `json:"success"`
	Status  int         `json:"status"`
	Result  interface{} `json:"result"`
}

type APIResponse struct {
	Status      int
	ContentType string
	Headers     map[string]string
	Body        []byte
}

// このシステムの設定
var globalConfig Config

// ビルド時に -ldflags "-X main.buildVersion=..." で上書き可能
var buildVersion = "v1.1.18"

type serviceFilePath struct {
	Path   string
	Source string
}

type serviceFilePaths struct {
	API    serviceFilePath
	Config serviceFilePath
}

type startupOptions struct {
	Paths     serviceFilePaths
	MCPServer string
}

// api.jsonから取得する設定
var (
	apiConfigMu        sync.RWMutex
	apiConfig          APIConfig // compatibility alias; always matches apiSnapshot.Config
	apiSnapshot        *APIConfigSnapshot
	backgroundRuntimes *backgroundRuntimeManager
)

type mcpRateBucket struct {
	StartedAt time.Time
	Window    time.Duration
	Count     int
}

var mcpRateBuckets = struct {
	sync.Mutex
	Buckets     map[string]mcpRateBucket
	LastCleanup time.Time
}{Buckets: make(map[string]mcpRateBucket)}

var mcpConcurrencyLimiters = struct {
	sync.Mutex
	Limiters map[string]chan struct{}
	Current  map[string]bool
}{Limiters: make(map[string]chan struct{})}

// ストレージ
var storage = make(map[string]string)
var storageMu sync.RWMutex

var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,
	CheckOrigin: func(r *http.Request) bool {
		return true // 必要に応じて、オリジンチェックを行う
	},
}

var wsConnections = struct {
	sync.RWMutex
	conns map[string][]*serverWebSocket
}{
	conns: make(map[string][]*serverWebSocket),
}

type serverWebSocket struct {
	*websocket.Conn
	writeMu sync.Mutex
}

func (conn *serverWebSocket) WriteMessage(messageType int, data []byte) error {
	conn.writeMu.Lock()
	defer conn.writeMu.Unlock()
	return conn.Conn.WriteMessage(messageType, data)
}

func closeServerWebSocket(endpoint string, conn *serverWebSocket) {
	wsConnections.Lock()
	conns := wsConnections.conns[endpoint]
	for i, candidate := range conns {
		if candidate == conn {
			copy(conns[i:], conns[i+1:])
			conns[len(conns)-1] = nil
			conns = conns[:len(conns)-1]
			if len(conns) == 0 {
				delete(wsConnections.conns, endpoint)
			} else {
				wsConnections.conns[endpoint] = conns
			}
			break
		}
	}
	wsConnections.Unlock()
	_ = conn.Close()
}

// main はメイン関数です。
func main() {
	// stdout is reserved for MCP protocol responses, including during startup.
	log.SetOutput(os.Stderr)
	log.SetFlags(0)
	log.SetPrefix("")
	// 実行ファイルのディレクトリを取得
	exePath, err := os.Executable()
	if err != nil {
		fatalStartupError("executable_path_failed", err, "")
	}
	exeDir := filepath.Dir(exePath)

	options, err := resolveStartupOptions(exeDir, os.Args[1:])
	if err != nil {
		fatalStartupError("startup_options_failed", err, "")
	}
	paths := options.Paths
	mcpStdio := options.MCPServer != ""

	// システム設定をロード
	config, err := loadConfig(paths.Config.Path)
	if err != nil {
		fatalStartupError("config_load_failed", err, paths.Config.Path)
	}
	configBaseDir := filepath.Dir(paths.Config.Path)
	apiBaseDir := filepath.Dir(paths.API.Path)
	adjustConfigPaths(configBaseDir, &config)
	globalConfig = config
	if err := setupLogger(configBaseDir); err != nil {
		fatalStartupError("log_level_invalid", err, paths.Config.Path)
	}
	if !mcpStdio {
		if err := validateTLSPaths(config.CertFile, config.KeyFile); err != nil {
			fatalServiceError("tls_config_invalid", err)
		}
	}
	nyanMCPClient, err = loadNyanMCPConfig(globalConfig.MCPClient)
	if err != nil {
		fatalServiceError("mcp_client_config_failed", err)
	}
	watchNyanMCPShutdown(nyanMCPClient)
	if err := globalConfig.prepareJavaScriptIncludes(exeDir); err != nil {
		fatalServiceError("javascript_include_load_failed", err)
	}
	// Suppress Gin's unstructured route and listener diagnostics.
	gin.DefaultWriter = io.Discard
	gin.DefaultErrorWriter = io.Discard
	serviceLog(slog.LevelInfo, "starting", "binary_version", buildVersion, "go_version", runtime.Version(), "config_version", globalConfig.Version)
	serviceLog(slog.LevelInfo, "config_loaded", "file", paths.Config.Path, "source", paths.Config.Source)

	// API設定をロードし、background定義を公開前に全件検証する。
	initialConfig, err := readAPIConfigGraph(paths.API.Path, apiBaseDir)
	if err != nil {
		fatalServiceError("api_config_load_failed", err, "file", paths.API.Path)
	}
	publishAPISnapshot(initialConfig.Snapshot)
	serviceLog(slog.LevelInfo, "api_config_loaded", "file", paths.API.Path, "source", paths.API.Source, "api_count", len(initialConfig.Snapshot.Config))
	if mcpStdio {
		mcp, selectErr := selectMCPStdioServer(initialConfig.Snapshot, options.MCPServer)
		if selectErr != nil {
			fatalServiceError("mcp_stdio_selection_failed", selectErr)
		}
		serviceLog(slog.LevelInfo, "mcp_stdio_starting", "api", options.MCPServer)
		if serveErr := serveMCPStdio(os.Stdin, os.Stdout, initialConfig.Snapshot, mcp); serveErr != nil {
			fatalServiceError("mcp_stdio_failed", serveErr)
		}
		serviceLog(slog.LevelInfo, "mcp_stdio_stopped", "api", options.MCPServer)
		return
	}
	apiHotReloadInterval, err := parseAPIHotReloadInterval(config.APIHotReload.Interval)
	if err != nil {
		fatalServiceError("api_hot_reload_interval_invalid", err)
	}
	backgroundRuntimes = newBackgroundRuntimeManager()
	backgroundRuntimes.reconcile(initialConfig.Snapshot.Schedules, initialConfig.Snapshot.WSClients)
	if config.APIHotReload.Enabled {
		serviceLog(slog.LevelInfo, "api_hot_reload_enabled", "interval", apiHotReloadInterval.String())
		go watchAPIConfigGraph(paths.API.Path, apiBaseDir, apiHotReloadInterval, initialConfig.Snapshot.FileStates)
	} else {
		serviceLog(slog.LevelInfo, "api_hot_reload_disabled")
	}

	gin.DisableConsoleColor()
	r := gin.New()
	r.Use(serviceRecovery())
	r.SetTrustedProxies(nil)
	r.Use(CORSMiddleware())
	r.Use(receiveLimitMiddleware())
	r.StaticFile("/favicon.ico", resolvePath(exeDir, "./html/favicon.ico"))
	r.Static("/css", resolvePath(exeDir, "./html/css"))
	r.Static("/images", resolvePath(exeDir, "./html/images"))
	r.Static("/js", resolvePath(exeDir, "./html/js"))

	r.GET("/nyan", handleNyan)
	r.GET("/nyan/*apiName", handleNyanDetail)
	r.POST("/nyan-rpc", handleJSONRPC)

	r.Any("/", func(c *gin.Context) {
		if dispatchMCPOrOAuth(c) {
			return
		}
		// クエリパラメータ "api" をチェック
		apiName := c.Query("api")
		if apiName != "" {
			if handleAPIRequestOrWebSocket(c, apiName) {
				return
			} else {
				c.JSON(http.StatusNotFound, gin.H{"error": "API not found"})
				return
			}
		}
		// "api" パラメータがなければ、デフォルトで "html" を使用
		if !handleAPIRequestOrWebSocket(c, "html") {
			c.JSON(http.StatusNotFound, gin.H{"error": "API not found"})
		}
	})

	r.NoRoute(func(c *gin.Context) {
		if dispatchMCPOrOAuth(c) {
			return
		}
		if dispatchDynamicEndpoint(c) {
			return
		}
		c.JSON(http.StatusNotFound, gin.H{"error": "API not found"})
	})

	// HTTPSサーバーを起動するかどうかを判断
	certFile := resolvePath(exeDir, globalConfig.CertFile)
	keyFile := resolvePath(exeDir, globalConfig.KeyFile)
	server := newConfiguredHTTPServer(fmt.Sprintf(":%d", globalConfig.Port), r.Handler(), globalConfig.HTTPTimeouts)
	server.ErrorLog = httpServerErrorLogger()
	if globalConfig.CertFile != "" && globalConfig.KeyFile != "" {
		serviceLog(slog.LevelInfo, "http_server_starting", "transport", "https", "port", globalConfig.Port)
		err = server.ListenAndServeTLS(certFile, keyFile)
		if err != nil {
			fatalServiceError("https_server_failed", err)
		}
	} else {
		serviceLog(slog.LevelInfo, "http_server_starting", "transport", "http", "port", globalConfig.Port)
		err = server.ListenAndServe()
		if err != nil {
			fatalServiceError("http_server_failed", err)
		}
	}
}

// resolvePath は絶対パスを返すユーティリティ関数です。
func resolvePath(baseDir, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(baseDir, path)
}

// Expand only configuration filesystem paths, once, before resolving their base.
// Runtime filenames and non-path settings are not environment templates.
func resolveConfigPathFromBase(baseDir, pathValue string) string {
	return resolvePathFromBase(baseDir, os.ExpandEnv(pathValue))
}

// An explicitly configured check must not silently become an absent check.
func validateCheckPaths(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	for _, name := range []string{"paramCheck", "paramcheck", "check", "outCheck", "outcheck"} {
		raw, exists := fields[name]
		if !exists {
			continue
		}
		var path string
		if err := json.Unmarshal(raw, &path); err != nil {
			return fmt.Errorf("%s must be a non-empty file path: %w", name, err)
		}
		if strings.TrimSpace(os.ExpandEnv(path)) == "" {
			return fmt.Errorf("%s must be a non-empty file path after environment expansion; omit it to disable the check", name)
		}
	}
	return nil
}

func resolvePathFromBase(baseDir, pathValue string) string {
	if strings.TrimSpace(pathValue) == "" || filepath.IsAbs(pathValue) {
		return pathValue
	}
	return filepath.Join(baseDir, pathValue)
}

func resolveServiceFilePaths(execDir string, args []string) (serviceFilePaths, error) {
	options, err := resolveStartupOptions(execDir, args)
	return options.Paths, err
}

func resolveStartupOptions(execDir string, args []string) (startupOptions, error) {
	flags := flag.NewFlagSet("NyanPUI", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	apiFlag := flags.String("api", "", "path to api.json")
	configFlag := flags.String("config", "", "path to config.json")
	mcpServerFlag := flags.String("mcp-server", "", "MCP API name selected for stdio mode")
	if err := flags.Parse(args); err != nil {
		return startupOptions{}, err
	}
	if flags.NArg() != 0 {
		return startupOptions{}, fmt.Errorf("unexpected command arguments: %s", strings.Join(flags.Args(), " "))
	}

	apiPath, apiSource := chooseServiceFilePath(*apiFlag, "NYAN_API_PATH", filepath.Join(execDir, "api.json"), "--api")
	configPath, configSource := chooseServiceFilePath(*configFlag, "NYAN_CONFIG_PATH", filepath.Join(execDir, "config.json"), "--config")

	resolvedAPIPath, err := resolveExistingServiceFilePath(apiPath, "api", apiSource)
	if err != nil {
		return startupOptions{}, err
	}
	resolvedConfigPath, err := resolveExistingServiceFilePath(configPath, "config", configSource)
	if err != nil {
		return startupOptions{}, err
	}

	return startupOptions{Paths: serviceFilePaths{
		API:    serviceFilePath{Path: resolvedAPIPath, Source: apiSource},
		Config: serviceFilePath{Path: resolvedConfigPath, Source: configSource},
	}, MCPServer: strings.TrimSpace(*mcpServerFlag)}, nil
}

func chooseServiceFilePath(cliValue, envName, defaultPath, cliSource string) (string, string) {
	if strings.TrimSpace(cliValue) != "" {
		return cliValue, cliSource
	}
	if envValue := strings.TrimSpace(os.Getenv(envName)); envValue != "" {
		return envValue, envName
	}
	return defaultPath, "default"
}

func resolveExistingServiceFilePath(pathValue, label, source string) (string, error) {
	resolvedPath, err := filepath.Abs(pathValue)
	if err != nil {
		return "", fmt.Errorf("%s file path could not be resolved: %s (source: %s): %w", label, pathValue, source, err)
	}
	info, err := os.Stat(resolvedPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("%s file not found: %s (source: %s): %w", label, resolvedPath, source, err)
		}
		return "", fmt.Errorf("%s file cannot be accessed: %s (source: %s): %w", label, resolvedPath, source, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("%s file is a directory: %s (source: %s): %w", label, resolvedPath, source, &os.PathError{Op: "stat", Path: resolvedPath, Err: errors.New("path is a directory")})
	}
	return resolvedPath, nil
}

// Both empty paths select HTTP. HTTPS requires both files before startup.
func validateTLSPaths(certPath, keyPath string) error {
	if certPath == "" && keyPath == "" {
		return nil
	}
	if certPath == "" || keyPath == "" {
		return fmt.Errorf("certPath and keyPath must both be configured or both be empty")
	}
	for _, field := range []struct{ name, path string }{{"certPath", certPath}, {"keyPath", keyPath}} {
		info, err := os.Stat(field.path)
		if err != nil {
			return fmt.Errorf("invalid %s: %w", field.name, err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%s must refer to a regular file", field.name)
		}
	}
	return nil
}

func adjustConfigPaths(configBaseDir string, config *Config) {
	config.CertFile = resolveConfigPathFromBase(configBaseDir, config.CertFile)
	config.KeyFile = resolveConfigPathFromBase(configBaseDir, config.KeyFile)
	config.Log.Filename = resolveConfigPathFromBase(configBaseDir, config.Log.Filename)
	config.OAuthStateRoot = resolveConfigPathFromBase(configBaseDir, config.OAuthStateRoot)
	for i, includePath := range config.JavaScriptInclude {
		config.JavaScriptInclude[i] = resolveConfigPathFromBase(configBaseDir, includePath)
	}
}

// loadConfig は設定ファイルを読み込みます。
func loadConfig(filename string) (Config, error) {
	var config Config
	applyConfigDefaults(&config)

	// 設定ファイルを読み込む
	data, err := os.ReadFile(filename)
	if err != nil {
		return config, err
	}

	// 設定ファイルの内容をConfig構造体にパースする
	if err := json.Unmarshal(data, &config); err != nil {
		return config, err
	}
	return config, nil
}

// apiの設定を読み込みます。
func loadAPIConfig(filePath string, apiBaseDir string) error {
	loaded, err := readAPIConfigGraph(filePath, apiBaseDir)
	if err != nil {
		return err
	}
	publishAPISnapshot(loaded.Snapshot)
	return nil
}

func adjustAPIConfigPaths(config APIConfig, apiBaseDir string) {
	for apiKey, endpoint := range config {
		endpoint.Script = resolveConfigPathFromBase(apiBaseDir, endpoint.Script)
		endpoint.HTML = resolveConfigPathFromBase(apiBaseDir, endpoint.HTML)
		if strings.TrimSpace(endpoint.Type) != apiTypeMCP {
			endpoint.Path = resolveConfigPathFromBase(apiBaseDir, endpoint.Path)
		}
		endpoint.ParamCheck = resolveConfigPathFromBase(apiBaseDir, endpoint.ParamCheck)
		endpoint.OutCheck = resolveConfigPathFromBase(apiBaseDir, endpoint.OutCheck)
		config[apiKey] = endpoint
	}
}

// handleAPIRequestOrWebSocket はAPIリクエストまたはWebSocketリクエストを処理します。
func handleAPIRequestOrWebSocket(c *gin.Context, apiName string) bool {
	snapshot := currentAPISnapshot()
	if snapshot == nil {
		return false
	}
	config, ok := snapshot.Config[apiName]
	if !ok || !isRequestAPI(config) {
		return false
	}
	if websocket.IsWebSocketUpgrade(c.Request) {
		handleWebSocketWithSnapshot(c, snapshot, apiName, config)
	} else {
		handleAPIRequestWithSnapshot(c, snapshot, config)
	}
	return true
}

// handleAPIRequest はAPIリクエストを処理します。
func handleAPIRequest(c *gin.Context, config EndpointConfig) {
	handleAPIRequestWithSnapshot(c, currentAPISnapshot(), config)
}

func handleAPIRequestWithSnapshot(c *gin.Context, snapshot *APIConfigSnapshot, config EndpointConfig) {
	// HTTP/2サーバープッシュの処理は削除

	// 実行ファイルのディレクトリを取得
	exePath, err := os.Executable()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get executable path"})
		return
	}
	exeDir := filepath.Dir(exePath)

	allParams, err := collectRequestParams(c, "")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": jsonInputErrorMessage(err, "Invalid JSON data")})
		return
	}

	// スクリプトとHTMLファイルのパスを取得
	scriptPath := resolvePath(exeDir, config.Script)
	htmlPath := ""
	if strings.TrimSpace(config.HTML) != "" {
		htmlPath = resolvePath(exeDir, config.HTML)
	}

	if allowed, handled := runParamCheckWithSnapshot(c, snapshot, config, exeDir, htmlPath, allParams); handled {
		return
	} else if !allowed {
		return
	}

	var response APIResponse
	allowsPush := true
	// scriptが空の場合、HTMLファイルの内容をそのまま返す
	if config.Script == "" {
		htmlContent, err := os.ReadFile(htmlPath)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load HTML file"})
			return
		}
		response = APIResponse{
			Status:      http.StatusOK,
			ContentType: "text/html; charset=utf-8",
			Headers:     map[string]string{},
			Body:        htmlContent,
		}
	} else {
		// JavaScriptを実行し、結果を取得
		resultValue, err := runJavaScriptValueWithContext(snapshot, c, scriptPath, htmlPath, allParams)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}

		var exported interface{}
		if resultValue != nil && !goja.IsUndefined(resultValue) && !goja.IsNull(resultValue) {
			exported = resultValue.Export()
		}
		allowsPush = exportedResultAllowsPush(exported)
		response, _, err = responseFromExportedJSValue(resultValue, exported)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}

	allowsPush = allowsPush && responseAllowsPush(response)
	if handled := runOutCheckWithSnapshot(c, snapshot, config, exeDir, htmlPath, allParams, &response); handled {
		return
	}

	writeAPIResponse(c, response)
	// 応答形式によらず、エラーでない最終応答の場合だけPushを実行する。
	if allowsPush && responseAllowsPush(response) {
		performPushWithContext(snapshot, c, config, allParams)
	}
}

func handleWebSocketWithSnapshot(c *gin.Context, snapshot *APIConfigSnapshot, endpoint string, config EndpointConfig) {
	allParams, err := collectRequestParams(c, endpoint)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": jsonInputErrorMessage(err, "Invalid request parameters")})
		return
	}
	exePath, err := os.Executable()
	if err != nil {
		c.Status(http.StatusInternalServerError)
		return
	}
	exeDir := filepath.Dir(exePath)
	if allowed, handled := runParamCheckWithSnapshot(c, snapshot, config, exeDir, config.HTML, allParams); handled || !allowed {
		return
	}
	// Handshake checks are complete. Do not retain the buffered HTTP body
	// throughout the lifetime of the WebSocket connection.
	c.Request.Body = http.NoBody
	rawConn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		logServiceError(slog.LevelWarn, "websocket_upgrade_failed", err, "endpoint", endpoint)
		return
	}
	rawConn.SetReadLimit(globalConfig.ReceiveLimits.webSocketMessageBytes())
	conn := &serverWebSocket{Conn: rawConn}
	wsConnections.Lock()
	wsConnections.conns[endpoint] = append(wsConnections.conns[endpoint], conn)
	wsConnections.Unlock()
	defer closeServerWebSocket(endpoint, conn)
	for {
		messageType, message, err := conn.ReadMessage()
		if err != nil {
			logWebSocketDisconnect("websocket_disconnected", endpoint, err)
			break
		}
		serviceLog(slog.LevelDebug, "websocket_message_received", "endpoint", endpoint, "bytes", len(message))
		if err := validateIncomingJSONDepth(message); err != nil {
			_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.ClosePolicyViolation, err.Error()), time.Now().Add(time.Second))
			break
		}
		var req map[string]interface{}
		if err := json.Unmarshal(message, &req); err != nil {
			_ = conn.WriteMessage(messageType, []byte("Invalid JSON"))
			continue
		}
		// Validate the original JSON types before merging parameters. Decoding
		// into map[string]string would silently turn null into an empty string.
		stringsOnly := true
		for _, value := range req {
			if _, ok := value.(string); !ok {
				stringsOnly = false
				break
			}
		}
		if !stringsOnly {
			_ = conn.WriteMessage(messageType, []byte("Invalid JSON"))
			continue
		}
		apiName, requested := req["api"].(string)
		if !requested {
			if err := conn.WriteMessage(messageType, message); err != nil {
				break
			}
			continue
		}
		snapshot := currentAPISnapshot()
		if snapshot == nil {
			_ = conn.WriteMessage(messageType, []byte("API configuration is not loaded"))
			continue
		}
		apiCfg, found := snapshot.Config[apiName]
		if !found || !isRequestAPI(apiCfg) {
			_ = conn.WriteMessage(messageType, []byte(fmt.Sprintf("API %s not found", apiName)))
			continue
		}
		params := cloneParams(allParams)
		for key, value := range req {
			params[key] = value
		}
		if err := validateExternalRequestParams(params); err != nil {
			_ = conn.WriteMessage(messageType, []byte("Invalid request parameters"))
			continue
		}
		htmlPath := resolvePathFromBase(exeDir, apiCfg.HTML)
		if _, check := evaluateParamCheckWithSnapshot(c, snapshot, apiCfg, exeDir, htmlPath, params); check != nil {
			encoded, _ := json.Marshal(check)
			_ = conn.WriteMessage(messageType, encoded)
			continue
		}

		content, err := os.ReadFile(htmlPath)
		if err != nil {
			_ = conn.WriteMessage(messageType, []byte(fmt.Sprintf("Failed to read HTML file for API %s: %v", apiName, err)))
			continue
		}
		response := APIResponse{Status: http.StatusOK, ContentType: "text/html; charset=utf-8", Headers: map[string]string{}, Body: content}
		if !checkWebSocketScript(conn, snapshot, c, apiCfg.OutCheck, exeDir, htmlPath, outputCheckParams(params, response), "outCheck") {
			continue
		}
		if err := conn.WriteMessage(websocket.TextMessage, content); err != nil {
			break
		}
	}
}

func checkWebSocketScript(conn *serverWebSocket, snapshot *APIConfigSnapshot, requestContext *gin.Context, checkPath, exeDir, htmlPath string, params map[string]interface{}, checkName string) bool {
	if strings.TrimSpace(checkPath) == "" {
		return true
	}
	value, err := runJavaScriptValueWithContext(snapshot, requestContext, resolvePath(exeDir, checkPath), htmlPath, params)
	response := ParamCheckResponse{}
	if err == nil {
		response, err = parseCheckResponse(value, checkName)
	}
	if err != nil {
		response = newParamCheckError(http.StatusInternalServerError, err.Error())
	}
	if response.Success {
		return true
	}
	encoded, _ := json.Marshal(response)
	_ = conn.WriteMessage(websocket.TextMessage, encoded)
	return false
}

// runJavaScript はJavaScriptを実行します。
func runJavaScript(scriptPath string, htmlPath string, allParams map[string]interface{}) (string, error) {
	return runJavaScriptWithSnapshot(currentAPISnapshot(), scriptPath, htmlPath, allParams)
}

func runJavaScriptWithSnapshot(snapshot *APIConfigSnapshot, scriptPath string, htmlPath string, allParams map[string]interface{}) (string, error) {
	value, err := runJavaScriptValueWithSnapshot(snapshot, scriptPath, htmlPath, allParams)
	if err != nil {
		return "", err
	}
	return javaScriptValueString(value)
}

// Result coercion can execute JavaScript even after RunString has succeeded.
func javaScriptValueString(value goja.Value) (result string, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			if exception, ok := recovered.(*goja.Exception); ok {
				result, err = "", exception
			} else {
				panic(recovered)
			}
		}
	}()
	return value.String(), nil
}

func callNyanAPIFromVMWithSnapshot(snapshot *APIConfigSnapshot, apiName string, allParams map[string]interface{}) (interface{}, error) {
	return callNyanAPIFromVMWithContext(snapshot, nil, apiName, allParams)
}

func callNyanAPIFromVMWithContext(snapshot *APIConfigSnapshot, requestContext *gin.Context, apiName string, allParams map[string]interface{}) (interface{}, error) {
	if strings.TrimSpace(apiName) == "" {
		return nil, fmt.Errorf("api name is required")
	}

	if snapshot == nil {
		return nil, fmt.Errorf("API configuration is not loaded")
	}
	apiCfg, found := snapshot.Config[apiName]
	if !found {
		return nil, fmt.Errorf("API config not found: %s", apiName)
	}
	if strings.TrimSpace(apiCfg.Type) == apiTypeWSClient {
		return nil, fmt.Errorf("API %s is ws_client and cannot be called by nyanCallMe", apiName)
	}
	if strings.TrimSpace(apiCfg.Type) == apiTypeSchedule {
		return nil, fmt.Errorf("API %s is schedule and cannot be called by nyanCallMe", apiName)
	}
	if strings.TrimSpace(apiCfg.Script) == "" {
		return nil, fmt.Errorf("script not found for API %s", apiName)
	}

	params := make(map[string]interface{}, len(allParams)+1)
	for key, value := range allParams {
		params[key] = value
	}
	params["api"] = apiName

	exePath, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("failed to get executable path: %w", err)
	}
	exeDir := filepath.Dir(exePath)
	if _, check := evaluateParamCheckWithSnapshot(requestContext, snapshot, apiCfg, exeDir, apiCfg.HTML, params); check != nil {
		if !check.Success {
			return nil, internalAPICheckError(apiName, "paramCheck", *check)
		}
		return map[string]interface{}{"success": check.Success, "status": check.Status, "result": check.Result}, nil
	}

	resultValue, err := runJavaScriptValueWithContext(snapshot, requestContext, apiCfg.Script, apiCfg.HTML, params)
	if err != nil {
		return nil, fmt.Errorf("failed to run API %s: %w", apiName, err)
	}
	var exported interface{}
	if resultValue != nil && !goja.IsUndefined(resultValue) && !goja.IsNull(resultValue) {
		exported = resultValue.Export()
	}
	allowsPush := exportedResultAllowsPush(exported)
	response := APIResponse{Status: http.StatusOK}
	if strings.TrimSpace(apiCfg.OutCheck) != "" || apiCfg.Push != "" {
		response.ContentType = "text/html; charset=utf-8"
		response.Headers = map[string]string{}
		if hasHTTPResponseFields(exported) {
			response, _, err = responseFromExportedJSValue(resultValue, exported)
		} else if text, isString := exported.(string); isString {
			response.Body = []byte(text)
		} else if strings.TrimSpace(apiCfg.OutCheck) != "" {
			// Internal calls return values, not HTTP text. Serialize only for
			// the checker; Push already inspected the exported value above.
			// In particular, never call JavaScript toString on an array.
			response.Body, err = json.Marshal(exported)
			response.ContentType = "application/json; charset=utf-8"
		}
		if err != nil {
			if strings.TrimSpace(apiCfg.OutCheck) != "" {
				return nil, fmt.Errorf("invalid response from API %s: %w", apiName, err)
			}
			allowsPush = false
		}
		allowsPush = allowsPush && responseAllowsPush(response)
		if check := evaluateOutCheckWithSnapshot(requestContext, snapshot, apiCfg, exeDir, apiCfg.HTML, params, &response); check != nil {
			return nil, internalAPICheckError(apiName, "outCheck", *check)
		}
	}

	if allowsPush && responseAllowsPush(response) {
		performPushWithContext(snapshot, requestContext, apiCfg, params)
	}
	if asText, ok := exported.(string); ok {
		var parsed interface{}
		if json.Unmarshal([]byte(asText), &parsed) == nil {
			return parsed, nil
		}
	}
	return exported, nil
}

func internalAPICheckError(apiName, stage string, check ParamCheckResponse) error {
	encoded, err := json.Marshal(check)
	if err != nil {
		return fmt.Errorf("API %s %s rejected (status %d)", apiName, stage, check.Status)
	}
	return fmt.Errorf("API %s %s rejected: %s", apiName, stage, encoded)
}

func runJavaScriptValueWithSnapshot(snapshot *APIConfigSnapshot, scriptPath string, htmlPath string, allParams map[string]interface{}) (goja.Value, error) {
	return runJavaScriptValueWithContext(snapshot, nil, scriptPath, htmlPath, allParams)
}

func readJavaScriptIncludeFiles(exeDir string, paths []string) (string, error) {
	var source strings.Builder
	for _, includePath := range paths {
		includePath = resolvePath(exeDir, includePath)
		code, err := os.ReadFile(includePath)
		if err != nil {
			return "", fmt.Errorf("failed to read included JS file %s: %w", includePath, err)
		}
		serviceLog(slog.LevelDebug, "script_include_loaded", "file", includePath)
		source.Write(code)
		source.WriteByte('\n')
	}
	return source.String(), nil
}

// Called after config-relative paths are resolved and before starting workers.
// Only source text is cached; each execution still creates a fresh goja runtime.
func (cfg *Config) prepareJavaScriptIncludes(exeDir string) error {
	cfg.cachedJavaScriptIncludes = nil
	if !cfg.JavaScriptIncludeCache {
		return nil
	}
	source, err := readJavaScriptIncludeFiles(exeDir, cfg.JavaScriptInclude)
	if err != nil {
		return err
	}
	cfg.cachedJavaScriptIncludes = &source
	return nil
}

func (cfg *Config) javaScriptIncludes(exeDir string) (string, error) {
	if !cfg.JavaScriptIncludeCache {
		return readJavaScriptIncludeFiles(exeDir, cfg.JavaScriptInclude)
	}
	if cfg.cachedJavaScriptIncludes == nil {
		return "", errors.New("javascript include cache has not been initialized")
	}
	return *cfg.cachedJavaScriptIncludes, nil
}

func runJavaScriptValueWithContext(snapshot *APIConfigSnapshot, requestContext *gin.Context, scriptPath string, htmlPath string, allParams map[string]interface{}) (_ goja.Value, runErr error) {
	defer func() {
		if runErr != nil {
			logServiceError(slog.LevelError, "script_failed", runErr, "file", scriptPath)
		}
	}()
	// 実行ファイルのディレクトリを取得
	exePath, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("Failed to get executable path: %v", err)
	}
	exeDir := filepath.Dir(exePath)

	// スクリプトのパスを解決
	scriptPath = resolvePath(exeDir, scriptPath)

	// goja ランタイムのセットアップ（リクエストごとに新しいランタイムを作る）
	mcpContext := nyanMCPGinParent(requestContext)
	mcpMode := "operation"
	if strings.TrimSpace(htmlPath) != "" {
		mcpMode = "render"
		mcpContext = context.WithValue(mcpContext, nyanMCPModeKey{}, "render")
		requestContext = nyanMCPGinWithContext(requestContext, mcpContext)
	}
	runtime := setupGojaRuntimeWithContext(snapshot, requestContext)
	registerNyanMCP(runtime, nyanMCPClient, mcpContext, scriptPath, mcpMode)
	if stateRoot, ok := allParams["state_directory"].(string); ok && stateRoot != "" {
		setupOAuthStateRuntime(runtime, stateRoot)
	}

	jsLibCode, err := globalConfig.javaScriptIncludes(exeDir)
	if err != nil {
		return nil, err
	}

	var htmlJS string
	if strings.TrimSpace(htmlPath) == "" {
		htmlJS = "const nyanHtmlCode = \"\";\n"
	} else {
		// HTMLファイルを読み込み
		htmlPath = resolvePath(exeDir, htmlPath)
		htmlCodeBytes, err := os.ReadFile(htmlPath)
		if err != nil {
			return nil, fmt.Errorf("failed to load HTML file: %v", err)
		}
		escapedHTML := strconv.Quote(string(htmlCodeBytes))
		htmlJS = fmt.Sprintf("const nyanHtmlCode = %s;\n", escapedHTML)
	}

	// リクエストパラメータをJSON文字列に変換してJavaScript変数として設定
	allParamsJSON, err := json.Marshal(allParams)
	if err != nil {
		return nil, err
	}
	// Parse JSON as data so __proto__ remains an ordinary own property. Do this
	// before user code can shadow or replace JSON.parse.
	paramsLiteral, err := json.Marshal(string(allParamsJSON))
	if err != nil {
		return nil, err
	}
	if _, err := runtime.RunString(fmt.Sprintf("const nyanAllParams = JSON.parse(%s);", paramsLiteral)); err != nil {
		return nil, err
	}
	// JavaScriptファイル本体を読み込み
	jsCodeBytes, err := os.ReadFile(scriptPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read JavaScript file: %v", err)
	}

	// 全体の JavaScript コードを結合
	fullJSCode := jsLibCode + htmlJS + string(jsCodeBytes)

	// スクリプトを実行
	value, err := runtime.RunString(fullJSCode)
	if err != nil {
		return nil, err
	}

	return value, nil
}

func collectRequestParams(c *gin.Context, defaultAPI string) (map[string]interface{}, error) {
	allParams := make(map[string]interface{})
	var bodyMode interface{}
	var hasBodyMode bool

	if err := c.Request.ParseForm(); err != nil {
		return nil, err
	}
	// Preserve repeated values within each source. Body values replace query
	// values as a whole; do not combine values from the two sources.
	for _, source := range []url.Values{c.Request.URL.Query(), c.Request.PostForm} {
		for key, values := range source {
			if len(values) > 1 {
				allParams[key] = append([]string(nil), values...)
			} else if len(values) == 1 {
				allParams[key] = values[0]
			}
		}
	}

	if c.ContentType() == "application/json" {
		body, err := io.ReadAll(c.Request.Body)
		if err != nil {
			return nil, err
		}
		var requestData map[string]interface{}
		// Empty bodies add no parameters; non-empty bodies must be one JSON document.
		if len(bytes.TrimSpace(body)) > 0 {
			if err := validateIncomingJSONDepth(body); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(body, &requestData); err != nil {
				return nil, err
			}
		}
		bodyMode, hasBodyMode = requestData["nyan_mode"]
		for key, value := range requestData {
			allParams[key] = value
		}
	}

	setExecutionModeValues(allParams, c.Request.URL.Query()["nyan_mode"])
	setExecutionModeValues(allParams, c.Request.PostForm["nyan_mode"])
	if hasBodyMode {
		allParams["nyan_mode"] = bodyMode
	}
	if allParams["api"] == nil {
		if strings.TrimSpace(defaultAPI) != "" {
			allParams["api"] = defaultAPI
		} else if c.Request.URL.Path != "/" {
			allParams["api"] = c.Request.URL.Path
		} else {
			allParams["api"] = "html"
		}
	}

	if err := validateExternalRequestParams(allParams); err != nil {
		return nil, err
	}
	return allParams, nil
}

func validateExternalRequestParams(params map[string]interface{}) error {
	for _, key := range []string{"mcp_principal", "mcp_tool"} {
		if _, exists := params[key]; exists {
			return fmt.Errorf("request contains reserved parameter %s", key)
		}
	}
	return nil
}

func runParamCheckWithSnapshot(c *gin.Context, snapshot *APIConfigSnapshot, config EndpointConfig, exeDir string, htmlPath string, allParams map[string]interface{}) (bool, bool) {
	allowed, response := evaluateParamCheckWithSnapshot(c, snapshot, config, exeDir, htmlPath, allParams)
	if response != nil {
		writeParamCheckResponse(c, *response)
		return allowed, true
	}
	return allowed, false
}

// Return the check result separately so each transport can format its response.
func evaluateParamCheckWithSnapshot(c *gin.Context, snapshot *APIConfigSnapshot, config EndpointConfig, exeDir string, htmlPath string, allParams map[string]interface{}) (bool, *ParamCheckResponse) {
	paramCheckPath := strings.TrimSpace(config.ParamCheck)
	if check := executionModeCheck(allParams, paramCheckPath); check != nil {
		return false, check
	}
	mode, _ := parseExecutionMode(allParams)
	checkOnly := mode == "checkOnly"
	if paramCheckPath == "" {
		return true, nil
	}

	if c != nil && c.Writer != nil && !c.Writer.Written() {
		c.Writer.Header().Set("Cache-Control", "no-store")
		c.Writer.Header().Set("Pragma", "no-cache")
	}

	resultValue, err := runJavaScriptValueWithContext(snapshot, c, resolvePath(exeDir, paramCheckPath), htmlPath, allParams)
	if err != nil {
		response := newParamCheckError(http.StatusInternalServerError, err.Error())
		return false, &response
	}

	checkResponse, err := parseCheckResponse(resultValue, "paramCheck")
	if err != nil {
		response := newParamCheckError(http.StatusInternalServerError, err.Error())
		return false, &response
	}

	allowed := checkResponse.Success
	if checkOnly || !allowed {
		return allowed, &checkResponse
	}

	return true, nil
}

// Validate the effective control value before any checker or API body runs.
func parseExecutionMode(params map[string]interface{}) (string, error) {
	raw, exists := params["nyan_mode"]
	if !exists {
		return "", nil
	}
	mode, ok := raw.(string)
	if !ok || (mode != "" && mode != "checkOnly") {
		return "", fmt.Errorf("Invalid nyan_mode: expected an empty string or checkOnly")
	}
	return mode, nil
}

func executionModeCheck(params map[string]interface{}, checkPath string) *ParamCheckResponse {
	mode, err := parseExecutionMode(params)
	if err != nil {
		response := newParamCheckError(http.StatusBadRequest, err.Error())
		return &response
	}
	if mode == "checkOnly" && strings.TrimSpace(checkPath) == "" {
		response := newParamCheckError(http.StatusNotFound, "No check script for this API")
		return &response
	}
	return nil
}

// Preserve duplicates so validation can reject ambiguous mode values.
func setExecutionModeValues(params map[string]interface{}, values []string) {
	if len(values) == 1 {
		params["nyan_mode"] = values[0]
	} else if len(values) > 1 {
		params["nyan_mode"] = values
	}
}

func normalizedMCPInputSchema(schema map[string]interface{}) map[string]interface{} {
	normalized := mcpInputSchemaWithExecutionMode(schema)
	if _, hasRef := schema["$ref"]; !hasRef {
		return normalized
	}
	compiled, err := compileMCPJSONSchema(normalized)
	if err != nil {
		return normalized // Leave invalid schemas for the caller's compiler to reject.
	}
	// Specialize only references that validate the arguments object itself.
	// Keep the original definitions intact: a nested property can share them.
	definitions, _ := schema["$defs"].(map[string]interface{})
	definitions = cloneParams(definitions)
	references := make(map[string]string)
	var extendReference func(map[string]interface{}, *jsonschema.Schema)
	extendReference = func(current map[string]interface{}, compiled *jsonschema.Schema) {
		if compiled.Ref == nil {
			return
		}
		// Use the compiler's canonical location, including for local anchors.
		ref := compiled.Ref.Location
		if replacement, exists := references[ref]; exists {
			current["$ref"] = replacement
			return
		}
		location, err := url.Parse(ref)
		if err != nil || !strings.HasPrefix(location.Fragment, "/") {
			return
		}
		var target interface{} = schema
		for _, part := range strings.Split(location.Fragment[1:], "/") {
			part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
			switch value := target.(type) {
			case map[string]interface{}:
				target = value[part]
			case []interface{}:
				index, err := strconv.Atoi(part)
				if err != nil || index < 0 || index >= len(value) {
					return
				}
				target = value[index]
			default:
				return
			}
			// Moving an embedded resource would change the base of its references.
			// Keep such resources untouched, as well as nested property schemas.
			if object, ok := target.(map[string]interface{}); ok {
				if _, hasID := object["$id"].(string); hasID {
					return
				}
				// Draft-04 uses id for resource and anchor identity. Use the
				// compiler's resolved dialect, not a keyword-name heuristic.
				if compiled.Ref.DraftVersion == 4 {
					if _, hasID := object["id"].(string); hasID {
						return
					}
				}
			}
		}
		source, ok := target.(map[string]interface{})
		if !ok {
			return // Boolean schemas and invalid references remain unchanged.
		}
		name := "nyan_input"
		for index := 1; ; index++ {
			if _, exists := definitions[name]; !exists {
				break
			}
			name = fmt.Sprintf("nyan_input_%d", index)
		}
		replacement := "#/$defs/" + name
		references[ref] = replacement
		extended := mcpInputSchemaWithExecutionMode(source)
		// Keep anchor identities on the original definition, including the
		// dynamic anchor used by recursive children retained below.
		delete(extended, "$anchor")
		delete(extended, "$dynamicAnchor")
		definitions[name] = extended
		extendReference(extended, compiled.Ref)
		if reflect.DeepEqual(source, extended) {
			// tools/list and tools/call normalize stored schemas again.
			// Reuse an already extended reference rather than growing $defs.
			delete(definitions, name)
			references[ref], _ = current["$ref"].(string)
			return
		}
		// Reuse subschemas at their original locations so copying this object
		// does not duplicate anchors or embedded resources, or rebase their refs.
		retainMCPInputSubschemaReferences(extended, location)
		current["$ref"] = replacement
	}
	extendReference(normalized, compiled)
	if len(definitions) != 0 {
		normalized["$defs"] = definitions
	}
	return normalized
}

func retainMCPInputSubschemaReferences(schema map[string]interface{}, location *url.URL) {
	reference := func(parts ...string) interface{} {
		target := *location
		for _, part := range parts {
			target.Fragment += "/" + strings.ReplaceAll(strings.ReplaceAll(part, "~", "~0"), "/", "~1")
		}
		// Published schemas must also resolve in clients with a different base URI.
		return map[string]interface{}{"$ref": (&url.URL{Fragment: target.Fragment}).String()}
	}
	delete(schema, "$defs")
	delete(schema, "definitions")
	for _, keyword := range []string{"properties", "patternProperties", "dependentSchemas", "dependencies"} {
		if original, ok := schema[keyword].(map[string]interface{}); ok {
			children := cloneParams(original)
			for name, child := range children {
				if keyword == "properties" && name == "nyan_mode" {
					continue
				}
				if _, isSchema := child.(map[string]interface{}); isSchema {
					children[name] = reference(keyword, name)
				}
			}
			schema[keyword] = children
		}
	}
	for _, keyword := range []string{"allOf", "anyOf", "oneOf", "prefixItems", "items", "additionalItems", "contains", "unevaluatedItems", "additionalProperties", "unevaluatedProperties", "propertyNames", "not", "if", "then", "else", "contentSchema"} {
		switch value := schema[keyword].(type) {
		case map[string]interface{}:
			schema[keyword] = reference(keyword)
		case []interface{}:
			children := append([]interface{}(nil), value...)
			for index, child := range children {
				if _, isSchema := child.(map[string]interface{}); isSchema {
					children[index] = reference(keyword, strconv.Itoa(index))
				}
			}
			schema[keyword] = children
		}
	}
}

func mcpInputSchemaWithExecutionMode(schema map[string]interface{}) map[string]interface{} {
	normalized := make(map[string]interface{}, len(schema)+1)
	for key, value := range schema {
		normalized[key] = value
	}
	if len(schema) == 0 {
		normalized["type"] = "object"
		normalized["additionalProperties"] = true
	}
	if _, exists := normalized["properties"]; !exists {
		normalized["properties"] = map[string]interface{}{}
	}
	if source, ok := normalized["properties"].(map[string]interface{}); ok {
		properties := make(map[string]interface{}, len(source)+1)
		for key, value := range source {
			properties[key] = value
		}
		properties["nyan_mode"] = map[string]interface{}{"type": "string", "enum": []interface{}{"", "checkOnly"}, "description": "Run only paramCheck with checkOnly; do not execute the API body, outCheck, or Push. Omit or use an empty string for normal execution."}
		normalized["properties"] = properties
	}
	return normalized
}

func runOutCheckWithSnapshot(c *gin.Context, snapshot *APIConfigSnapshot, config EndpointConfig, exeDir string, htmlPath string, allParams map[string]interface{}, response *APIResponse) bool {
	checkResponse := evaluateOutCheckWithSnapshot(c, snapshot, config, exeDir, htmlPath, allParams, response)
	if checkResponse != nil {
		writeParamCheckResponse(c, *checkResponse)
		return true
	}
	return false
}

func evaluateOutCheckWithSnapshot(c *gin.Context, snapshot *APIConfigSnapshot, config EndpointConfig, exeDir string, htmlPath string, allParams map[string]interface{}, response *APIResponse) *ParamCheckResponse {
	outCheckPath := strings.TrimSpace(config.OutCheck)
	if outCheckPath == "" {
		return nil
	}

	checkParams := outputCheckParams(allParams, *response)

	resultValue, err := runJavaScriptValueWithContext(snapshot, c, resolvePath(exeDir, outCheckPath), htmlPath, checkParams)
	if err != nil {
		response := newParamCheckError(http.StatusInternalServerError, err.Error())
		return &response
	}

	checkResponse, err := parseCheckResponse(resultValue, "outCheck")
	if err != nil {
		response := newParamCheckError(http.StatusInternalServerError, err.Error())
		return &response
	}

	if checkResponse.Success {
		return nil
	}

	return &checkResponse
}

func outputCheckParams(allParams map[string]interface{}, response APIResponse) map[string]interface{} {
	checkParams := cloneParams(allParams)
	checkParams["nyan_output"] = map[string]interface{}{
		"status":          response.Status,
		"contentType":     response.ContentType,
		"headers":         response.Headers,
		"body":            string(response.Body),
		"bodyBase64":      base64.StdEncoding.EncodeToString(response.Body),
		"bodyLength":      len(response.Body),
		"bodyLengthBytes": len(response.Body),
	}
	checkParams["nyan_output_status"] = response.Status
	checkParams["nyan_output_content_type"] = response.ContentType
	checkParams["nyan_output_body"] = string(response.Body)
	checkParams["nyan_output_body_base64"] = base64.StdEncoding.EncodeToString(response.Body)

	return checkParams
}

func cloneParams(params map[string]interface{}) map[string]interface{} {
	cloned := make(map[string]interface{}, len(params))
	for key, value := range params {
		cloned[key] = value
	}
	return cloned
}

// parseCheckStatusCode validates without truncating fractional numbers. JSON
// strings retain their raw status token so decoding matches NyanQL's int field.
func parseCheckStatusCode(raw interface{}) (int, bool) {
	encoded, err := json.Marshal(raw)
	if err != nil {
		return 0, false
	}
	var status *int
	if err := json.Unmarshal(encoded, &status); err != nil || status == nil {
		return 0, false
	}
	return *status, true
}

func parseCheckResponse(value goja.Value, checkName string) (ParamCheckResponse, error) {
	if value == nil || goja.IsUndefined(value) || goja.IsNull(value) {
		return ParamCheckResponse{}, fmt.Errorf("%s must return an object", checkName)
	}

	exported := value.Export()
	respMap, ok := exported.(map[string]interface{})
	if !ok {
		if text, ok := exported.(string); ok {
			if err := json.Unmarshal([]byte(text), &respMap); err != nil {
				return ParamCheckResponse{}, fmt.Errorf("%s string response must be JSON: %w", checkName, err)
			}
		} else {
			return ParamCheckResponse{}, fmt.Errorf("%s must return an object", checkName)
		}
	}

	if text, ok := exported.(string); ok && respMap != nil {
		var fields struct {
			Status json.RawMessage `json:"status"`
		}
		if err := json.Unmarshal([]byte(text), &fields); err != nil {
			return ParamCheckResponse{}, fmt.Errorf("%s string response must be JSON: %w", checkName, err)
		}
		respMap["status"] = fields.Status
	}

	success, ok := respMap["success"].(bool)
	if !ok {
		return ParamCheckResponse{}, fmt.Errorf("%s response success must be boolean", checkName)
	}

	status, ok := parseCheckStatusCode(respMap["status"])
	if !ok {
		return ParamCheckResponse{}, fmt.Errorf("%s response status must be an integer between 200 and 599", checkName)
	}
	if status < 200 || status > 599 {
		return ParamCheckResponse{}, fmt.Errorf("%s response status is out of range: %d", checkName, status)
	}

	return ParamCheckResponse{
		Success: success,
		Status:  status,
		Result:  respMap["result"],
	}, nil
}

func newParamCheckError(status int, message string) ParamCheckResponse {
	return ParamCheckResponse{
		Success: false,
		Status:  status,
		Result: map[string]interface{}{
			"message": message,
		},
	}
}

func writeParamCheckResponse(c *gin.Context, resp ParamCheckResponse) {
	status := resp.Status
	if status < 100 || status > 599 {
		status = http.StatusInternalServerError
		resp.Status = status
	}
	c.JSON(status, resp)
}

func responseFromJSValue(value goja.Value) (APIResponse, bool, error) {
	var exported interface{}
	if value != nil && !goja.IsUndefined(value) && !goja.IsNull(value) {
		exported = value.Export()
	}
	return responseFromExportedJSValue(value, exported)
}

func hasHTTPResponseFields(exported interface{}) bool {
	object, ok := exported.(map[string]interface{})
	if !ok {
		return false
	}
	for _, field := range []string{"status", "contentType", "headers", "body"} {
		if _, exists := object[field]; exists {
			return true
		}
	}
	return false
}

func responseFromExportedJSValue(value goja.Value, exported interface{}) (APIResponse, bool, error) {
	response := APIResponse{
		Status:      http.StatusOK,
		ContentType: "text/html; charset=utf-8",
		Headers:     map[string]string{},
		Body:        []byte{},
	}

	if value == nil || goja.IsUndefined(value) || goja.IsNull(value) {
		return response, false, nil
	}

	respMap, ok := exported.(map[string]interface{})
	if !ok {
		response.Body = []byte(value.String())
		return response, false, nil
	}

	if rawStatus, ok := respMap["status"]; ok {
		if parsed, ok := parseStatusCode(rawStatus); ok {
			response.Status = parsed
		}
	}

	if rawContentType, ok := respMap["contentType"]; ok {
		if s, ok := rawContentType.(string); ok {
			response.ContentType = s
		} else {
			response.ContentType = fmt.Sprint(rawContentType)
		}
	}

	if rawHeaders, ok := respMap["headers"]; ok {
		if headerMap, ok := rawHeaders.(map[string]interface{}); ok {
			for key, value := range headerMap {
				response.Headers[key] = fmt.Sprint(value)
			}
		}
	}

	bodyBytes, err := jsBodyToBytes(respMap["body"])
	if err != nil {
		return response, true, err
	}
	response.Body = bodyBytes
	return response, true, nil
}

func writeAPIResponse(c *gin.Context, response APIResponse) {
	for key, value := range response.Headers {
		c.Writer.Header().Set(key, value)
	}

	if strings.TrimSpace(response.ContentType) == "" {
		response.ContentType = "text/html; charset=utf-8"
	}

	if response.Status < 100 || response.Status > 599 {
		response.Status = http.StatusInternalServerError
	}

	c.Data(response.Status, response.ContentType, response.Body)
}

func parseStatusCode(raw interface{}) (int, bool) {
	switch v := raw.(type) {
	case int:
		return v, true
	case int32:
		return int(v), true
	case int64:
		return int(v), true
	case float32:
		return int(v), true
	case float64:
		return int(v), true
	case json.Number:
		parsed, err := v.Int64()
		if err != nil {
			return 0, false
		}
		return int(parsed), true
	default:
		return 0, false
	}
}

func jsBodyToBytes(body interface{}) ([]byte, error) {
	if body == nil {
		return []byte{}, nil
	}

	switch v := body.(type) {
	case string:
		return []byte(v), nil
	case []byte:
		return v, nil
	case []interface{}:
		return json.Marshal(v)
	case map[string]interface{}:
		if encoding, ok := v["encoding"].(string); ok && strings.EqualFold(encoding, "base64") {
			data, _ := v["data"].(string)
			if strings.TrimSpace(data) == "" {
				return []byte{}, nil
			}
			decoded, err := base64.StdEncoding.DecodeString(data)
			if err != nil {
				return nil, fmt.Errorf("invalid base64 body: %w", err)
			}
			return decoded, nil
		}
		return json.Marshal(v)
	default:
		return []byte(fmt.Sprint(v)), nil
	}
}

const (
	apiTypeWSClient = "ws_client"
	apiTypePublic   = "public"
	apiTypeSchedule = "schedule"
	apiTypeMCP      = "mcp"
)

func isRequestAPI(config EndpointConfig) bool {
	switch strings.TrimSpace(config.Type) {
	case apiTypeWSClient, apiTypePublic, apiTypeSchedule, apiTypeMCP:
		return false
	default:
		return true
	}
}

// dispatchDynamicEndpoint resolves the request against one immutable API snapshot.
func dispatchDynamicEndpoint(c *gin.Context) bool {
	requestPath := strings.TrimPrefix(c.Request.URL.Path, "/")
	snapshot := currentAPISnapshot()
	if snapshot == nil {
		return false
	}
	config := snapshot.Config
	if endpoint, ok := config[requestPath]; ok && isRequestAPI(endpoint) {
		if websocket.IsWebSocketUpgrade(c.Request) {
			handleWebSocketWithSnapshot(c, snapshot, requestPath, endpoint)
		} else {
			handleAPIRequestWithSnapshot(c, snapshot, endpoint)
		}
		return true
	}

	endpointName := ""
	var endpoint EndpointConfig
	for name, candidate := range config {
		if strings.TrimSpace(candidate.Type) != apiTypePublic {
			continue
		}
		cleanName := strings.Trim(strings.TrimSpace(name), "/")
		if requestPath == cleanName || strings.HasPrefix(requestPath, cleanName+"/") {
			if len(cleanName) > len(endpointName) {
				endpointName, endpoint = cleanName, candidate
			}
		}
	}
	if endpointName == "" {
		return false
	}
	servePublicEndpointWithSnapshot(c, snapshot, endpointName, endpoint)
	return true
}

func servePublicEndpointWithSnapshot(c *gin.Context, snapshot *APIConfigSnapshot, endpoint string, config EndpointConfig) {
	publicPath := strings.TrimSpace(config.Path)
	if publicPath == "" {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "public path is missing"})
		return
	}
	requestPath := strings.TrimPrefix(c.Request.URL.Path, "/")
	requestedPath := strings.TrimPrefix(strings.TrimPrefix(requestPath, endpoint), "/")
	allParams, err := collectRequestParams(c, endpoint)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": jsonInputErrorMessage(err, "Invalid JSON data")})
		return
	}
	allParams["nyan_public_endpoint"] = endpoint
	allParams["nyan_public_path"] = requestedPath
	if allowed, handled := runParamCheckWithSnapshot(c, snapshot, config, filepath.Dir(publicPath), "", allParams); handled || !allowed {
		return
	}
	if requestedPath == "" || !filepath.IsLocal(requestedPath) {
		c.Status(http.StatusNotFound)
		return
	}
	filePath := filepath.Join(publicPath, requestedPath)
	info, err := os.Stat(filePath)
	if err != nil || info.IsDir() {
		if err != nil && !os.IsNotExist(err) {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to read public file"})
		} else {
			c.Status(http.StatusNotFound)
		}
		return
	}
	if strings.TrimSpace(config.OutCheck) != "" {
		content, err := os.ReadFile(filePath)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to read public file"})
			return
		}
		response := APIResponse{Status: http.StatusOK, ContentType: http.DetectContentType(content), Headers: map[string]string{}, Body: content}
		if runOutCheckWithSnapshot(c, snapshot, config, filepath.Dir(publicPath), "", allParams, &response) {
			return
		}
		if response.Status != http.StatusOK {
			body := response.Body
			if c.Request.Method == http.MethodHead {
				body = nil
			}
			c.Data(response.Status, response.ContentType, body)
			return
		}
	}
	c.File(filePath)
}

type wsClientConfig struct {
	name        string
	scriptPath  string
	connectURL  string
	description string
}

type scheduleJobConfig struct {
	name        string
	scriptPath  string
	trigger     TriggerConfig
	description string
	schedule    cronSchedule
}

type cronSchedule struct {
	minutes     cronField
	hours       cronField
	days        cronField
	months      cronField
	weekdays    cronField
	dayStar     bool
	weekdayStar bool
}

type cronField map[int]bool

func parseCronSchedule(expr string) (cronSchedule, error) {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return cronSchedule{}, fmt.Errorf("cron expression must have 5 fields")
	}

	minutes, _, err := parseCronField(fields[0], 0, 59, false)
	if err != nil {
		return cronSchedule{}, fmt.Errorf("minute field: %w", err)
	}
	hours, _, err := parseCronField(fields[1], 0, 23, false)
	if err != nil {
		return cronSchedule{}, fmt.Errorf("hour field: %w", err)
	}
	days, dayStar, err := parseCronField(fields[2], 1, 31, false)
	if err != nil {
		return cronSchedule{}, fmt.Errorf("day field: %w", err)
	}
	months, _, err := parseCronField(fields[3], 1, 12, false)
	if err != nil {
		return cronSchedule{}, fmt.Errorf("month field: %w", err)
	}
	weekdays, weekdayStar, err := parseCronField(fields[4], 0, 7, true)
	if err != nil {
		return cronSchedule{}, fmt.Errorf("weekday field: %w", err)
	}

	return cronSchedule{
		minutes:     minutes,
		hours:       hours,
		days:        days,
		months:      months,
		weekdays:    weekdays,
		dayStar:     dayStar,
		weekdayStar: weekdayStar,
	}, nil
}

func parseCronField(field string, minValue, maxValue int, normalizeSunday bool) (cronField, bool, error) {
	values := make(cronField)
	isStar := field == "*"
	for _, part := range strings.Split(field, ",") {
		if part == "" {
			return nil, false, fmt.Errorf("empty list item")
		}

		step := 1
		base := part
		if strings.Contains(part, "/") {
			stepParts := strings.Split(part, "/")
			if len(stepParts) != 2 || stepParts[0] == "" || stepParts[1] == "" {
				return nil, false, fmt.Errorf("invalid step %q", part)
			}
			base = stepParts[0]
			parsedStep, err := strconv.Atoi(stepParts[1])
			if err != nil || parsedStep <= 0 {
				return nil, false, fmt.Errorf("invalid step %q", part)
			}
			step = parsedStep
		}

		start, end, err := cronRange(base, minValue, maxValue)
		if err != nil {
			return nil, false, err
		}
		for value := start; value <= end; value += step {
			normalized := value
			if normalizeSunday && normalized == 7 {
				normalized = 0
			}
			values[normalized] = true
		}
	}

	return values, isStar, nil
}

func cronRange(base string, minValue, maxValue int) (int, int, error) {
	if base == "*" {
		return minValue, maxValue, nil
	}
	if strings.Contains(base, "-") {
		rangeParts := strings.Split(base, "-")
		if len(rangeParts) != 2 || rangeParts[0] == "" || rangeParts[1] == "" {
			return 0, 0, fmt.Errorf("invalid range %q", base)
		}
		start, err := strconv.Atoi(rangeParts[0])
		if err != nil {
			return 0, 0, fmt.Errorf("invalid range start %q", base)
		}
		end, err := strconv.Atoi(rangeParts[1])
		if err != nil {
			return 0, 0, fmt.Errorf("invalid range end %q", base)
		}
		if start > end {
			return 0, 0, fmt.Errorf("range start is greater than end %q", base)
		}
		if start < minValue || end > maxValue {
			return 0, 0, fmt.Errorf("range %q is out of bounds %d-%d", base, minValue, maxValue)
		}
		return start, end, nil
	}

	value, err := strconv.Atoi(base)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid value %q", base)
	}
	if value < minValue || value > maxValue {
		return 0, 0, fmt.Errorf("value %q is out of bounds %d-%d", base, minValue, maxValue)
	}
	return value, value, nil
}

func (s cronSchedule) next(after time.Time) time.Time {
	next := after.Truncate(time.Minute).Add(time.Minute)
	limit := next.AddDate(5, 0, 0)
	for next.Before(limit) {
		if s.matches(next) {
			return next
		}
		next = next.Add(time.Minute)
	}
	return time.Time{}
}

func (s cronSchedule) matches(t time.Time) bool {
	weekday := int(t.Weekday())
	dayMatches := s.days[t.Day()]
	weekdayMatches := s.weekdays[weekday]
	switch {
	case !s.dayStar && !s.weekdayStar:
		if !dayMatches && !weekdayMatches {
			return false
		}
	case !dayMatches || !weekdayMatches:
		return false
	}

	return s.minutes[t.Minute()] &&
		s.hours[t.Hour()] &&
		s.months[int(t.Month())]
}

// connectURL が env:XXXX 形式なら環境変数 XXXX で解決する。空や未設定はエラー。
func resolveConnectURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("connectURL is empty")
	}
	if strings.HasPrefix(raw, "env:") {
		key := strings.TrimPrefix(raw, "env:")
		if key == "" {
			return "", fmt.Errorf("connectURL env: prefix is empty")
		}
		val := os.Getenv(key)
		if val == "" {
			return "", fmt.Errorf("environment variable %s is empty", key)
		}
		return val, nil
	}
	return raw, nil
}

func websocketMessageTypeLabel(t int) string {
	switch t {
	case websocket.TextMessage:
		return "text"
	case websocket.BinaryMessage:
		return "binary"
	case websocket.CloseMessage:
		return "close"
	case websocket.PingMessage:
		return "ping"
	case websocket.PongMessage:
		return "pong"
	default:
		return fmt.Sprintf("unknown(%d)", t)
	}
}

func CORSMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if isMCPOrOAuthHTTPRequest(c.Request) {
			c.Next()
			return
		}
		c.Writer.Header().Set("Access-Control-Allow-Origin", "*")
		c.Writer.Header().Set("Access-Control-Allow-Headers", "Origin, Content-Type, Content-Length, Accept-Encoding, X-CSRF-Token, Authorization")
		c.Writer.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS, GET, PUT, DELETE")

		if c.Request.Method == "OPTIONS" {
			closeUnreadRequestBody(c.Writer, c.Request)
			c.AbortWithStatus(204)
			return
		}

		c.Next()
	}
}

func isMCPOrOAuthHTTPRequest(request *http.Request) bool {
	snapshot := currentAPISnapshot()
	if snapshot == nil || request == nil || request.URL == nil {
		return false
	}
	name := strings.Trim(request.URL.Path, "/")
	if request.URL.Path == "/" {
		name = request.URL.Query().Get("api")
	}
	for mcpName, mcp := range snapshot.Config {
		if mcp.Type != apiTypeMCP || mcp.Transport != "streamable_http" {
			continue
		}
		if name == mcpName {
			return true
		}
		if _, ok := mcpOAuthRoleForAPI(mcp, name); ok {
			return true
		}
	}
	return false
}

func getAPI(url, username, password string) (string, error) {
	// HTTPクライアントの生成
	client := &http.Client{}

	// リクエストの生成
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return "", fmt.Errorf("error creating request: %v", err)
	}

	// BASIC認証ヘッダーの設定
	if username != "" {
		req.SetBasicAuth(username, password)
	}

	// リクエストの送信
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("error sending request: %v", err)
	}
	defer resp.Body.Close()

	// レスポンスの読み取り
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("error reading response: %v", err)
	}
	return string(body), nil
}

// POSTリクエストを行うGo関数
func jsonAPI(url string, jsonData []byte, username, password string, headers map[string]string) (string, error) {
	req, err := http.NewRequest("POST", url, bytes.NewBuffer(jsonData))
	if err != nil {
		return "", err
	}

	// BASIC認証のセットアップ（usernameが空でなければ）
	if username != "" {
		basicAuth := username + ":" + password
		basicAuthEncoded := base64.StdEncoding.EncodeToString([]byte(basicAuth))
		req.Header.Set("Authorization", "Basic "+basicAuthEncoded)
	}

	req.Header.Set("Content-Type", "application/json")

	// 追加のヘッダーが指定されていれば設定（複数指定可能）
	if headers != nil {
		for key, value := range headers {
			req.Header.Set(key, value)
		}
	}

	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	return string(body), nil
}

var serviceLogLevel slog.LevelVar // INFO unless configured otherwise.
var serviceLogger = slog.New(slog.NewJSONHandler(serviceLogWriter{}, &slog.HandlerOptions{Level: &serviceLogLevel}))

// Keep the standard logger's synchronized writer so file rotation and output
// capture use the same destination. The JSON handler escapes untrusted strings.
type serviceLogWriter struct{}

func (serviceLogWriter) Write(data []byte) (int, error) {
	err := log.Output(3, strings.TrimSuffix(string(data), "\n"))
	return len(data), err
}

func serviceLog(level slog.Level, event string, fields ...interface{}) {
	serviceLogger.Log(context.Background(), level, event, fields...)
}

func logServiceError(level slog.Level, event string, err error, fields ...interface{}) {
	if err != nil {
		cause := err
		for next := errors.Unwrap(cause); next != nil; next = errors.Unwrap(cause) {
			cause = next
		}
		fields = append(fields, "error_type", fmt.Sprintf("%T", cause))
		var state interface{ SQLState() string }
		if errors.As(err, &state) {
			fields = append(fields, "sqlstate", state.SQLState())
		}
		var closeError *websocket.CloseError
		if errors.As(err, &closeError) {
			fields = append(fields, "close_code", closeError.Code)
		}
		// Driver errors and JavaScript exceptions can contain request values.
		// Full diagnostic text is an explicit debug-only choice, even on errors.
		if serviceLogLevel.Level() <= slog.LevelDebug {
			fields = append(fields, "error_detail", boundedLogText(err.Error()))
		}
	}
	serviceLog(level, event, fields...)
}

func fatalServiceError(event string, err error, fields ...interface{}) {
	logServiceError(slog.LevelError, event, err, fields...)
	os.Exit(1)
}

// Bootstrap failures happen before log.Level can be read. Keep actionable
// diagnostics on stderr without logging configuration values or command args.
func fatalStartupError(event string, err error, file string) {
	fields := []interface{}{}
	reason := err.Error()
	var pathError *os.PathError
	var syntaxError *json.SyntaxError
	var typeError *json.UnmarshalTypeError
	switch {
	case errors.As(err, &pathError):
		if file == "" {
			file = pathError.Path
		}
		reason = pathError.Err.Error()
		fields = append(fields, "operation", pathError.Op)
	case errors.As(err, &syntaxError):
		reason = "invalid JSON"
		fields = append(fields, "offset", syntaxError.Offset)
	case errors.As(err, &typeError):
		reason = "invalid configuration type"
		fields = append(fields, "field", typeError.Field, "expected_type", typeError.Type.String(), "offset", typeError.Offset)
	case event == "startup_options_failed":
		reason = "invalid startup options; use --api PATH --config PATH [--mcp-server NAME]"
	}
	if file != "" {
		fields = append(fields, "file", file)
	}
	fields = append(fields, "reason", boundedLogText(reason))
	fatalServiceError(event, err, fields...)
}

func logWebSocketDisconnect(event, name string, err error) {
	level := slog.LevelWarn
	var closeError *websocket.CloseError
	if errors.Is(err, net.ErrClosed) || (errors.As(err, &closeError) && (closeError.Code == websocket.CloseNormalClosure || closeError.Code == websocket.CloseGoingAway)) {
		level = slog.LevelDebug
	}
	logServiceError(level, event, err, "endpoint", name)
}

func boundedLogText(value string) string {
	const maxLogTextBytes = 4096
	if len(value) > maxLogTextBytes {
		return value[:maxLogTextBytes] + "...[truncated]"
	}
	return value
}

func logURLOrigin(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "ws" && parsed.Scheme != "wss") {
		return "[invalid URL]"
	}
	// Userinfo, paths, queries and fragments can all contain credentials.
	return parsed.Scheme + "://" + parsed.Host
}

func setupLogger(configBaseDir string) error {
	level := slog.LevelInfo
	switch strings.ToLower(strings.TrimSpace(globalConfig.Log.Level)) {
	case "", "info":
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		return errors.New("log.Level must be debug, info, warn, or error")
	}
	logFilePath := resolvePathFromBase(configBaseDir, globalConfig.Log.Filename)
	if globalConfig.Log.EnableLogging {
		log.SetOutput(&lumberjack.Logger{
			Filename:   logFilePath,
			MaxSize:    globalConfig.Log.MaxSize,
			MaxBackups: globalConfig.Log.MaxBackups,
			MaxAge:     globalConfig.Log.MaxAge,
			Compress:   globalConfig.Log.Compress,
		})
	} else {
		log.SetOutput(os.Stderr)
	}
	log.SetFlags(0)
	log.SetPrefix("")
	serviceLogLevel.Set(level)
	return nil
}

// net/http diagnostics must also honor the output, level and error privacy policy.
type httpErrorLogWriter struct{}

func (httpErrorLogWriter) Write(data []byte) (int, error) {
	logServiceError(slog.LevelError, "http_server_error", errors.New(strings.TrimSpace(string(data))))
	return len(data), nil
}

func httpServerErrorLogger() *log.Logger {
	return log.New(httpErrorLogWriter{}, "", 0)
}

func serviceRecovery() gin.HandlerFunc {
	// A nil writer prevents Gin from dumping request headers and source code.
	// Gin still handles broken connections without writing to the dead socket.
	return gin.CustomRecoveryWithWriter(nil, func(c *gin.Context, recovered interface{}) {
		if err, ok := recovered.(error); ok {
			logServiceError(slog.LevelError, "http_panic", err, "route", c.FullPath())
		} else {
			fields := []interface{}{"route", c.FullPath(), "error_type", fmt.Sprintf("%T", recovered)}
			if serviceLogLevel.Level() <= slog.LevelDebug {
				fields = append(fields, "error_detail", boundedLogText(fmt.Sprint(recovered)))
			}
			serviceLog(slog.LevelError, "http_panic", fields...)
		}
		c.AbortWithStatus(http.StatusInternalServerError)
	})
}

// setupGojaRuntime は goja のランタイムをセットアップします。
func setupGojaRuntime() *goja.Runtime {
	return setupGojaRuntimeWithSnapshot(currentAPISnapshot())
}

func setupGojaRuntimeWithSnapshot(snapshot *APIConfigSnapshot) *goja.Runtime {
	return setupGojaRuntimeWithContext(snapshot, nil)
}

// Push scripts may read the source request, but must not change its HTTP response.
// Nested nyanCallMe calls receive the same context and retain this restriction.
func readOnlyScriptRequestContext(requestContext *gin.Context) *gin.Context {
	if requestContext == nil {
		return nil
	}
	if requestContext.Request == nil {
		return nyanMCPGinWithContext(nil, nyanMCPGinParent(requestContext))
	}
	readOnly := requestContext.Copy()
	readOnly.Request = requestContext.Request.Clone(requestContext.Request.Context())
	readOnly.Writer = nil
	return readOnly
}

func setupGojaRuntimeWithContext(snapshot *APIConfigSnapshot, requestContext *gin.Context) *goja.Runtime {
	vm := goja.New()
	registerNyanMCP(vm, nyanMCPClient, context.Background(), "", "operation")
	writerRoot := ""
	if snapshot != nil {
		writerRoot = snapshot.RootPath
	}
	registerNyanFileWriters(vm, writerRoot)

	// getAPI 関数の登録
	vm.Set("nyanGetAPI", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) == 0 {
			panic(vm.NewTypeError("nyanGetAPI requires a URL"))
		}
		url := call.Argument(0).String()
		var username, password string
		if len(call.Arguments) >= 2 {
			username = call.Argument(1).String()
		}
		if len(call.Arguments) >= 3 {
			password = call.Argument(2).String()
		}

		result, err := getAPI(url, username, password)
		if err != nil {
			logServiceError(slog.LevelError, "http_client_request_failed", err)
			return vm.ToValue("")
		}
		return vm.ToValue(result)
	})

	// jsonAPI 関数の登録
	jsonAPIFunc := func(call goja.FunctionCall) goja.Value {
		url := call.Argument(0).String()
		jsonData := call.Argument(1).String()
		username := call.Argument(2).String()
		password := call.Argument(3).String()

		// 第5引数：ヘッダー情報（オブジェクトまたはJSON文字列）
		var headers map[string]string
		if len(call.Arguments) >= 5 {
			// まずは、GojaのExportを使って直接オブジェクトとして取り出す
			if obj, ok := call.Argument(4).Export().(map[string]interface{}); ok {
				headers = make(map[string]string)
				for key, value := range obj {
					if s, ok := value.(string); ok {
						headers[key] = s
					} else {
						// 文字列以外なら fmt.Sprintで文字列化
						headers[key] = fmt.Sprint(value)
					}
				}
			} else {
				// オブジェクトとして取得できなければ、JSON文字列として処理する
				headerJSON := call.Argument(4).String()
				if err := json.Unmarshal([]byte(headerJSON), &headers); err != nil {
					panic(vm.ToValue("Invalid header JSON: " + err.Error()))
				}
			}
		}

		result, err := jsonAPI(url, []byte(jsonData), username, password, headers)
		if err != nil {
			panic(vm.ToValue(err.Error()))
		}
		return vm.ToValue(result)
	}
	vm.Set("nyanJsonAPI", jsonAPIFunc)
	vm.Set("nyanCallAPI", jsonAPIFunc)

	vm.Set("nyanGetRequestHeaders", func() map[string]string {
		headers := make(map[string]string)
		if requestContext == nil || requestContext.Request == nil {
			return headers
		}
		for name, values := range requestContext.Request.Header {
			headers[name] = strings.Join(values, ",")
		}
		return headers
	})

	// getCookie, setCookie, setItem, getItem も同様に登録する
	vm.Set("nyanGetCookie", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 1 {
			return vm.ToValue("")
		}
		cookieName := call.Argument(0).String()
		if requestContext != nil && requestContext.Request != nil {
			cookieValue, err := requestContext.Cookie(cookieName)
			if err != nil {
				logServiceError(slog.LevelDebug, "cookie_unavailable", err)
				return vm.ToValue("")
			}
			return vm.ToValue(cookieValue)
		}
		return vm.ToValue("")
	})

	vm.Set("nyanSetCookie", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 2 {
			return vm.ToValue(nil)
		}
		cookieName := call.Argument(0).String()
		cookieValue := call.Argument(1).String()
		if requestContext != nil && requestContext.Request != nil && requestContext.Writer != nil {
			requestContext.SetCookie(cookieName, cookieValue, 3600, "/", "", requestContext.Request.TLS != nil, true)
		} else {
			serviceLog(slog.LevelDebug, "http_request_context_unavailable")
		}
		return vm.ToValue(nil)
	})

	vm.Set("nyanSetItem", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 2 {
			return vm.ToValue(nil)
		}
		key := call.Argument(0).String()
		value := call.Argument(1).String()
		storageMu.Lock()
		storage[key] = value
		storageMu.Unlock()
		return vm.ToValue(nil)
	})

	vm.Set("nyanGetItem", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 1 {
			return vm.ToValue(nil)
		}
		key := call.Argument(0).String()
		storageMu.RLock()
		val, ok := storage[key]
		storageMu.RUnlock()
		if ok {
			return vm.ToValue(val)
		}
		return vm.ToValue(nil)
	})

	vm.Set("nyanRemoveItem", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 1 {
			return vm.ToValue(nil)
		}
		key := call.Argument(0).String()
		storageMu.Lock()
		delete(storage, key)
		storageMu.Unlock()
		return vm.ToValue(nil)
	})

	// Keep file operations anchored to the root API definition captured by this VM.
	fileBaseDir := ""
	if snapshot != nil && filepath.IsAbs(snapshot.RootPath) {
		fileBaseDir = filepath.Dir(snapshot.RootPath)
	}
	vm.Set("nyanGetFile", nyanGetFile(vm, fileBaseDir))
	vm.Set("nyanSaveFile", nyanSaveFile(vm, fileBaseDir))
	vm.Set("nyanDeleteFile", nyanDeleteFile(vm, fileBaseDir))
	vm.Set("nyanReadFileB64", nyanReadFileB64(vm, fileBaseDir))
	vm.Set("nyanRandomBase64URL", func(call goja.FunctionCall) goja.Value {
		count := 32
		if len(call.Arguments) > 0 {
			count = int(call.Arguments[0].ToInteger())
		}
		if count < 1 || count > 1024 {
			panic(vm.NewTypeError("random byte count is outside the allowed range"))
		}
		buffer := make([]byte, count)
		if _, err := io.ReadFull(cryptorand.Reader, buffer); err != nil {
			panic(vm.ToValue(err.Error()))
		}
		return vm.ToValue(base64.RawURLEncoding.EncodeToString(buffer))
	})
	vm.Set("nyanSHA256Base64URL", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 1 {
			panic(vm.NewTypeError("nyanSHA256Base64URL requires a string"))
		}
		digest := sha256.Sum256([]byte(call.Arguments[0].String()))
		return vm.ToValue(base64.RawURLEncoding.EncodeToString(digest[:]))
	})
	vm.Set("nyanBase64Decode", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 1 {
			panic(vm.NewTypeError("nyanBase64Decode requires a string"))
		}
		decoded, err := base64.StdEncoding.DecodeString(call.Arguments[0].String())
		if err != nil {
			panic(vm.ToValue(err.Error()))
		}
		return vm.ToValue(string(decoded))
	})
	vm.Set("nyanCallMe", func(call goja.FunctionCall) goja.Value {
		apiName := ""
		params := map[string]interface{}{}

		if len(call.Arguments) >= 1 {
			raw := call.Argument(0).Export()
			if raw != nil {
				if asMap, ok := raw.(map[string]interface{}); ok {
					params = asMap
				} else if obj, ok := call.Argument(0).(*goja.Object); ok {
					if exported, ok := obj.Export().(map[string]interface{}); ok {
						params = exported
					}
				}
			}
		}

		if apiValue, ok := params["api"]; ok {
			if asText, ok := apiValue.(string); ok && strings.TrimSpace(asText) != "" {
				apiName = asText
			}
		}
		if strings.TrimSpace(apiName) == "" {
			panic(vm.ToValue("nyanCallMe: api is required"))
		}

		result, err := callNyanAPIFromVMWithContext(snapshot, requestContext, apiName, params)
		if err != nil {
			panic(vm.ToValue(err.Error()))
		}
		if result == nil {
			return goja.Null()
		}
		return vm.ToValue(result)
	})

	vm.Set("console", map[string]interface{}{
		"log": func(call goja.FunctionCall) goja.Value {
			if serviceLogLevel.Level() > slog.LevelDebug {
				return goja.Undefined()
			}
			var args []string
			jsonStringifyVal := vm.Get("JSON").ToObject(vm).Get("stringify")
			jsonStringify, ok := goja.AssertFunction(jsonStringifyVal)
			if !ok {
				serviceLog(slog.LevelWarn, "script_console_stringify_unavailable")
				return goja.Undefined()
			}
			for _, arg := range call.Arguments {
				exported := arg.Export()
				switch exported.(type) {
				case map[string]interface{}, []interface{}:
					s, err := jsonStringify(goja.Undefined(), arg)
					if err == nil {
						args = append(args, s.String())
					} else {
						args = append(args, arg.String())
					}
				default:
					args = append(args, arg.String())
				}
			}
			serviceLog(slog.LevelDebug, "script_console", "message", boundedLogText(strings.Join(args, " ")))
			return goja.Undefined()
		},
	})

	vm.Set("nyanHostExec", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 1 {
			panic(vm.NewTypeError("nyanHostExec: command required"))
		}
		cmdLine := call.Argument(0).String()
		outJSON, err := execGoja(cmdLine)
		if err != nil {
			panic(vm.ToValue(err.Error()))
		}
		var result map[string]interface{}
		if err := json.Unmarshal([]byte(outJSON), &result); err != nil {
			panic(vm.ToValue(err.Error()))
		}
		return vm.ToValue(result)
	})

	return vm
}

// execGoja は OS コマンドを実行して結果を JSON 文字列で返す例
func execGoja(commandLine string) (string, error) {
	var cmdStr string
	var args []string

	if runtime.GOOS == "windows" {
		cmdStr = "cmd"
		args = []string{"/c", commandLine}
	} else {
		cmdStr = "sh"
		args = []string{"-c", commandLine}
	}
	// Nonzero exits have an ExecResult; shell startup failures do not.
	result, err := runCommand(cmdStr, args...)
	if err != nil && result == nil {
		return "", fmt.Errorf("failed to start command shell: %w", err)
	}
	data, err := json.Marshal(result)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// runCommand は OS コマンドを実行し、ExecResult を返す
func runCommand(command string, args ...string) (*ExecResult, error) {
	cmd := exec.Command(command, args...)

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}

	if err := cmd.Start(); err != nil {
		return nil, err
	}

	var stdoutBuf, stderrBuf bytes.Buffer
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		io.Copy(&stdoutBuf, stdoutPipe)
	}()
	go func() {
		defer wg.Done()
		io.Copy(&stderrBuf, stderrPipe)
	}()
	wg.Wait()

	execErr := cmd.Wait()

	// CP932 -> UTF-8 変換（Windows なら）
	stdoutStr := stdoutBuf.String()
	stderrStr := stderrBuf.String()
	if runtime.GOOS == "windows" {
		if converted, err := cp932ToUTF8(stdoutBuf.Bytes()); err == nil {
			stdoutStr = converted
		}
		if converted, err := cp932ToUTF8(stderrBuf.Bytes()); err == nil {
			stderrStr = converted
		}
	}

	result := &ExecResult{
		Success:  true,
		ExitCode: 0,
		Stdout:   stdoutStr,
		Stderr:   stderrStr,
	}
	if execErr != nil {
		if exitErr, ok := execErr.(*exec.ExitError); ok {
			if status, ok := exitErr.Sys().(syscall.WaitStatus); ok {
				result.ExitCode = status.ExitStatus()
			}
		}
		result.Success = false
		return result, execErr
	}
	return result, nil
}

// cp932ToUTF8 は、CP932（Shift-JIS）でエンコードされたデータをUTF-8に変換します。
func cp932ToUTF8(data []byte) (string, error) {
	reader := transform.NewReader(bytes.NewReader(data), japanese.ShiftJIS.NewDecoder())
	decoded, err := io.ReadAll(reader)
	if err != nil {
		return "", err
	}
	return string(decoded), nil
}

// handleNyan は /nyan へのリクエストを処理します。
func handleNyan(c *gin.Context) {
	apis := make(map[string]ApiData)
	for apiName, cfg := range currentAPIConfig() {
		if !isRequestAPI(cfg) {
			continue
		}
		apis[apiName] = ApiData{
			Description: cfg.Description,
			Push:        cfg.Push,
		}
	}

	response := NyanResponse{
		Name:    globalConfig.Name,
		Profile: globalConfig.Profile,
		Version: globalConfig.Version,
		Apis:    apis,
	}

	c.JSON(http.StatusOK, response)
}

// handleNyanDetail publishes documentation schemas for one normal API.
func handleNyanDetail(c *gin.Context) {
	apiName := strings.TrimPrefix(c.Param("apiName"), "/")
	if apiName == "" {
		handleNyan(c)
		return
	}
	config, exists := currentAPIConfig()[apiName]
	if !exists || !isRequestAPI(config) {
		c.JSON(http.StatusNotFound, gin.H{"error": fmt.Sprintf("API not found: %s", apiName)})
		return
	}
	schema, err := resolveAPISchema(config)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("Failed to resolve API schemas: %s", apiName), "detail": err.Error()})
		return
	}
	result := gin.H{
		"api": apiName, "type": "api", "description": config.Description,
		"inputSchema": schema.Input, "outputSchema": schema.Output,
		"schemaSource": gin.H{"input": schema.InputSource, "output": schema.OutputSource},
	}
	if schema.InputSource == schemaSourceScriptLegacy {
		if params, found, readErr := readStaticLegacyAcceptedParams(config.Script); readErr == nil && found {
			result["nyanAcceptedParams"] = params
		}
	}
	c.JSON(http.StatusOK, result)
}

func resolveJavaScriptFilePath(vm *goja.Runtime, baseDir, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	if baseDir == "" {
		panic(vm.NewTypeError("root API configuration path is unavailable for relative file paths"))
	}
	return filepath.Join(baseDir, path)
}

func nyanGetFile(vm *goja.Runtime, baseDir string) func(call goja.FunctionCall) goja.Value {
	return func(call goja.FunctionCall) goja.Value {
		// 引数のチェック
		if len(call.Arguments) < 1 {
			panic(vm.NewTypeError("nyanGetFileには1つの引数（ファイルパス）が必要です"))
		}
		fullPath := resolveJavaScriptFilePath(vm, baseDir, call.Arguments[0].String())

		// ディレクトリ指定なら null
		if fi, err := os.Stat(fullPath); err == nil && fi.IsDir() {
			return goja.Null()
		}

		// 読み込み。存在しないなら null、その他はエラーを投げる
		content, err := os.ReadFile(fullPath)
		if err != nil {
			if os.IsNotExist(err) {
				return goja.Null()
			}
			// 権限など他のエラーはJS例外に（従来の動作）
			panic(vm.ToValue(err.Error()))
		}

		// 読み込んだ内容を文字列で返す（バイナリは Base64 を使う nyanReadFileB64 を推奨）
		return vm.ToValue(string(content))
	}
}

func nyanSaveFile(vm *goja.Runtime, baseDir string) func(call goja.FunctionCall) goja.Value {
	return func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 2 {
			panic(vm.NewTypeError("nyanSaveFileにはファイルパスと内容が必要です"))
		}
		path := resolveJavaScriptFilePath(vm, baseDir, call.Arguments[0].String())
		if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
			panic(vm.ToValue(err.Error()))
		}
		temporary, err := os.CreateTemp(filepath.Dir(path), ".nyan-save-*")
		if err != nil {
			panic(vm.ToValue(err.Error()))
		}
		temporaryPath := temporary.Name()
		cleanup := func() { _ = temporary.Close(); _ = os.Remove(temporaryPath) }
		if err := temporary.Chmod(0600); err != nil {
			cleanup()
			panic(vm.ToValue(err.Error()))
		}
		if _, err := temporary.Write([]byte(call.Arguments[1].String())); err != nil {
			cleanup()
			panic(vm.ToValue(err.Error()))
		}
		if err := temporary.Sync(); err != nil {
			cleanup()
			panic(vm.ToValue(err.Error()))
		}
		if err := temporary.Close(); err != nil {
			_ = os.Remove(temporaryPath)
			panic(vm.ToValue(err.Error()))
		}
		if err := os.Rename(temporaryPath, path); err != nil {
			_ = os.Remove(temporaryPath)
			panic(vm.ToValue(err.Error()))
		}
		return vm.ToValue(true)
	}
}

func nyanDeleteFile(vm *goja.Runtime, baseDir string) func(call goja.FunctionCall) goja.Value {
	return func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 1 {
			panic(vm.NewTypeError("nyanDeleteFile requires a file path"))
		}
		path := resolveJavaScriptFilePath(vm, baseDir, call.Arguments[0].String())
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			panic(vm.ToValue(err.Error()))
		}
		return vm.ToValue(true)
	}
}

func nyanReadFileB64(vm *goja.Runtime, baseDir string) func(call goja.FunctionCall) goja.Value {
	return func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 1 {
			panic(vm.NewTypeError("nyanReadFileB64には1つの引数（ファイルパス）が必要です"))
		}
		path := resolveJavaScriptFilePath(vm, baseDir, call.Arguments[0].String())
		content, err := os.ReadFile(path)
		if err != nil {
			panic(vm.ToValue(err.Error()))
		}

		return vm.ToValue(base64.StdEncoding.EncodeToString(content))
	}
}

// Only ordinary APIs are callable through the public JSON-RPC endpoint.
// OAuth APIs must run through their dedicated handlers with server-owned context.
func isJSONRPCCallableAPI(config APIConfig, name string) bool {
	endpoint, exists := config[name]
	if !exists {
		return false
	}
	switch strings.TrimSpace(endpoint.Type) {
	case "", "api":
	default:
		return false
	}
	for _, candidate := range config {
		if strings.TrimSpace(candidate.Type) != apiTypeMCP {
			continue
		}
		if _, isOAuthRole := mcpOAuthRoleForAPI(candidate, name); isOAuthRole {
			return false
		}
	}
	return true
}

func handleJSONRPC(c *gin.Context) {
	serviceLog(slog.LevelDebug, "jsonrpc_request_received")

	body, err := readBoundedRequestBody(c.Writer, c.Request, globalConfig.ReceiveLimits.httpBodyBytes())
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "request body is too large"})
		} else {
			respondJSONRPCError(c, nil, -32700, "Parse error", nil)
		}
		return
	}
	if err := validateIncomingJSONDepth(body); err != nil {
		respondJSONRPCError(c, nil, -32600, err.Error(), nil)
		return
	}
	c.Request.Body = io.NopCloser(bytes.NewReader(body))

	// 1) リクエストボディを読み込み、JSONRPCRequest にパース
	var rpcReq JSONRPCRequest
	if err := c.ShouldBindJSON(&rpcReq); err != nil {
		respondJSONRPCError(c, nil, -32700, "Parse error", err.Error())
		return
	}
	if rpcReq.JSONRPC != "2.0" {
		respondJSONRPCError(c, rpcReq.ID, -32600, "Invalid Request: 'jsonrpc' must be '2.0'", nil)
		return
	}
	if rpcReq.Method == "" {
		respondJSONRPCError(c, rpcReq.ID, -32601, "Method not found", nil)
		return
	}

	// 2) リクエストパラメータを収集
	allParams := make(map[string]interface{})
	for k, v := range rpcReq.Params {
		allParams[k] = v
	}
	// 既存の実装で "api" を利用している場合、未設定なら method をセット
	if _, ok := allParams["api"]; !ok {
		allParams["api"] = rpcReq.Method
	}

	// 3) api.json から、リクエストされたAPI設定を取得
	snapshot := currentAPISnapshot()
	if snapshot == nil {
		respondJSONRPCError(c, rpcReq.ID, -32603, "API configuration is not loaded", nil)
		return
	}
	if !isJSONRPCCallableAPI(snapshot.Config, rpcReq.Method) {
		respondJSONRPCError(c, rpcReq.ID, -32601, "Method not found", nil)
		return
	}
	config := snapshot.Config[rpcReq.Method]

	// 4) JSON-RPC では HTML 出力は想定しないため、script が必須とする
	if config.Script == "" {
		respondJSONRPCError(c, rpcReq.ID, -32603, "No script defined for JSON-RPC API", nil)
		return
	}

	// 5) 必要なら URL や POST のパラメータもマージ（handleAPIRequest と同様）
	if err := c.Request.ParseForm(); err != nil {
		respondJSONRPCError(c, rpcReq.ID, -32602, "Invalid params", nil)
		return
	}
	for k, v := range c.Request.PostForm {
		allParams[k] = v[0]
	}
	for k, v := range c.Request.URL.Query() {
		allParams[k] = v[0]
	}
	if err := validateExternalRequestParams(allParams); err != nil {
		respondJSONRPCError(c, rpcReq.ID, -32602, "Invalid params", err.Error())
		return
	}

	// 6) 実行ファイルのディレクトリを解決し、スクリプトのパスを決定
	exePath, err := os.Executable()
	if err != nil {
		respondJSONRPCError(c, rpcReq.ID, -32603, "Failed to get executable path", err.Error())
		return
	}
	exeDir := filepath.Dir(exePath)
	scriptPath := resolvePath(exeDir, config.Script)
	htmlPath := ""
	if config.HTML != "" {
		htmlPath = resolvePath(exeDir, config.HTML)
	}

	mode, modeErr := parseExecutionMode(allParams)
	if modeErr != nil || (mode == "checkOnly" && strings.TrimSpace(config.ParamCheck) == "") {
		message := "No check script for this API"
		if modeErr != nil {
			message = modeErr.Error()
		}
		c.JSON(http.StatusBadRequest, JSONRPCResponse{JSONRPC: "2.0", ID: rpcReq.ID, Error: &JSONRPCError{Code: -32602, Message: message}})
		return
	}
	if _, checkResponse := evaluateParamCheckWithSnapshot(c, snapshot, config, exeDir, htmlPath, allParams); checkResponse != nil {
		writeJSONRPCCheckResponse(c, rpcReq.ID, "paramCheck", *checkResponse)
		return
	}

	// 7) メインのスクリプト実行（runJavaScript は既存関数）
	resultValue, err := runJavaScriptValueWithContext(snapshot, c, scriptPath, htmlPath, allParams)
	if err != nil {
		respondJSONRPCError(c, rpcReq.ID, -32603, "Script execution error", err.Error())
		return
	}
	result, response, allowsPush, err := jsonRPCResultFromJSValue(resultValue)
	if err != nil {
		respondJSONRPCError(c, rpcReq.ID, -32603, "Invalid script response", err.Error())
		return
	}
	if checkResponse := evaluateOutCheckWithSnapshot(c, snapshot, config, exeDir, htmlPath, allParams, &response); checkResponse != nil {
		writeJSONRPCCheckResponse(c, rpcReq.ID, "outCheck", *checkResponse)
		return
	}

	// 8) Push 処理（必要な場合）
	if allowsPush && responseAllowsPush(response) {
		performPushWithContext(snapshot, c, config, allParams)
	}

	// 10) JSON-RPC 成功レスポンスを構築して返却
	rpcResp := JSONRPCResponse{
		JSONRPC: "2.0",
		Result:  result,
		ID:      rpcReq.ID,
	}
	// Successful checks preserve the normal JSON-RPC transport status.
	c.JSON(http.StatusOK, rpcResp)
}

func jsonRPCResultFromJSValue(value goja.Value) (result json.RawMessage, response APIResponse, allowsPush bool, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			if exception, ok := recovered.(*goja.Exception); ok {
				result, err = nil, exception
			} else {
				panic(recovered)
			}
		}
	}()

	// Reuse one export for the result, outCheck metadata, and Push decision.
	var exported interface{}
	if value != nil && !goja.IsUndefined(value) && !goja.IsNull(value) {
		exported = value.Export()
	}
	// Pre-encode before Push, including a non-nil "null" result for empty values.
	result, err = json.Marshal(exported)
	if err != nil {
		return nil, response, false, err
	}
	if len(result) > 0 && result[0] == '[' {
		// Preserve arrays for outCheck and Push. JavaScript string coercion
		// loses their structure and can invoke an element's toString method.
		response = APIResponse{
			Status:      http.StatusOK,
			ContentType: "application/json",
			Headers:     map[string]string{},
			Body:        result,
		}
	} else {
		response, _, err = responseFromExportedJSValue(value, exported)
	}
	allowsPush = err == nil && exportedResultAllowsPush(exported) && responseAllowsPush(response)
	return result, response, allowsPush, err
}

// JSON-RPC requires a response body. Keep the check result's own status intact.
func jsonRPCResponseStatus(status int) int {
	switch status {
	case http.StatusNoContent, http.StatusResetContent, http.StatusNotModified:
		return http.StatusOK
	default:
		return status
	}
}

func writeJSONRPCCheckResponse(c *gin.Context, id interface{}, checkName string, response ParamCheckResponse) {
	if response.Success {
		// A successful checkOnly request returns the check result without running the API.
		c.JSON(jsonRPCResponseStatus(response.Status), JSONRPCResponse{JSONRPC: "2.0", Result: response, ID: id})
		return
	}
	respondJSONRPCError(c, id, -32000, checkName+" rejected", response)
}

func respondJSONRPCError(c *gin.Context, id interface{}, code int, message string, data interface{}) {
	rpcErr := &JSONRPCError{
		Code:    code,
		Message: message,
		Data:    data,
	}
	c.JSON(http.StatusOK, JSONRPCResponse{
		JSONRPC: "2.0",
		Error:   rpcErr,
		ID:      id,
	})
}

func performPushWithSnapshot(snapshot *APIConfigSnapshot, config EndpointConfig, allParams map[string]interface{}) {
	performPushWithContext(snapshot, nil, config, allParams)
}

func performPushWithContext(snapshot *APIConfigSnapshot, requestContext *gin.Context, config EndpointConfig, allParams map[string]interface{}) {
	defer func() {
		if recovered := recover(); recovered != nil {
			logServiceError(slog.LevelError, "push_execution_panicked", fmt.Errorf("Push execution panic: %v", recovered))
		}
	}()

	if config.Push == "" {
		return
	}
	if snapshot == nil {
		return
	}
	pushConfig, ok := snapshot.Config[config.Push]
	if !ok {
		serviceLog(slog.LevelWarn, "push_target_not_found", "channel", config.Push)
		return
	}
	// Keep the caller intact while every Push stage sees the target API.
	params := cloneParams(allParams)
	params["api"] = config.Push
	requestContext = readOnlyScriptRequestContext(requestContext)
	exePath, err := os.Executable()
	if err != nil {
		logServiceError(slog.LevelError, "push_executable_path_failed", err)
		return
	}
	exeDir := filepath.Dir(exePath)
	scriptPath := resolvePath(exeDir, pushConfig.Script)
	htmlPath := resolvePathFromBase(exeDir, pushConfig.HTML)
	checkEnabled := strings.TrimSpace(pushConfig.Type) != apiTypeSchedule && strings.TrimSpace(pushConfig.Type) != apiTypeWSClient
	if checkEnabled {
		if _, check := evaluateParamCheckWithSnapshot(requestContext, snapshot, pushConfig, exeDir, htmlPath, params); check != nil {
			serviceLog(slog.LevelDebug, "push_check_stopped", "channel", config.Push, "check", "paramCheck", "status", check.Status)
			return
		}
	}
	var pushResult string
	if pushConfig.Script == "" {
		content, err := os.ReadFile(htmlPath)
		if err != nil {
			logServiceError(slog.LevelError, "push_html_load_failed", err, "channel", config.Push)
			return
		}
		pushResult = string(content)
	} else {
		result, err := runJavaScriptValueWithContext(snapshot, requestContext, scriptPath, htmlPath, params)
		if err != nil {
			logServiceError(slog.LevelError, "push_script_failed", err, "channel", config.Push)
			return
		}
		pushResult = result.String()
	}
	if checkEnabled {
		response := APIResponse{Status: http.StatusOK, ContentType: "text/html; charset=utf-8", Headers: map[string]string{}, Body: []byte(pushResult)}
		if check := evaluateOutCheckWithSnapshot(requestContext, snapshot, pushConfig, exeDir, htmlPath, params, &response); check != nil {
			serviceLog(slog.LevelDebug, "push_check_stopped", "channel", config.Push, "check", "outCheck", "status", check.Status)
			return
		}
	}
	if pushResult != "" {
		wsConnections.RLock()
		pushConns := append([]*serverWebSocket(nil), wsConnections.conns[config.Push]...)
		wsConnections.RUnlock()
		for _, conn := range pushConns {
			if err := conn.WriteMessage(websocket.TextMessage, []byte(pushResult)); err != nil {
				logServiceError(slog.LevelWarn, "push_send_failed", err, "channel", config.Push)
				closeServerWebSocket(config.Push, conn)
			} else {
				serviceLog(slog.LevelDebug, "push_sent", "channel", config.Push, "bytes", len(pushResult))
			}
		}
	}
}

func parseStaticJavaScriptValue(filename, source string) (interface{}, error) {
	program, err := parser.ParseFile(nil, filename, "("+source+");", 0)
	if err != nil {
		return nil, fmt.Errorf("parse static JavaScript value: %w", err)
	}
	if len(program.Body) != 1 {
		return nil, fmt.Errorf("parse static JavaScript value: expected one expression")
	}
	statement, ok := program.Body[0].(*ast.ExpressionStatement)
	if !ok {
		return nil, fmt.Errorf("parse static JavaScript value: expected an expression, got %T", program.Body[0])
	}
	return convertStaticJavaScriptValue(statement.Expression, "$")
}

func convertStaticJavaScriptValue(expression ast.Expression, path string) (interface{}, error) {
	switch value := expression.(type) {
	case *ast.ObjectLiteral:
		result := make(map[string]interface{}, len(value.Value))
		for _, rawProperty := range value.Value {
			property, ok := rawProperty.(*ast.PropertyKeyed)
			if !ok {
				return nil, fmt.Errorf("static JavaScript value at %s: unsupported property %T", path, rawProperty)
			}
			if property.Computed || property.Kind != ast.PropertyKindValue {
				return nil, fmt.Errorf("static JavaScript value at %s: dynamic properties are not supported", path)
			}
			keyLiteral, ok := property.Key.(*ast.StringLiteral)
			if !ok {
				return nil, fmt.Errorf("static JavaScript value at %s: property names must be strings", path)
			}
			key := keyLiteral.Value.String()
			if _, exists := result[key]; exists {
				return nil, fmt.Errorf("static JavaScript value at %s: duplicate property %q", path, key)
			}
			converted, err := convertStaticJavaScriptValue(property.Value, path+"."+key)
			if err != nil {
				return nil, err
			}
			result[key] = converted
		}
		return result, nil
	case *ast.ArrayLiteral:
		result := make([]interface{}, len(value.Value))
		for index, item := range value.Value {
			if item == nil {
				return nil, fmt.Errorf("static JavaScript value at %s[%d]: array holes are not supported", path, index)
			}
			converted, err := convertStaticJavaScriptValue(item, fmt.Sprintf("%s[%d]", path, index))
			if err != nil {
				return nil, err
			}
			result[index] = converted
		}
		return result, nil
	case *ast.StringLiteral:
		return value.Value.String(), nil
	case *ast.NumberLiteral:
		return staticJavaScriptNumber(value.Value, path)
	case *ast.BooleanLiteral:
		return value.Value, nil
	case *ast.NullLiteral:
		return nil, nil
	case *ast.UnaryExpression:
		if value.Postfix || (value.Operator != token.MINUS && value.Operator != token.PLUS) {
			return nil, fmt.Errorf("static JavaScript value at %s: unary operator is not supported", path)
		}
		numberLiteral, ok := value.Operand.(*ast.NumberLiteral)
		if !ok {
			return nil, fmt.Errorf("static JavaScript value at %s: unary requires a numeric literal", path)
		}
		number, err := staticJavaScriptNumber(numberLiteral.Value, path)
		if err != nil || value.Operator == token.PLUS {
			return number, err
		}
		switch number := number.(type) {
		case int64:
			return -number, nil
		case float64:
			return -number, nil
		}
	}
	return nil, fmt.Errorf("static JavaScript value at %s: expressions of type %T are not supported", path, expression)
}

func staticJavaScriptNumber(value interface{}, path string) (interface{}, error) {
	switch number := value.(type) {
	case int64:
		return number, nil
	case float64:
		if math.IsInf(number, 0) || math.IsNaN(number) {
			return nil, fmt.Errorf("static JavaScript value at %s: non-finite number", path)
		}
		return number, nil
	default:
		return nil, fmt.Errorf("static JavaScript value at %s: numeric value %T is not JSON-compatible", path, value)
	}
}

func extractStaticJavaScriptConstant(filename string, source []byte, constantName string) (interface{}, bool, error) {
	program, err := parser.ParseFile(nil, filename, source, 0)
	if err != nil {
		return nil, false, fmt.Errorf("parse JavaScript file %s: %w", filename, err)
	}
	var initializer ast.Expression
	for _, statement := range program.Body {
		switch declaration := statement.(type) {
		case *ast.LexicalDeclaration:
			for _, binding := range declaration.List {
				identifier, ok := binding.Target.(*ast.Identifier)
				if !ok || identifier.Name.String() != constantName {
					continue
				}
				if declaration.Token != token.CONST {
					return nil, false, fmt.Errorf("JavaScript file %s: %s must be declared with const", filename, constantName)
				}
				if initializer != nil {
					return nil, false, fmt.Errorf("JavaScript file %s: duplicate declaration of %s", filename, constantName)
				}
				if binding.Initializer == nil {
					return nil, false, fmt.Errorf("JavaScript file %s: %s has no initializer", filename, constantName)
				}
				initializer = binding.Initializer
			}
		case *ast.VariableStatement:
			for _, binding := range declaration.List {
				if identifier, ok := binding.Target.(*ast.Identifier); ok && identifier.Name.String() == constantName {
					return nil, false, fmt.Errorf("JavaScript file %s: %s must be declared with const", filename, constantName)
				}
			}
		}
	}
	if initializer == nil {
		return nil, false, nil
	}
	converted, err := convertStaticJavaScriptValue(initializer, constantName)
	if err != nil {
		return nil, false, fmt.Errorf("JavaScript file %s: %w", filename, err)
	}
	return converted, true, nil
}

func readStaticJavaScriptObjectConstant(filePath, constantName string) (map[string]interface{}, bool, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, false, err
	}
	value, found, err := extractStaticJavaScriptConstant(filePath, data, constantName)
	if err != nil || !found {
		return nil, found, err
	}
	object, ok := value.(map[string]interface{})
	if !ok {
		return nil, false, fmt.Errorf("JavaScript file %s: %s must be a static object literal", filePath, constantName)
	}
	return object, true, nil
}

func readOptionalStaticJavaScriptObjectConstant(filePath, constantName string) (map[string]interface{}, bool, error) {
	if _, err := os.Stat(filePath); err != nil {
		return nil, false, nil
	}
	return readStaticJavaScriptObjectConstant(filePath, constantName)
}

func readStaticLegacyAcceptedParams(filePath string) (map[string]interface{}, bool, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, false, err
	}
	value, found, err := extractStaticJavaScriptConstant(filePath, data, "nyanAcceptedParams")
	if err != nil || !found {
		return nil, found, err
	}
	params, ok := value.(map[string]interface{})
	if !ok {
		return nil, false, fmt.Errorf("nyanAcceptedParams must be a static object literal")
	}
	return params, true, nil
}

func resolveAPISchema(config EndpointConfig) (APISchema, error) {
	resolved := APISchema{Input: map[string]interface{}{}, Output: map[string]interface{}{}, InputSource: schemaSourceUnknown, OutputSource: schemaSourceUnknown}
	if config.ParamCheck != "" {
		input, found, err := readOptionalStaticJavaScriptObjectConstant(config.ParamCheck, "nyanInputSchema")
		if err != nil {
			return APISchema{}, fmt.Errorf("input schema from paramCheck: %w", err)
		}
		if found {
			resolved.Input, resolved.InputSource = input, schemaSourceParamCheck
		}
	}
	if config.OutCheck != "" {
		output, found, err := readOptionalStaticJavaScriptObjectConstant(config.OutCheck, "nyanOutputSchema")
		if err != nil {
			return APISchema{}, fmt.Errorf("output schema from outCheck: %w", err)
		}
		if found {
			resolved.Output, resolved.OutputSource = output, schemaSourceOutCheck
		}
	}
	if config.Script != "" && resolved.InputSource == schemaSourceUnknown {
		params, found, err := readStaticLegacyAcceptedParams(config.Script)
		if err == nil && found {
			resolved.Input, resolved.InputSource = legacyInputSchema(params), schemaSourceScriptLegacy
		}
	}
	return resolved, nil
}

func legacyInputSchema(params map[string]interface{}) map[string]interface{} {
	properties := make(map[string]interface{}, len(params))
	for name, value := range params {
		properties[name] = legacyValueSchema(value)
	}
	return map[string]interface{}{"type": "object", "properties": properties, "additionalProperties": true}
}

func legacyValueSchema(value interface{}) map[string]interface{} {
	schema := map[string]interface{}{}
	switch value := value.(type) {
	case string:
		schema["type"] = "string"
	case bool:
		schema["type"] = "boolean"
	case int64, int, int32:
		schema["type"] = "integer"
	case float64:
		if math.Trunc(value) == value {
			schema["type"] = "integer"
		} else {
			schema["type"] = "number"
		}
	case map[string]interface{}:
		properties := map[string]interface{}{}
		for name, item := range value {
			properties[name] = legacyValueSchema(item)
		}
		schema["type"], schema["properties"], schema["additionalProperties"] = "object", properties, true
	case []interface{}:
		schema["type"] = "array"
		if len(value) > 0 {
			schema["items"] = legacyValueSchema(value[0])
		} else {
			schema["items"] = map[string]interface{}{}
		}
	default:
		return schema
	}
	schema["examples"] = []interface{}{value}
	return schema
}

const defaultAPIHotReloadCheckInterval = time.Second

type APIHotReloadConfig struct {
	Enabled  bool   `json:"Enabled"`
	Interval string `json:"Interval"`
}

func applyConfigDefaults(target *Config) {
	target.APIHotReload.Enabled = true
	target.APIHotReload.Interval = defaultAPIHotReloadCheckInterval.String()
}

func parseAPIHotReloadInterval(value string) (time.Duration, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return defaultAPIHotReloadCheckInterval, nil
	}
	interval, err := time.ParseDuration(value)
	if err != nil {
		return 0, err
	}
	if interval <= 0 {
		return 0, fmt.Errorf("must be greater than zero")
	}
	return interval, nil
}

func decodeAPIConfig(data []byte, apiBaseDir string) (APIConfig, error) {
	if err := validateNoDuplicateJSONKeys(data); err != nil {
		return nil, fmt.Errorf("decode api JSON: %w", err)
	}
	var config APIConfig
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("decode api JSON: %w", err)
	}
	if config == nil {
		return nil, fmt.Errorf("decode api JSON: top-level value must be an object")
	}
	adjustAPIConfigPaths(config, apiBaseDir)
	if err := validateMCPConfiguration(config); err != nil {
		return nil, err
	}
	return config, nil
}

func currentAPISnapshot() *APIConfigSnapshot {
	apiConfigMu.RLock()
	snapshot := apiSnapshot
	apiConfigMu.RUnlock()
	return snapshot
}

func currentAPIConfig() APIConfig {
	apiConfigMu.RLock()
	config := apiConfig
	apiConfigMu.RUnlock()
	return config
}

func setAPIConfig(config APIConfig) {
	if config == nil {
		publishAPISnapshot(nil)
		return
	}
	schedules, _ := buildScheduleJobConfigs(config)
	wsClients, _ := buildWSClientConfigs(config)
	publishAPISnapshot(&APIConfigSnapshot{Config: config, Sources: map[string]string{}, FileStates: map[string]APIFileState{}, Schedules: schedules, WSClients: wsClients})
}

func publishAPISnapshot(snapshot *APIConfigSnapshot) {
	apiConfigMu.Lock()
	apiSnapshot = snapshot
	if snapshot == nil {
		apiConfig = nil
	} else {
		apiConfig = snapshot.Config
	}
	reconcileMCPConcurrencyLimiters(apiConfig)
	apiConfigMu.Unlock()
}

type apiIncludeDefinition struct {
	Type string `json:"type"`
	Path string `json:"path"`
}

type apiGraphLoader struct {
	definitions APIConfig
	sources     map[string]string
	states      map[string]APIFileState
}

func readAPIConfigGraph(rootPath, apiBaseDir string) (*apiConfigLoadResult, error) {
	rootPath = resolvePathFromBase(apiBaseDir, rootPath)
	rootPath, err := filepath.Abs(rootPath)
	if err != nil {
		return nil, err
	}
	loader := &apiGraphLoader{definitions: APIConfig{}, sources: map[string]string{}, states: map[string]APIFileState{}}
	result := &apiConfigLoadResult{Snapshot: &APIConfigSnapshot{RootPath: rootPath, Config: loader.definitions, Sources: loader.sources, FileStates: loader.states}}
	rootData, rootIdentity, err := loader.readFile(rootPath)
	if err != nil {
		return result, err
	}
	if err := loader.loadFile(rootPath, rootIdentity, rootData, "", nil); err != nil {
		return result, err
	}
	if err := validateMCPConfiguration(loader.definitions); err != nil {
		return result, err
	}
	schedules, err := buildScheduleJobConfigs(loader.definitions)
	if err != nil {
		return result, err
	}
	wsClients, err := buildWSClientConfigs(loader.definitions)
	if err != nil {
		return result, err
	}
	if err := verifyAPIFileStates(loader.states); err != nil {
		return result, err
	}
	snapshot := &APIConfigSnapshot{RootPath: rootPath, Config: loader.definitions, Sources: loader.sources, FileStates: loader.states, Schedules: schedules, WSClients: wsClients}
	result.Snapshot = snapshot
	return result, nil
}

func (loader *apiGraphLoader) readFile(path string) ([]byte, string, error) {
	absPath, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return nil, "", err
	}
	identity := absPath
	if canonical, canonicalErr := filepath.EvalSymlinks(absPath); canonicalErr == nil {
		identity = canonical
	}
	data, err := os.ReadFile(absPath)
	if err != nil {
		loader.states[absPath] = APIFileState{Exists: false}
		return nil, identity, fmt.Errorf("read api file %s: %w", absPath, err)
	}
	// Watch the path used to read the file, including symlink replacements.
	// The resolved identity is only used for include-cycle detection.
	loader.states[absPath] = APIFileState{Exists: true, Hash: sha256.Sum256(data)}
	return data, identity, nil
}

func (loader *apiGraphLoader) loadFile(path, identity string, data []byte, prefix string, stack []string) error {
	for _, active := range stack {
		if active == identity {
			return fmt.Errorf("include cycle detected at %s", path)
		}
	}
	if err := validateNoDuplicateJSONKeys(data); err != nil {
		return fmt.Errorf("decode api JSON %s: %w", path, err)
	}
	var definitions map[string]json.RawMessage
	if err := json.Unmarshal(data, &definitions); err != nil {
		return fmt.Errorf("decode api JSON %s: %w", path, err)
	}
	if definitions == nil {
		return fmt.Errorf("decode api JSON %s: top-level value must be an object", path)
	}
	names := make([]string, 0, len(definitions))
	for name := range definitions {
		names = append(names, name)
	}
	sort.Strings(names)
	mounts := map[string]struct{}{}
	for _, name := range names {
		var object map[string]json.RawMessage
		if err := json.Unmarshal(definitions[name], &object); err != nil || object == nil {
			if err == nil {
				err = fmt.Errorf("definition must be an object")
			}
			return fmt.Errorf("decode API definition %q in %s: %w", name, path, err)
		}
		var header struct {
			Type string `json:"type"`
		}
		if err := decodeExactAPIFields(definitions[name], &header); err != nil {
			return fmt.Errorf("decode API definition %q in %s: %w", name, path, err)
		}
		if strings.TrimSpace(header.Type) == apiTypeInclude {
			if err := validateIncludeMountName(name); err != nil {
				return err
			}
			mounts[name] = struct{}{}
		}
	}
	for mount := range mounts {
		for _, name := range names {
			if name != mount && strings.HasPrefix(name, mount+"/") {
				return fmt.Errorf("include mount %q conflicts with API name %q in %s", mount, name, path)
			}
		}
	}
	for _, name := range names {
		raw := definitions[name]
		var header struct {
			Type string `json:"type"`
		}
		_ = decodeExactAPIFields(raw, &header)
		if strings.TrimSpace(header.Type) == apiTypeInclude {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(raw, &fields); err != nil {
				return err
			}
			for field := range fields {
				if field != "type" && field != "path" {
					return fmt.Errorf("include %q: unsupported field %q; only type and path are allowed", name, field)
				}
			}
			var include apiIncludeDefinition
			if err := decodeExactAPIFields(raw, &include); err != nil {
				return fmt.Errorf("include %q: %w", name, err)
			}
			include.Path = os.ExpandEnv(include.Path)
			if strings.TrimSpace(include.Path) == "" {
				return fmt.Errorf("include %q: path is empty", name)
			}
			childPath := resolvePathFromBase(filepath.Dir(path), include.Path)
			childData, childIdentity, err := loader.readFile(childPath)
			if err != nil {
				return fmt.Errorf("include %q in %s: %w", name, path, err)
			}
			if err := loader.loadFile(childPath, childIdentity, childData, joinAPIName(prefix, name), append(stack, identity)); err != nil {
				return err
			}
			continue
		}
		var endpoint EndpointConfig
		if err := json.Unmarshal(raw, &endpoint); err != nil {
			return fmt.Errorf("decode API definition %q in %s: %w", name, path, err)
		}
		endpointConfig := APIConfig{name: endpoint}
		adjustAPIConfigPaths(endpointConfig, filepath.Dir(path))
		fullName := joinAPIName(prefix, name)
		if _, exists := loader.definitions[fullName]; exists {
			return fmt.Errorf("duplicate expanded API name %q", fullName)
		}
		loader.definitions[fullName] = endpointConfig[name]
		loader.sources[fullName] = path
	}
	return nil
}

func validateIncludeMountName(name string) error {
	if name == "" || name == "." || name == ".." || strings.TrimSpace(name) != name || strings.Contains(name, "/") {
		return fmt.Errorf("invalid include mount name %q", name)
	}
	return nil
}

func joinAPIName(prefix, name string) string {
	if prefix == "" {
		return name
	}
	return prefix + "/" + name
}

type jsonValidationFrame struct {
	kind    json.Delim
	keys    map[string]struct{}
	key     string
	index   int
	wantKey bool
}

// Iterate rather than recurse, and retain only individual path components.
// Successful validation never constructs diagnostic paths, so even a raised
// receive depth limit cannot cause quadratic path-string allocation.
func validateNoDuplicateJSONKeys(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	var stack []jsonValidationFrame
	complete := false
	finishValue := func() {
		if len(stack) == 0 {
			complete = true
		} else if parent := &stack[len(stack)-1]; parent.kind == '{' {
			parent.wantKey = true
		} else {
			parent.index++
		}
	}
	for {
		value, err := decoder.Token()
		if err != nil {
			if err == io.EOF && complete {
				return nil
			}
			return err
		}
		if complete {
			return fmt.Errorf("multiple top-level JSON values")
		}
		if len(stack) > 0 {
			frame := &stack[len(stack)-1]
			if frame.kind == '{' && frame.wantKey {
				if value == json.Delim('}') {
					stack[len(stack)-1] = jsonValidationFrame{}
					stack = stack[:len(stack)-1]
					finishValue()
					continue
				}
				key, ok := value.(string)
				if !ok {
					return fmt.Errorf("invalid object key at %s", jsonValidationPath(stack))
				}
				if _, exists := frame.keys[key]; exists {
					return fmt.Errorf("duplicate key %.128q at %s", key, jsonValidationPath(stack))
				}
				if frame.keys == nil {
					frame.keys = make(map[string]struct{})
				}
				frame.keys[key] = struct{}{}
				frame.key, frame.wantKey = key, false
				continue
			}
		}
		if delim, ok := value.(json.Delim); ok {
			switch delim {
			case '{', '[':
				stack = append(stack, jsonValidationFrame{kind: delim, wantKey: delim == '{'})
			case ']':
				stack[len(stack)-1] = jsonValidationFrame{}
				stack = stack[:len(stack)-1]
				finishValue()
			default:
				return fmt.Errorf("unexpected JSON delimiter")
			}
		} else {
			finishValue()
		}
	}
}

// The location is used only for errors and is bounded independently of input.
func jsonValidationPath(stack []jsonValidationFrame) string {
	const maxPathBytes = 1024
	var path strings.Builder
	path.WriteByte('$')
	for _, frame := range stack[:len(stack)-1] {
		part := frame.key
		if frame.kind == '{' {
			path.WriteByte('.')
		} else {
			part = fmt.Sprintf("[%d]", frame.index)
		}
		remaining := maxPathBytes - path.Len()
		if len(part) >= remaining {
			path.WriteString(part[:remaining])
			path.WriteString("...")
			break
		}
		path.WriteString(part)
	}
	return path.String()
}

func observeAPIFileStates(states map[string]APIFileState) map[string]APIFileState {
	observed := make(map[string]APIFileState, len(states))
	for path := range states {
		data, err := os.ReadFile(path)
		if err != nil {
			observed[path] = APIFileState{Exists: false}
		} else {
			observed[path] = APIFileState{Exists: true, Hash: sha256.Sum256(data)}
		}
	}
	return observed
}

func verifyAPIFileStates(expected map[string]APIFileState) error {
	observed := observeAPIFileStates(expected)
	if !reflect.DeepEqual(observed, expected) {
		return fmt.Errorf("api files changed while configuration was being loaded")
	}
	return nil
}

func reloadAPIConfigGraphIfChanged(path, apiBaseDir string, watched map[string]APIFileState) (map[string]APIFileState, bool, error) {
	observed := observeAPIFileStates(watched)
	if reflect.DeepEqual(observed, watched) {
		return watched, false, nil
	}
	loaded, err := readAPIConfigGraph(path, apiBaseDir)
	if err != nil {
		if loaded != nil && loaded.Snapshot != nil {
			for filePath, state := range loaded.Snapshot.FileStates {
				observed[filePath] = state
			}
		}
		return observed, false, err
	}
	current := currentAPISnapshot()
	if current != nil && reflect.DeepEqual(current.Config, loaded.Snapshot.Config) && reflect.DeepEqual(current.Sources, loaded.Snapshot.Sources) {
		return loaded.Snapshot.FileStates, false, nil
	}
	publishAPISnapshot(loaded.Snapshot)
	if backgroundRuntimes != nil {
		backgroundRuntimes.reconcile(loaded.Snapshot.Schedules, loaded.Snapshot.WSClients)
	}
	return loaded.Snapshot.FileStates, true, nil
}

func watchAPIConfigGraph(path, apiBaseDir string, interval time.Duration, initialStates map[string]APIFileState) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	watched := initialStates
	lastError := ""
	for range ticker.C {
		states, reloaded, err := reloadAPIConfigGraphIfChanged(path, apiBaseDir, watched)
		watched = states
		if err != nil {
			if err.Error() != lastError {
				logServiceError(slog.LevelError, "api_hot_reload_failed", err, "file", path, "active_config_retained", true)
			}
			lastError = err.Error()
			continue
		}
		lastError = ""
		if reloaded {
			serviceLog(slog.LevelInfo, "api_hot_reload_succeeded", "api_count", len(currentAPIConfig()))
		}
	}
}

type backgroundRuntimeManager struct {
	mu        sync.Mutex
	schedules map[string]*scheduleRuntime
	wsClients map[string]*wsClientRuntime
}

type scheduleRuntime struct {
	mu        sync.Mutex
	desired   *scheduleJobConfig
	wake      chan struct{}
	done      chan struct{}
	stopped   bool
	mcpCancel context.CancelFunc
}

type wsClientRuntime struct {
	mu         sync.Mutex
	desired    *wsClientConfig
	wake       chan struct{}
	done       chan struct{}
	stopped    bool
	conn       *websocket.Conn
	dialCancel context.CancelFunc
}

func newBackgroundRuntimeManager() *backgroundRuntimeManager {
	return &backgroundRuntimeManager{schedules: make(map[string]*scheduleRuntime), wsClients: make(map[string]*wsClientRuntime)}
}

func (manager *backgroundRuntimeManager) reconcile(schedules map[string]scheduleJobConfig, wsClients map[string]wsClientConfig) {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	for name, runtime := range manager.schedules {
		if _, exists := schedules[name]; !exists {
			if _, changed := runtime.update(nil); changed {
				serviceLog(slog.LevelInfo, "schedule_stopping", "job", name)
			}
		}
	}
	for name, cfg := range schedules {
		if runtime, exists := manager.schedules[name]; exists {
			if accepted, changed := runtime.update(&cfg); accepted {
				if changed {
					serviceLog(slog.LevelInfo, "schedule_updated", "job", name, "cron", cfg.trigger.Value)
				}
				continue
			}
		}
		runtime := newScheduleRuntime(cfg)
		manager.schedules[name] = runtime
		serviceLog(slog.LevelInfo, "schedule_starting", "job", name, "cron", cfg.trigger.Value)
		go manager.runSchedule(name, runtime)
	}
	for name, runtime := range manager.wsClients {
		if _, exists := wsClients[name]; !exists {
			if _, changed, _ := runtime.update(nil); changed {
				serviceLog(slog.LevelInfo, "ws_client_stopping", "client", name)
			}
		}
	}
	for name, cfg := range wsClients {
		if runtime, exists := manager.wsClients[name]; exists {
			if accepted, changed, reconnect := runtime.update(&cfg); accepted {
				if changed {
					serviceLog(slog.LevelInfo, "ws_client_updated", "client", name, "reconnect", reconnect)
				}
				continue
			}
		}
		runtime := newWSClientRuntime(cfg)
		manager.wsClients[name] = runtime
		serviceLog(slog.LevelInfo, "ws_client_starting", "client", name, "origin", logURLOrigin(cfg.connectURL))
		go manager.runWSClient(name, runtime)
	}
}

func (manager *backgroundRuntimeManager) runSchedule(name string, runtime *scheduleRuntime) {
	runtime.run()
	manager.mu.Lock()
	if manager.schedules[name] == runtime {
		delete(manager.schedules, name)
	}
	manager.mu.Unlock()
}

func (manager *backgroundRuntimeManager) runWSClient(name string, runtime *wsClientRuntime) {
	runtime.run()
	manager.mu.Lock()
	if manager.wsClients[name] == runtime {
		delete(manager.wsClients, name)
	}
	manager.mu.Unlock()
}

func buildScheduleJobConfigs(config APIConfig) (map[string]scheduleJobConfig, error) {
	result := make(map[string]scheduleJobConfig)
	for name, endpoint := range config {
		if strings.TrimSpace(endpoint.Type) != apiTypeSchedule {
			continue
		}
		if strings.TrimSpace(endpoint.Script) == "" {
			return nil, fmt.Errorf("schedule %s: script is missing", name)
		}
		trigger := endpoint.Trigger
		trigger.Type, trigger.Value = strings.TrimSpace(trigger.Type), strings.TrimSpace(trigger.Value)
		if trigger.Type != "cron" {
			return nil, fmt.Errorf("schedule %s: unsupported trigger type %q", name, trigger.Type)
		}
		schedule, err := parseCronSchedule(trigger.Value)
		if err != nil {
			return nil, fmt.Errorf("schedule %s: invalid cron trigger %q: %w", name, trigger.Value, err)
		}
		result[name] = scheduleJobConfig{name: name, scriptPath: endpoint.Script, trigger: trigger, description: endpoint.Description, schedule: schedule}
	}
	return result, nil
}

func buildWSClientConfigs(config APIConfig) (map[string]wsClientConfig, error) {
	result := make(map[string]wsClientConfig)
	for name, endpoint := range config {
		if strings.TrimSpace(endpoint.Type) != apiTypeWSClient {
			continue
		}
		if strings.TrimSpace(endpoint.Script) == "" {
			return nil, fmt.Errorf("ws_client %s: script is missing", name)
		}
		connectURL, err := resolveConnectURL(endpoint.ConnectURL)
		if err != nil {
			return nil, fmt.Errorf("ws_client %s: %w", name, err)
		}
		result[name] = wsClientConfig{name: name, scriptPath: endpoint.Script, connectURL: connectURL, description: endpoint.Description}
	}
	return result, nil
}

func signalRuntime(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func newScheduleRuntime(cfg scheduleJobConfig) *scheduleRuntime {
	copy := cfg
	return &scheduleRuntime{desired: &copy, wake: make(chan struct{}, 1), done: make(chan struct{})}
}

func sameScheduleTiming(a, b scheduleJobConfig) bool {
	return a.name == b.name && a.scriptPath == b.scriptPath && a.trigger == b.trigger
}
func sameScheduleConfig(a, b scheduleJobConfig) bool {
	return sameScheduleTiming(a, b) && a.description == b.description
}

func (runtime *scheduleRuntime) update(cfg *scheduleJobConfig) (bool, bool) {
	runtime.mu.Lock()
	if runtime.stopped {
		runtime.mu.Unlock()
		return false, false
	}
	if cfg == nil {
		if runtime.desired == nil {
			runtime.mu.Unlock()
			return true, false
		}
		runtime.desired = nil
		if runtime.mcpCancel != nil {
			runtime.mcpCancel()
		}
		runtime.mu.Unlock()
		signalRuntime(runtime.wake)
		return true, true
	}
	if runtime.desired != nil && sameScheduleConfig(*runtime.desired, *cfg) {
		runtime.mu.Unlock()
		return true, false
	}
	wake := runtime.desired == nil || !sameScheduleTiming(*runtime.desired, *cfg)
	copy := *cfg
	runtime.desired = &copy
	runtime.mu.Unlock()
	if wake {
		signalRuntime(runtime.wake)
	}
	return true, true
}

func (runtime *scheduleRuntime) current(stop bool) (scheduleJobConfig, bool) {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.desired == nil {
		if stop {
			runtime.stopped = true
		}
		return scheduleJobConfig{}, false
	}
	return *runtime.desired, true
}

func (runtime *scheduleRuntime) run() {
	defer close(runtime.done)
	for {
		cfg, active := runtime.current(true)
		if !active {
			return
		}
		next := cfg.schedule.next(time.Now())
		if next.IsZero() {
			serviceLog(slog.LevelWarn, "schedule_no_next_run", "job", cfg.name)
			<-runtime.wake
			continue
		}
		serviceLog(slog.LevelDebug, "schedule_next_run", "job", cfg.name, "next_run", next)
		timer := time.NewTimer(time.Until(next))
		select {
		case <-runtime.wake:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			continue
		case <-timer.C:
		}
		latest, active := runtime.current(false)
		if !active || !sameScheduleTiming(cfg, latest) {
			continue
		}
		params := map[string]interface{}{"api": latest.name, "nyan_job_name": latest.name, "nyan_schedule_trigger_type": latest.trigger.Type, "nyan_schedule_trigger": latest.trigger.Value, "nyan_schedule_time": next.Format(time.RFC3339), "nyan_schedule_description": latest.description}
		mcpContext, mcpDone := runtime.beginMCPExecution()
		value, err := runJavaScriptValueWithContext(currentAPISnapshot(), nyanMCPGinWithContext(nil, mcpContext), latest.scriptPath, "", params)
		mcpDone()
		result := ""
		if err == nil {
			result, err = javaScriptValueString(value)
		}
		if err != nil {
			logServiceError(slog.LevelError, "schedule_failed", err, "job", latest.name)
		} else {
			serviceLog(slog.LevelInfo, "schedule_completed", "job", latest.name, "result_bytes", len(result))
		}
	}
}

func newWSClientRuntime(cfg wsClientConfig) *wsClientRuntime {
	copy := cfg
	return &wsClientRuntime{desired: &copy, wake: make(chan struct{}, 1), done: make(chan struct{})}
}

func (runtime *wsClientRuntime) update(cfg *wsClientConfig) (bool, bool, bool) {
	runtime.mu.Lock()
	if runtime.stopped {
		runtime.mu.Unlock()
		return false, false, false
	}
	if cfg == nil {
		if runtime.desired == nil {
			runtime.mu.Unlock()
			return true, false, false
		}
		runtime.desired = nil
		conn, cancel := runtime.conn, runtime.dialCancel
		runtime.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		if conn != nil {
			_ = conn.Close()
		}
		signalRuntime(runtime.wake)
		return true, true, false
	}
	if runtime.desired != nil && *runtime.desired == *cfg {
		runtime.mu.Unlock()
		return true, false, false
	}
	reconnect := runtime.desired == nil || runtime.desired.connectURL != cfg.connectURL
	copy := *cfg
	runtime.desired = &copy
	conn, cancel := runtime.conn, runtime.dialCancel
	runtime.mu.Unlock()
	if reconnect {
		if cancel != nil {
			cancel()
		}
		if conn != nil {
			_ = conn.Close()
		}
		signalRuntime(runtime.wake)
	}
	return true, true, reconnect
}

func (runtime *wsClientRuntime) current(stop bool) (wsClientConfig, bool) {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.desired == nil {
		if stop {
			runtime.stopped = true
		}
		return wsClientConfig{}, false
	}
	return *runtime.desired, true
}

func (runtime *wsClientRuntime) beginDial(cfg wsClientConfig) (context.Context, context.CancelFunc, bool) {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.stopped || runtime.desired == nil || runtime.desired.connectURL != cfg.connectURL {
		return nil, nil, false
	}
	ctx, cancel := context.WithCancel(context.Background())
	runtime.dialCancel = cancel
	return ctx, cancel, true
}

func (runtime *wsClientRuntime) finishDial(cancel context.CancelFunc) {
	runtime.mu.Lock()
	runtime.dialCancel = nil
	runtime.mu.Unlock()
	cancel()
}
func (runtime *wsClientRuntime) acceptConnection(conn *websocket.Conn, url string) bool {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.stopped || runtime.desired == nil || runtime.desired.connectURL != url {
		return false
	}
	runtime.conn = conn
	return true
}
func (runtime *wsClientRuntime) clearConnection(conn *websocket.Conn) {
	runtime.mu.Lock()
	if runtime.conn == conn {
		runtime.conn = nil
	}
	runtime.mu.Unlock()
}

func (runtime *wsClientRuntime) run() {
	defer close(runtime.done)
	backoff := time.Second
	for {
		cfg, active := runtime.current(true)
		if !active {
			return
		}
		connected, err := runtime.connectAndListen(cfg)
		latest, active := runtime.current(true)
		if !active {
			return
		}
		if latest.connectURL != cfg.connectURL {
			select {
			case <-runtime.wake:
			default:
			}
			backoff = time.Second
			continue
		}
		if err != nil {
			logWebSocketDisconnect("ws_client_disconnected", cfg.name, err)
		}
		if connected {
			backoff = time.Second
		}
		timer := time.NewTimer(backoff)
		select {
		case <-runtime.wake:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			backoff = time.Second
		case <-timer.C:
			backoff *= 2
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
		}
	}
}

// connectAndListen reports whether a connection was established, even if it later failed.
func (runtime *wsClientRuntime) connectAndListen(cfg wsClientConfig) (bool, error) {
	ctx, cancel, ok := runtime.beginDial(cfg)
	if !ok {
		return false, nil
	}
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, cfg.connectURL, nil)
	runtime.finishDial(cancel)
	if err != nil {
		return false, fmt.Errorf("dial failed: %w", err)
	}
	conn.SetReadLimit(globalConfig.ReceiveLimits.webSocketMessageBytes())
	if !runtime.acceptConnection(conn, cfg.connectURL) {
		_ = conn.Close()
		return false, nil
	}
	serviceLog(slog.LevelInfo, "ws_client_connected", "client", cfg.name)
	defer runtime.clearConnection(conn)
	defer conn.Close()
	for {
		msgType, data, err := conn.ReadMessage()
		if err != nil {
			return true, fmt.Errorf("read error: %w", err)
		}
		latest, active := runtime.current(false)
		if !active || latest.connectURL != cfg.connectURL {
			return true, nil
		}
		serviceLog(slog.LevelDebug, "ws_client_message_received", "client", latest.name, "message_type", websocketMessageTypeLabel(msgType), "bytes", len(data))
		params := map[string]interface{}{"api": latest.name, "ws_client": latest.name, "ws_message_type": websocketMessageTypeLabel(msgType), "ws_message_text": string(data), "ws_connect_url": latest.connectURL, "ws_description": latest.description}
		if msgType == websocket.BinaryMessage {
			params["ws_message_base64"] = base64.StdEncoding.EncodeToString(data)
		}
		if msgType == websocket.TextMessage {
			var decoded interface{}
			// Non-JSON text remains a supported payload. Validate syntax without
			// materializing a tree before applying the JSON-only depth policy.
			if json.Valid(data) {
				if err := validateIncomingJSONDepth(data); err != nil {
					_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.ClosePolicyViolation, err.Error()), time.Now().Add(time.Second))
					return true, err
				}
				if json.Unmarshal(data, &decoded) == nil {
					params["ws_message_json"] = decoded
				}
			}
		}
		result, err := runJavaScript(latest.scriptPath, "", params)
		if err != nil {
			logServiceError(slog.LevelError, "ws_client_script_failed", err, "client", latest.name)
			continue
		}
		if result = strings.TrimSpace(result); result != "" {
			if err := conn.WriteMessage(websocket.TextMessage, []byte(result)); err != nil {
				return true, fmt.Errorf("send error: %w", err)
			}
		}
	}
}

// MCP/OAuth execution is intentionally delegated to JavaScript. Go only
// transports request data to the configured hook and serializes its result.
type mcpRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type mcpRuntimeURLs struct{ Origin, Resource, Issuer, AuthorizationServerMetadata, ProtectedResourceMetadata, AuthorizationEndpoint, TokenEndpoint, RegistrationEndpoint string }

var mcpDNSLabelPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

func deriveMCPRuntimeURLs(request *http.Request, name string, mcp EndpointConfig) (mcpRuntimeURLs, error) {
	if request == nil || request.URL == nil {
		return mcpRuntimeURLs{}, fmt.Errorf("request URL unavailable")
	}
	scheme := strings.ToLower(request.URL.Scheme)
	if scheme == "" {
		if request.TLS != nil {
			scheme = "https"
		} else {
			scheme = "http"
		}
	}
	if scheme != "http" && scheme != "https" {
		return mcpRuntimeURLs{}, fmt.Errorf("invalid scheme")
	}
	parsed, err := url.Parse("//" + strings.TrimSpace(request.Host))
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.Path != "" {
		return mcpRuntimeURLs{}, fmt.Errorf("invalid host")
	}
	hostname := parsed.Hostname()
	if net.ParseIP(hostname) == nil {
		for _, label := range strings.Split(hostname, ".") {
			if !mcpDNSLabelPattern.MatchString(label) {
				return mcpRuntimeURLs{}, fmt.Errorf("invalid host")
			}
		}
	}
	if port := parsed.Port(); port != "" {
		number, e := strconv.Atoi(port)
		if e != nil || number < 1 || number > 65535 {
			return mcpRuntimeURLs{}, fmt.Errorf("invalid port")
		}
	}
	authority := parsed.Host
	origin := scheme + "://" + authority
	apiURL := func(api string) string {
		if api == "" {
			return ""
		}
		path, e := canonicalAPIEndpointPath(api)
		if e != nil {
			return ""
		}
		return origin + path
	}
	path, _ := canonicalAPIEndpointPath(name)
	return mcpRuntimeURLs{Origin: origin, Resource: origin + path, Issuer: origin, AuthorizationServerMetadata: apiURL(mcp.OAuth.AuthorizationServerMetadata), ProtectedResourceMetadata: apiURL(mcp.OAuth.ProtectedResourceMetadataAPI), AuthorizationEndpoint: apiURL(mcp.OAuth.Authorize), TokenEndpoint: apiURL(mcp.OAuth.Token), RegistrationEndpoint: apiURL(mcp.OAuth.Register)}, nil
}

func dispatchMCPOrOAuth(c *gin.Context) bool {
	snapshot := currentAPISnapshot()
	if snapshot == nil {
		return false
	}
	apiName := strings.Trim(strings.TrimSpace(c.Request.URL.Path), "/")
	if c.Request.URL.Path == "/" {
		apiName = strings.TrimSpace(c.Query("api"))
	}
	for name, mcp := range snapshot.Config {
		if mcp.Type != apiTypeMCP || mcp.Transport != "streamable_http" {
			continue
		}
		if apiName == name {
			handleMCPHTTP(c, snapshot, name, mcp)
			return true
		}
		if role, ok := mcpOAuthRoleForAPI(mcp, apiName); ok {
			handleOAuthJavaScript(c, snapshot, name, mcp, role)
			return true
		}
	}
	return false
}

func mcpOAuthRoleForAPI(mcp EndpointConfig, apiName string) (string, bool) {
	refs := []struct{ api, role string }{{mcp.OAuth.AuthorizationServerMetadata, "authorizationServerMetadata"}, {mcp.OAuth.ProtectedResourceMetadataAPI, "protectedResourceMetadata"}, {mcp.OAuth.Authorize, "oauthAuthorize"}, {mcp.OAuth.Token, "oauthToken"}, {mcp.OAuth.Register, "oauthRegister"}, {mcp.OAuth.VerifyAccess, "oauthValidateAccessToken"}}
	for _, ref := range refs {
		if ref.api != "" && ref.api == apiName {
			return ref.role, true
		}
	}
	return "", false
}

func handleMCPHTTP(c *gin.Context, snapshot *APIConfigSnapshot, endpointName string, mcp EndpointConfig) {
	runtimeURLs, err := deriveMCPRuntimeURLs(c.Request, endpointName, mcp)
	if err != nil {
		closeUnreadRequestBody(c.Writer, c.Request)
		c.JSON(http.StatusMisdirectedRequest, gin.H{"error": "invalid Host"})
		return
	}
	if !mcpOriginAllowed(c.Request.Header.Get("Origin"), mcp, runtimeURLs.Origin) {
		closeUnreadRequestBody(c.Writer, c.Request)
		c.JSON(http.StatusForbidden, gin.H{"error": "origin is not allowed"})
		return
	}
	if origin := strings.TrimSpace(c.Request.Header.Get("Origin")); origin != "" {
		c.Header("Access-Control-Allow-Origin", origin)
		c.Header("Vary", "Origin")
		c.Header("Access-Control-Allow-Headers", "Content-Type, Accept, Authorization, MCP-Protocol-Version, MCP-Session-Id, Last-Event-ID")
		c.Header("Access-Control-Allow-Methods", "POST, OPTIONS")
		c.Header("Access-Control-Expose-Headers", "WWW-Authenticate, MCP-Protocol-Version, Retry-After")
	}
	if c.Request.Method == http.MethodOptions {
		closeUnreadRequestBody(c.Writer, c.Request)
		c.Status(http.StatusNoContent)
		return
	}
	if c.Request.Method != http.MethodPost {
		c.Header("Allow", "POST, OPTIONS")
		closeUnreadRequestBody(c.Writer, c.Request)
		c.Status(http.StatusMethodNotAllowed)
		return
	}
	if allowed, retryAfter := mcpRateLimitAllows(endpointName, mcp.RateLimit, c.Request.RemoteAddr, time.Now()); !allowed {
		c.Header("Retry-After", strconv.Itoa(max(1, int(math.Ceil(retryAfter.Seconds())))))
		closeUnreadRequestBody(c.Writer, c.Request)
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "rate limit exceeded"})
		return
	}
	release, acquired := acquireMCPExecutionSlot(endpointName, mcpMaxConcurrent(mcp))
	if !acquired {
		c.Header("Retry-After", "1")
		closeUnreadRequestBody(c.Writer, c.Request)
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "MCP server is busy"})
		return
	}
	defer release()
	contentType, _, contentTypeErr := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if contentTypeErr != nil || contentType != "application/json" {
		closeUnreadRequestBody(c.Writer, c.Request)
		c.JSON(http.StatusUnsupportedMediaType, gin.H{"error": "Content-Type must be application/json"})
		return
	}
	if !strings.Contains(c.GetHeader("Accept"), "application/json") || !strings.Contains(c.GetHeader("Accept"), "text/event-stream") {
		closeUnreadRequestBody(c.Writer, c.Request)
		c.JSON(http.StatusNotAcceptable, gin.H{"error": "Accept must include application/json and text/event-stream"})
		return
	}
	body, err := readBoundedRequestBody(c.Writer, c.Request, globalConfig.ReceiveLimits.httpBodyBytes())
	if err != nil {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "request body is too large"})
		return
	}
	// OAuth checks and the verifier receive the same parsed request body.
	c.Request.Body = io.NopCloser(bytes.NewReader(body))
	if len(bytes.TrimSpace(body)) == 0 || bytes.HasPrefix(bytes.TrimSpace(body), []byte("[")) {
		mcpWriteError(c, nil, -32600, "Invalid Request")
		return
	}
	if err := validateIncomingJSONDepth(body); err != nil {
		mcpWriteError(c, nil, -32600, err.Error())
		return
	}
	if err := validateNoDuplicateJSONKeys(body); err != nil {
		mcpWriteError(c, nil, -32600, "Invalid Request")
		return
	}
	var request mcpRPCRequest
	decoder := json.NewDecoder(bytes.NewReader(body))
	if err := decoder.Decode(&request); err != nil || decoder.Decode(&struct{}{}) != io.EOF || request.JSONRPC != "2.0" || request.Method == "" || !validMCPRequestID(request.ID) {
		mcpWriteError(c, nil, -32700, "Parse error")
		return
	}
	if request.Method == "initialize" {
		var params map[string]interface{}
		_ = json.Unmarshal(request.Params, &params)
		version, _ := params["protocolVersion"].(string)
		if version == "" {
			mcpWriteError(c, request.ID, -32602, "protocolVersion is required")
			return
		}
		if len(mcp.ProtocolVersions) > 0 {
			supported := false
			for _, candidate := range mcp.ProtocolVersions {
				if candidate == version {
					supported = true
					break
				}
			}
			if !supported {
				mcpWriteError(c, request.ID, -32602, "unsupported protocolVersion")
				return
			}
		}
		c.Header("MCP-Protocol-Version", version)
		mcpWriteResult(c, request.ID, mcpInitializeResult(mcp, version))
		return
	}
	protocolVersion := c.GetHeader("MCP-Protocol-Version")
	if !mcpProtocolVersionAllowed(protocolVersion, mcp.ProtocolVersions) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "MCP-Protocol-Version is missing or unsupported"})
		return
	}
	if len(bytes.TrimSpace(request.ID)) == 0 {
		c.Status(http.StatusAccepted)
		return
	}
	switch request.Method {
	case "ping":
		mcpWriteResult(c, request.ID, map[string]interface{}{})
	case "tools/list":
		mcpWriteResult(c, request.ID, map[string]interface{}{"tools": mcpToolListForTransport(mcp, true)})
	case "tools/call":
		handleMCPToolCall(c, snapshot, endpointName, mcp, runtimeURLs, request)
	default:
		mcpWriteError(c, request.ID, -32601, "Method not found")
	}
}

func mcpProtocolVersionAllowed(version string, allowed []string) bool {
	if strings.TrimSpace(version) == "" {
		return false
	}
	for _, candidate := range allowed {
		if version == candidate {
			return true
		}
	}
	return false
}

func mcpRateLimitAllows(endpointName string, limit *MCPRateLimit, remoteAddress string, now time.Time) (bool, time.Duration) {
	if limit == nil {
		return true, 0
	}
	window, err := time.ParseDuration(limit.Window)
	if err != nil || window <= 0 || limit.Requests <= 0 {
		return false, time.Second
	}
	host := remoteAddress
	if parsed, _, err := net.SplitHostPort(remoteAddress); err == nil {
		host = parsed
	}
	key := endpointName + "\x00" + host + "\x00" + strconv.Itoa(limit.Requests) + "\x00" + window.String()
	mcpRateBuckets.Lock()
	defer mcpRateBuckets.Unlock()
	if mcpRateBuckets.LastCleanup.IsZero() || now.Sub(mcpRateBuckets.LastCleanup) >= time.Minute {
		for bucketKey, bucket := range mcpRateBuckets.Buckets {
			if now.Sub(bucket.StartedAt) >= bucket.Window*2 {
				delete(mcpRateBuckets.Buckets, bucketKey)
			}
		}
		mcpRateBuckets.LastCleanup = now
	}
	bucket, exists := mcpRateBuckets.Buckets[key]
	if !exists || now.Before(bucket.StartedAt) || now.Sub(bucket.StartedAt) >= window {
		mcpRateBuckets.Buckets[key] = mcpRateBucket{StartedAt: now, Window: window, Count: 1}
		return true, 0
	}
	if bucket.Count >= limit.Requests {
		return false, window - now.Sub(bucket.StartedAt)
	}
	bucket.Count++
	mcpRateBuckets.Buckets[key] = bucket
	return true, 0
}

func mcpMaxConcurrent(endpoint EndpointConfig) int {
	if endpoint.MaxConcurrent > 0 {
		return endpoint.MaxConcurrent
	}
	return 16
}

func mcpConcurrencyKey(endpointName string, limit int) string {
	return endpointName + "\x00" + strconv.Itoa(limit)
}

// Publication holds apiConfigMu before taking the limiter lock here.
// Acquisition and release take only the limiter lock, never apiConfigMu.
func reconcileMCPConcurrencyLimiters(config APIConfig) {
	current := make(map[string]bool)
	for name, endpoint := range config {
		if endpoint.Type == apiTypeMCP && endpoint.Transport == "streamable_http" {
			current[mcpConcurrencyKey(name, mcpMaxConcurrent(endpoint))] = true
		}
	}
	mcpConcurrencyLimiters.Lock()
	defer mcpConcurrencyLimiters.Unlock()
	mcpConcurrencyLimiters.Current = current
	for key, limiter := range mcpConcurrencyLimiters.Limiters {
		if !current[key] && len(limiter) == 0 {
			delete(mcpConcurrencyLimiters.Limiters, key)
		}
	}
}

func acquireMCPExecutionSlot(endpointName string, limit int) (func(), bool) {
	key := mcpConcurrencyKey(endpointName, limit)
	mcpConcurrencyLimiters.Lock()
	defer mcpConcurrencyLimiters.Unlock()
	limiter := mcpConcurrencyLimiters.Limiters[key]
	if limiter == nil {
		limiter = make(chan struct{}, limit)
		mcpConcurrencyLimiters.Limiters[key] = limiter
	}
	// Keep lookup and acquisition atomic with removal of unused limiters.
	select {
	case limiter <- struct{}{}:
		return func() {
			mcpConcurrencyLimiters.Lock()
			defer mcpConcurrencyLimiters.Unlock()
			<-limiter
			// This also reclaims entries acquired later by an old snapshot.
			if !mcpConcurrencyLimiters.Current[key] && len(limiter) == 0 {
				delete(mcpConcurrencyLimiters.Limiters, key)
			}
		}, true
	default:
		return func() {}, false
	}
}

func handleMCPToolCall(c *gin.Context, snapshot *APIConfigSnapshot, endpointName string, mcp EndpointConfig, runtimeURLs mcpRuntimeURLs, request mcpRPCRequest) {
	var params struct {
		Name      string                 `json:"name"`
		Arguments map[string]interface{} `json:"arguments"`
	}
	if err := json.Unmarshal(request.Params, &params); err != nil || params.Name == "" {
		mcpWriteError(c, request.ID, -32602, "Invalid params")
		return
	}
	var tool MCPToolConfig
	for _, candidate := range mcp.Tools {
		if candidate.Name == params.Name {
			tool = candidate
			break
		}
	}
	if tool.Name == "" {
		mcpWriteError(c, request.ID, -32602, "Unknown tool")
		return
	}
	principal, authenticated := interface{}(map[string]interface{}{"anonymous": true, "transport": "streamable_http"}), true
	if mcpOAuthConfigured(mcp.OAuth) {
		result := invokeOAuthHook(c, snapshot, endpointName, mcp, runtimeURLs, "oauthValidateAccessToken", map[string]interface{}{"authorization": c.GetHeader("Authorization"), "tool": tool.Name, "required_scopes": mcpToolScopes(tool)})
		principal, authenticated = result.Value, result.Allowed && result.CheckResponse == nil
	}
	if !authenticated {
		challenge := fmt.Sprintf(`Bearer resource_metadata="%s", scope="%s"`, runtimeURLs.ProtectedResourceMetadata, strings.Join(mcpToolScopes(tool), " "))
		c.Header("WWW-Authenticate", challenge)
		mcpWriteHTTPResult(c, request.ID, http.StatusUnauthorized, map[string]interface{}{"content": []map[string]interface{}{{"type": "text", "text": "Authentication required."}}, "isError": true, "_meta": map[string]interface{}{"mcp/www_authenticate": []string{challenge}}})
		return
	}
	if params.Arguments == nil {
		params.Arguments = map[string]interface{}{}
	}
	for key := range params.Arguments {
		if key == "api" || key == "mcp_principal" || key == "mcp_tool" || strings.HasPrefix(key, "_headers") || strings.HasPrefix(key, "_remote") {
			mcpWriteError(c, request.ID, -32602, "Tool arguments contain a reserved parameter")
			return
		}
	}
	if _, err := parseExecutionMode(params.Arguments); err != nil {
		mcpWriteHTTPResult(c, request.ID, http.StatusOK, map[string]interface{}{"content": []map[string]interface{}{{"type": "text", "text": err.Error()}}, "isError": true})
		return
	}
	if err := validateMCPJSONSchemaValue(normalizedMCPInputSchema(tool.InputSchema), params.Arguments); err != nil {
		mcpWriteError(c, request.ID, -32602, "Tool arguments do not match inputSchema")
		return
	}
	payload, toolError := executeMCPToolWithContext(snapshot, c, tool, params.Arguments, principal, request.ID)
	if toolError != "" {
		mcpWriteHTTPResult(c, request.ID, http.StatusOK, map[string]interface{}{"content": []map[string]interface{}{{"type": "text", "text": toolError}}, "isError": true})
		return
	}
	mcpWriteResult(c, request.ID, payload)
}

func mcpToolScopes(tool MCPToolConfig) []string {
	result := []string{}
	seen := map[string]bool{}
	for _, scheme := range tool.SecuritySchemes {
		raw, ok := scheme["scopes"].([]interface{})
		if ok {
			for _, item := range raw {
				value, ok := item.(string)
				if ok && !seen[value] {
					seen[value] = true
					result = append(result, value)
				}
			}
		}
		if typed, ok := scheme["scopes"].([]string); ok {
			for _, value := range typed {
				if !seen[value] {
					seen[value] = true
					result = append(result, value)
				}
			}
		}
	}
	return result
}

type oauthAPIResult struct {
	Value         interface{}
	Allowed       bool
	Response      APIResponse
	CheckResponse *ParamCheckResponse
}

type oauthRequestInputError struct {
	status  int
	message string
}

func (err *oauthRequestInputError) Error() string {
	return err.message
}

// Script response headers remain private until the OAuth checks have passed.
// Sharing this context with nyanCallMe also stages cookies from nested APIs.
type oauthPendingResponseWriter struct {
	gin.ResponseWriter
	headers http.Header
}

func (writer *oauthPendingResponseWriter) Header() http.Header {
	return writer.headers
}

func oauthPendingRequestContext(c *gin.Context) (*gin.Context, func()) {
	pending := c.Copy()
	writer := &oauthPendingResponseWriter{ResponseWriter: c.Writer, headers: c.Writer.Header().Clone()}
	pending.Writer = writer
	return pending, func() {
		for name, values := range writer.headers {
			c.Writer.Header()[name] = append([]string(nil), values...)
		}
	}
}

func oauthOutputCheckResponse(c *gin.Context, response APIResponse) APIResponse {
	// Preserve script-provided header spelling: existing checks access these
	// object keys directly, unlike HTTP's case-insensitive header lookup.
	headers := make(map[string]string, len(response.Headers)+len(c.Writer.Header())+1)
	for name, value := range response.Headers {
		headers[name] = value
	}
	hasHeader := func(name string) bool {
		for existing := range headers {
			if strings.EqualFold(existing, name) {
				return true
			}
		}
		return false
	}
	for name, values := range c.Writer.Header() {
		if !hasHeader(name) {
			headers[name] = strings.Join(values, ",")
		}
	}
	if !hasHeader("Content-Type") {
		headers["Content-Type"] = response.ContentType
	}
	response.Headers = headers
	return response
}

func oauthHookParams(c *gin.Context, snapshot *APIConfigSnapshot, endpointName string, mcp EndpointConfig, runtimeURLs mcpRuntimeURLs, hookName, apiName string, extra map[string]interface{}) (map[string]interface{}, error) {
	apiPath, pathErr := canonicalAPIEndpointPath(apiName)
	if pathErr != nil {
		return nil, pathErr
	}
	params := map[string]interface{}{"oauth_hook": hookName, "oauth_api": apiName, "method": c.Request.Method, "request_path": c.Request.URL.Path, "path": apiPath, "endpoint": endpointName, "mcp_api_name": endpointName, "issuer": runtimeURLs.Issuer, "resource": runtimeURLs.Resource, "authorization_server_metadata_url": runtimeURLs.AuthorizationServerMetadata, "protected_resource_metadata_url": runtimeURLs.ProtectedResourceMetadata, "authorization_endpoint": runtimeURLs.AuthorizationEndpoint, "token_endpoint": runtimeURLs.TokenEndpoint, "registration_endpoint": runtimeURLs.RegistrationEndpoint, "scopes": mcp.OAuth.Scopes, "redirect_uri_allowed_prefixes": mcp.RedirectURIAllowedPrefixes, "state_directory": mcpOAuthStateDirectory(snapshot, endpointName), "authorization": c.GetHeader("Authorization")}
	for key, value := range extra {
		params[key] = value
	}
	if c.Request.URL != nil {
		params["query"] = c.Request.URL.Query()
	}
	params["headers"] = c.Request.Header
	cookies := map[string]string{}
	for _, cookie := range c.Request.Cookies() {
		cookies[cookie.Name] = cookie.Value
	}
	params["cookies"] = cookies
	if c.Request.Method == http.MethodPost {
		var data []byte
		if c.Request.Body != nil {
			var readErr error
			data, readErr = readBoundedRequestBody(c.Writer, c.Request, globalConfig.ReceiveLimits.httpBodyBytes())
			var tooLarge *http.MaxBytesError
			if errors.As(readErr, &tooLarge) {
				return nil, &oauthRequestInputError{status: http.StatusRequestEntityTooLarge, message: "request body is too large"}
			}
			if readErr != nil {
				return nil, &oauthRequestInputError{status: http.StatusBadRequest, message: "failed to read request body"}
			}
		}
		c.Request.Body = http.MaxBytesReader(c.Writer, io.NopCloser(bytes.NewReader(data)), globalConfig.ReceiveLimits.httpBodyBytes())
		contentType := c.GetHeader("Content-Type")
		if strings.HasPrefix(contentType, "application/json") {
			if err := validateIncomingJSONDepth(data); err != nil {
				return nil, &oauthRequestInputError{status: http.StatusBadRequest, message: err.Error()}
			}
			var body interface{}
			if json.Unmarshal(data, &body) != nil {
				return nil, &oauthRequestInputError{status: http.StatusBadRequest, message: "invalid JSON data"}
			}
			params["body"] = body
		} else {
			if err := c.Request.ParseForm(); err != nil {
				return nil, &oauthRequestInputError{status: http.StatusBadRequest, message: "invalid form data"}
			}
			params["form"] = c.Request.PostForm
		}
	}
	// Match normal execution: body overrides query; duplicates remain invalid.
	setExecutionModeValues(params, c.Request.URL.Query()["nyan_mode"])
	setExecutionModeValues(params, c.Request.PostForm["nyan_mode"])
	if body, ok := params["body"].(map[string]interface{}); ok {
		if mode, exists := body["nyan_mode"]; exists {
			params["nyan_mode"] = mode
		}
	}
	if hookName == "oauthValidateAccessToken" {
		delete(params, "nyan_mode")
	} else if _, err := parseExecutionMode(params); err != nil {
		return nil, &oauthRequestInputError{status: http.StatusBadRequest, message: err.Error()}
	}

	return params, nil
}

// OAuth responses default to JSON, while explicit HTTP response objects retain
// their status, headers and body. Both outCheck and the writer use these bytes.
func oauthHTTPResponse(value interface{}) (APIResponse, error) {
	response := APIResponse{Status: http.StatusOK, ContentType: "application/json; charset=utf-8", Headers: map[string]string{}}
	if fields, ok := value.(map[string]interface{}); ok {
		if rawStatus, exists := fields["status"]; exists {
			status, valid := parseStatusCode(rawStatus)
			if !valid || status < 100 || status > 599 {
				return response, fmt.Errorf("invalid OAuth response status")
			}
			response.Status = status
			if contentType, ok := fields["contentType"].(string); ok && contentType != "" {
				response.ContentType = contentType
			}
			if headers, ok := fields["headers"].(map[string]interface{}); ok {
				for key, value := range headers {
					response.Headers[key] = fmt.Sprint(value)
				}
			}
			body, err := jsBodyToBytes(fields["body"])
			response.Body = body
			return response, err
		}
	}
	body, err := json.Marshal(value)
	response.Body = body
	return response, err
}

func invokeOAuthHook(c *gin.Context, snapshot *APIConfigSnapshot, endpointName string, mcp EndpointConfig, runtimeURLs mcpRuntimeURLs, hookName string, extra map[string]interface{}) oauthAPIResult {
	result := oauthAPIResult{Response: APIResponse{
		Status: http.StatusUnauthorized, ContentType: "application/json; charset=utf-8",
		Headers: map[string]string{}, Body: []byte(`{"error":"OAuth hook denied the request"}`),
	}}
	apiName := map[string]string{
		"authorizationServerMetadata": mcp.OAuth.AuthorizationServerMetadata,
		"protectedResourceMetadata":   mcp.OAuth.ProtectedResourceMetadataAPI,
		"oauthRegister":               mcp.OAuth.Register, "oauthAuthorize": mcp.OAuth.Authorize,
		"oauthToken": mcp.OAuth.Token, "oauthValidateAccessToken": mcp.OAuth.VerifyAccess,
	}[hookName]
	backing, exists := snapshot.Config[apiName]
	metadata := hookName == "authorizationServerMetadata" || hookName == "protectedResourceMetadata"
	if !exists || (!metadata && strings.TrimSpace(backing.Script) == "") {
		return result
	}
	params, err := oauthHookParams(c, snapshot, endpointName, mcp, runtimeURLs, hookName, apiName, extra)
	if err != nil {
		var inputError *oauthRequestInputError
		if errors.As(err, &inputError) {
			result.Response.Status = inputError.status
			result.Response.Body, _ = json.Marshal(gin.H{"error": inputError.message})
		}
		return result
	}
	// Keep the existing cache policy even when staged script headers are discarded.
	if strings.TrimSpace(backing.ParamCheck) != "" && c.Writer != nil && !c.Writer.Written() {
		c.Header("Cache-Control", "no-store")
		c.Header("Pragma", "no-cache")
	}
	pendingContext, commitHeaders := oauthPendingRequestContext(c)
	exePath, err := os.Executable()
	if err != nil {
		checkResponse := newParamCheckError(http.StatusInternalServerError, err.Error())
		result.CheckResponse = &checkResponse
		return result
	}
	exeDir := filepath.Dir(exePath)
	if _, checkResponse := evaluateParamCheckWithSnapshot(pendingContext, snapshot, backing, exeDir, "", params); checkResponse != nil {
		if params["nyan_mode"] == "checkOnly" && strings.TrimSpace(backing.ParamCheck) == "" {
			checkResponse.Status = http.StatusInternalServerError
		}
		result.CheckResponse = checkResponse
		if hookName != "oauthValidateAccessToken" && checkResponse.Success {
			commitHeaders()
		}
		return result
	}

	var exported interface{}
	switch hookName {
	case "authorizationServerMetadata":
		exported = gin.H{"issuer": runtimeURLs.Issuer, "authorization_endpoint": runtimeURLs.AuthorizationEndpoint, "token_endpoint": runtimeURLs.TokenEndpoint, "registration_endpoint": runtimeURLs.RegistrationEndpoint, "response_types_supported": []string{"code"}, "grant_types_supported": []string{"authorization_code", "refresh_token"}, "token_endpoint_auth_methods_supported": []string{"none"}, "code_challenge_methods_supported": []string{"S256"}, "scopes_supported": mcp.OAuth.Scopes}
	case "protectedResourceMetadata":
		exported = gin.H{"resource": runtimeURLs.Resource, "authorization_servers": []string{runtimeURLs.Issuer}, "scopes_supported": mcp.OAuth.Scopes}
	default:
		value, runErr := runJavaScriptValueWithContext(snapshot, pendingContext, backing.Script, "", params)
		if runErr != nil {
			return result
		}
		if value != nil && !goja.IsUndefined(value) && !goja.IsNull(value) {
			exported = value.Export()
		}
	}
	result.Value, result.Allowed = exported, exported != nil && hookName != "oauthValidateAccessToken"
	if fields, ok := exported.(map[string]interface{}); ok {
		if allowed, exists := fields["allowed"].(bool); exists {
			result.Value, result.Allowed = fields["principal"], allowed
		} else if authenticated, exists := fields["authenticated"].(bool); exists {
			result.Value, result.Allowed = fields["principal"], authenticated
		}
	}
	if hookName == "oauthValidateAccessToken" {
		// The verifier's output is a decision object, not an HTTP response.
		// Give outCheck the complete decision before it is used for authorization.
		result.Response = APIResponse{Status: http.StatusOK, ContentType: "application/json; charset=utf-8", Headers: map[string]string{}}
		result.Response.Body, err = json.Marshal(exported)
	} else if result.Allowed {
		result.Response, err = oauthHTTPResponse(result.Value)
	}
	if err != nil {
		checkResponse := newParamCheckError(http.StatusInternalServerError, err.Error())
		result.Allowed, result.CheckResponse = false, &checkResponse
		return result
	}
	checkedResponse := oauthOutputCheckResponse(pendingContext, result.Response)
	if checkResponse := evaluateOutCheckWithSnapshot(pendingContext, snapshot, backing, exeDir, "", params, &checkedResponse); checkResponse != nil {
		result.Allowed, result.CheckResponse = false, checkResponse
	} else {
		result.Response.Status = checkedResponse.Status
	}
	if result.Allowed && result.CheckResponse == nil {
		commitHeaders()
	}
	return result
}

func handleOAuthJavaScript(c *gin.Context, snapshot *APIConfigSnapshot, endpointName string, mcp EndpointConfig, role string) {
	runtimeURLs, err := deriveMCPRuntimeURLs(c.Request, endpointName, mcp)
	if err != nil {
		closeUnreadRequestBody(c.Writer, c.Request)
		c.JSON(http.StatusMisdirectedRequest, gin.H{"error": "invalid Host"})
		return
	}
	if !mcpOriginAllowed(c.GetHeader("Origin"), mcp, runtimeURLs.Origin) {
		closeUnreadRequestBody(c.Writer, c.Request)
		c.JSON(http.StatusForbidden, gin.H{"error": "origin is not allowed"})
		return
	}
	if origin := strings.TrimSpace(c.GetHeader("Origin")); origin != "" {
		c.Header("Access-Control-Allow-Origin", origin)
		c.Header("Vary", "Origin")
		c.Header("Access-Control-Allow-Headers", "Content-Type, Accept, Authorization")
		c.Header("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	}
	if c.Request.Method == http.MethodOptions {
		closeUnreadRequestBody(c.Writer, c.Request)
		c.Status(http.StatusNoContent)
		return
	}
	if role == "authorizationServerMetadata" || role == "protectedResourceMetadata" {
		if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodOptions {
			c.Header("Allow", "GET, OPTIONS")
			closeUnreadRequestBody(c.Writer, c.Request)
			c.Status(http.StatusMethodNotAllowed)
			return
		}
	}
	hookName := role
	if hookName == "oauthValidateAccessToken" || hookName == "" {
		closeUnreadRequestBody(c.Writer, c.Request)
		c.Status(http.StatusNotFound)
		return
	}
	if c.Request.Method != http.MethodPost && !enforceReceiveBodyLimit(c.Writer, c.Request) {
		return
	}
	result := invokeOAuthHook(c, snapshot, endpointName, mcp, runtimeURLs, hookName, map[string]interface{}{})
	if result.CheckResponse != nil {
		writeParamCheckResponse(c, *result.CheckResponse)
		return
	}
	writeAPIResponse(c, result.Response)
}

func mcpOriginAllowed(origin string, mcp EndpointConfig, requestOrigin string) bool {
	if origin == "" {
		return true
	}
	for _, allowed := range mcp.AllowedOrigins {
		if strings.TrimSuffix(origin, "/") == strings.TrimSuffix(allowed, "/") {
			return true
		}
	}
	return strings.EqualFold(strings.TrimSuffix(origin, "/"), strings.TrimSuffix(requestOrigin, "/"))
}

func mcpOAuthStateDirectory(snapshot *APIConfigSnapshot, name string) string {
	root := strings.TrimSpace(globalConfig.OAuthStateRoot)
	if root == "" && snapshot != nil {
		source := snapshot.Sources[name]
		if source == "" {
			source = snapshot.RootPath
		}
		root = filepath.Join(filepath.Dir(source), "oauth-state")
	}
	return filepath.Join(root, filepath.FromSlash(name))
}

func mcpWriteResult(c *gin.Context, id json.RawMessage, result interface{}) {
	mcpWriteHTTPResult(c, id, http.StatusOK, map[string]interface{}{"jsonrpc": "2.0", "id": rawMCPID(id), "result": result})
}

func mcpWriteError(c *gin.Context, id json.RawMessage, code int, message string) {
	mcpWriteHTTPResult(c, id, http.StatusOK, map[string]interface{}{"jsonrpc": "2.0", "id": rawMCPID(id), "error": map[string]interface{}{"code": code, "message": message}})
}

func mcpWriteHTTPResult(c *gin.Context, id json.RawMessage, status int, payload interface{}) {
	object, isObject := payload.(map[string]interface{})
	if !isObject || object["jsonrpc"] == nil {
		payload = map[string]interface{}{"jsonrpc": "2.0", "id": rawMCPID(id), "result": payload}
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		status = http.StatusInternalServerError
		encoded = []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32603,"message":"MCP response could not be serialized"}}`)
	} else if len(encoded) > maxMCPResponseBytes {
		status = http.StatusInternalServerError
		encoded = []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32603,"message":"MCP response is too large"}}`)
	}
	c.Data(status, "application/json; charset=utf-8", encoded)
}

func rawMCPID(id json.RawMessage) interface{} {
	if len(id) == 0 {
		return nil
	}
	return id
}

type mcpStdioLifecycle int

const (
	mcpStdioCreated mcpStdioLifecycle = iota
	mcpStdioWaitingForInitialized
	mcpStdioReady
)

type mcpStdioProtocolResponse struct {
	Payload interface{}
	Respond bool
}

func selectMCPStdioServer(snapshot *APIConfigSnapshot, name string) (EndpointConfig, error) {
	if snapshot == nil {
		return EndpointConfig{}, fmt.Errorf("API snapshot is unavailable")
	}
	mcp, ok := snapshot.Config[name]
	if !ok || mcp.Type != apiTypeMCP {
		return EndpointConfig{}, fmt.Errorf("MCP API %q was not found", name)
	}
	if mcp.Transport != "stdio" {
		return EndpointConfig{}, fmt.Errorf("MCP API %q does not use stdio", name)
	}
	return mcp, nil
}

func serveMCPStdio(input io.Reader, output io.Writer, snapshot *APIConfigSnapshot, mcp EndpointConfig) error {
	if input == nil || output == nil || snapshot == nil {
		return fmt.Errorf("stdio MCP input, output, and snapshot are required")
	}
	if mcp.Transport != "stdio" {
		return fmt.Errorf("selected MCP does not use stdio")
	}
	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 64<<10), (1<<20)+1)
	state := mcpStdioCreated
	for scanner.Scan() {
		message := append([]byte(nil), scanner.Bytes()...)
		if len(message) > 1<<20 {
			return fmt.Errorf("stdio MCP message exceeds 1 MiB")
		}
		response := handleMCPStdioMessage(snapshot, mcp, &state, message)
		if response.Respond {
			if err := writeMCPStdioMessage(output, response.Payload); err != nil {
				return err
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("stdio MCP input failed: %w", err)
	}
	return nil
}

func handleMCPStdioMessage(snapshot *APIConfigSnapshot, mcp EndpointConfig, state *mcpStdioLifecycle, message []byte) mcpStdioProtocolResponse {
	request, code, msg := decodeMCPStdioRequest(message)
	if code != 0 {
		return mcpStdioError(nil, code, msg)
	}
	notification := len(request.ID) == 0
	if request.Method == "notifications/initialized" {
		if !notification {
			return mcpStdioError(request.ID, -32600, "notifications/initialized must be a notification")
		}
		if *state == mcpStdioWaitingForInitialized && mcpParamsAreObjectOrEmpty(request.Params) {
			*state = mcpStdioReady
		}
		return mcpStdioProtocolResponse{}
	}
	if notification {
		return mcpStdioProtocolResponse{}
	}
	if request.Method == "initialize" {
		if *state != mcpStdioCreated {
			return mcpStdioError(request.ID, -32600, "MCP server is already initialized")
		}
		var params struct {
			ProtocolVersion string                 `json:"protocolVersion"`
			Capabilities    map[string]interface{} `json:"capabilities"`
			ClientInfo      map[string]interface{} `json:"clientInfo"`
			Meta            map[string]interface{} `json:"_meta"`
		}
		if !decodeMCPParams(request.Params, &params) || !mcpProtocolVersionAllowed(params.ProtocolVersion, mcp.ProtocolVersions) {
			return mcpStdioError(request.ID, -32602, "unsupported or missing protocolVersion")
		}
		*state = mcpStdioWaitingForInitialized
		return mcpStdioResult(request.ID, mcpInitializeResult(mcp, params.ProtocolVersion))
	}
	if *state != mcpStdioReady {
		return mcpStdioError(request.ID, -32002, "MCP server is not initialized")
	}
	switch request.Method {
	case "ping":
		if !mcpParamsAreObjectOrEmpty(request.Params) {
			return mcpStdioError(request.ID, -32602, "Invalid params")
		}
		return mcpStdioResult(request.ID, map[string]interface{}{})
	case "tools/list":
		if !mcpParamsAreObjectOrEmpty(request.Params) {
			return mcpStdioError(request.ID, -32602, "Invalid params")
		}
		return mcpStdioResult(request.ID, map[string]interface{}{"tools": mcpToolListForTransport(mcp, false)})
	case "tools/call":
		return handleMCPStdioToolCall(snapshot, mcp, request)
	default:
		return mcpStdioError(request.ID, -32601, "Method not found")
	}
}

func decodeMCPStdioRequest(message []byte) (mcpRPCRequest, int, string) {
	trimmed := bytes.TrimSpace(message)
	if err := validateIncomingJSONDepth(trimmed); err != nil {
		return mcpRPCRequest{}, -32600, err.Error()
	}
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return mcpRPCRequest{}, -32700, "Parse error"
	}
	if trimmed[0] != '{' {
		return mcpRPCRequest{}, -32600, "Invalid Request"
	}
	if validateNoDuplicateJSONKeys(trimmed) != nil {
		return mcpRPCRequest{}, -32600, "Invalid Request"
	}
	var request mcpRPCRequest
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.UseNumber()
	if decoder.Decode(&request) != nil || request.JSONRPC != "2.0" || strings.TrimSpace(request.Method) == "" || !validMCPRequestID(request.ID) {
		return mcpRPCRequest{}, -32600, "Invalid Request"
	}
	return request, 0, ""
}
func validMCPRequestID(id json.RawMessage) bool {
	if len(id) == 0 {
		return true
	}
	var value interface{}
	decoder := json.NewDecoder(bytes.NewReader(id))
	decoder.UseNumber()
	if decoder.Decode(&value) != nil {
		return false
	}
	switch value.(type) {
	case string, json.Number, nil:
		return true
	}
	return false
}
func decodeMCPParams(raw json.RawMessage, target interface{}) bool {
	if len(bytes.TrimSpace(raw)) == 0 {
		return true
	}
	if validateNoDuplicateJSONKeys(raw) != nil {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(target) == nil
}
func mcpParamsAreObjectOrEmpty(raw json.RawMessage) bool {
	if len(bytes.TrimSpace(raw)) == 0 {
		return true
	}
	var value map[string]interface{}
	return json.Unmarshal(raw, &value) == nil
}
func mcpInitializeResult(mcp EndpointConfig, version string) map[string]interface{} {
	return map[string]interface{}{"protocolVersion": version, "capabilities": map[string]interface{}{"tools": map[string]interface{}{"listChanged": false}}, "serverInfo": map[string]interface{}{"name": globalConfig.Name, "version": globalConfig.Version}, "instructions": mcp.Instructions}
}
func mcpToolListForTransport(mcp EndpointConfig, httpSecurity bool) []map[string]interface{} {
	tools := make([]map[string]interface{}, 0, len(mcp.Tools))
	for _, tool := range mcp.Tools {
		entry := map[string]interface{}{"name": tool.Name, "title": tool.Title, "description": tool.Description, "inputSchema": normalizedMCPInputSchema(tool.InputSchema)}
		if tool.OutputSchema != nil {
			entry["outputSchema"] = tool.OutputSchema
		}
		if httpSecurity && len(tool.SecuritySchemes) != 0 {
			entry["securitySchemes"] = tool.SecuritySchemes
			entry["_meta"] = map[string]interface{}{"securitySchemes": tool.SecuritySchemes}
		}
		if tool.Annotations != nil {
			entry["annotations"] = tool.Annotations
		}
		tools = append(tools, entry)
	}
	return tools
}
func handleMCPStdioToolCall(snapshot *APIConfigSnapshot, mcp EndpointConfig, request mcpRPCRequest) mcpStdioProtocolResponse {
	var params struct {
		Name      string                 `json:"name"`
		Arguments map[string]interface{} `json:"arguments"`
		Meta      map[string]interface{} `json:"_meta"`
	}
	if !decodeMCPParams(request.Params, &params) || params.Name == "" {
		return mcpStdioError(request.ID, -32602, "Invalid params")
	}
	var tool *MCPToolConfig
	for index := range mcp.Tools {
		if mcp.Tools[index].Name == params.Name {
			tool = &mcp.Tools[index]
			break
		}
	}
	if tool == nil {
		return mcpStdioError(request.ID, -32602, "Unknown tool")
	}
	scopes := mcpToolScopes(*tool)
	principal := map[string]interface{}{"user_id": "local-process", "username": "local-process", "client_id": "stdio", "transport": "stdio", "scope": strings.Join(scopes, " "), "scopes": scopes}
	payload, toolError := executeMCPTool(snapshot, *tool, params.Arguments, principal, request.ID)
	if toolError != "" {
		return mcpStdioResult(request.ID, map[string]interface{}{"content": []map[string]interface{}{{"type": "text", "text": toolError}}, "isError": true})
	}
	return mcpStdioResult(request.ID, payload)
}
func executeMCPTool(snapshot *APIConfigSnapshot, tool MCPToolConfig, arguments map[string]interface{}, principal interface{}, requestIDs ...json.RawMessage) (map[string]interface{}, string) {
	return executeMCPToolWithContext(snapshot, nil, tool, arguments, principal, requestIDs...)
}

func executeMCPToolWithContext(snapshot *APIConfigSnapshot, requestContext *gin.Context, tool MCPToolConfig, arguments map[string]interface{}, principal interface{}, requestIDs ...json.RawMessage) (map[string]interface{}, string) {
	if arguments == nil {
		arguments = map[string]interface{}{}
	}
	if validateMCPJSONSchemaValue(normalizedMCPInputSchema(tool.InputSchema), arguments) != nil {
		return nil, "Tool arguments do not match inputSchema."
	}
	args := map[string]interface{}{}
	for key, value := range arguments {
		if key == "api" || key == "mcp_principal" || key == "mcp_tool" || strings.HasPrefix(key, "_headers") || strings.HasPrefix(key, "_remote") {
			return nil, "Tool arguments contain a reserved parameter."
		}
		args[key] = value
	}
	args["api"], args["mcp_principal"], args["mcp_tool"] = tool.API, principal, tool.Name
	backing, ok := snapshot.Config[tool.API]
	if !ok {
		return nil, "Tool backing API is unavailable."
	}
	exePath, err := os.Executable()
	if err != nil {
		return nil, "Tool execution failed."
	}
	exeDir := filepath.Dir(exePath)
	if _, check := evaluateParamCheckWithSnapshot(requestContext, snapshot, backing, exeDir, backing.HTML, args); check != nil {
		return mcpCheckResult(*check), ""
	}
	value, err := runJavaScriptValueWithContext(snapshot, requestContext, backing.Script, backing.HTML, args)
	if err != nil {
		return nil, "Tool execution failed."
	}
	response, allowsPush, err := mcpResponseFromJSValue(value)
	if err != nil {
		return nil, "Tool returned invalid JSON."
	}
	body := response.Body
	if len(body) > maxMCPToolResultBytes {
		return nil, "Tool result is too large."
	}
	if check := evaluateOutCheckWithSnapshot(requestContext, snapshot, backing, exeDir, backing.HTML, args, &response); check != nil {
		return mcpCheckResult(*check), ""
	}
	var structured interface{}
	if json.Unmarshal(body, &structured) != nil {
		return nil, "Tool returned invalid JSON."
	}
	if response.Status < http.StatusBadRequest && tool.OutputSchema != nil && validateMCPJSONSchemaValue(tool.OutputSchema, structured) != nil {
		return nil, "Tool result does not match outputSchema."
	}
	isError := response.Status >= http.StatusBadRequest
	if object, ok := structured.(map[string]interface{}); ok {
		if success, ok := object["success"].(bool); ok && !success {
			isError = true
		}
	}
	result := map[string]interface{}{"content": []map[string]interface{}{{"type": "text", "text": string(body)}}, "structuredContent": structured, "isError": isError}
	if failure := validateMCPResultBeforePush(result, requestIDs); failure != "" {
		return nil, failure
	}
	if allowsPush && responseAllowsPush(response) {
		performPushWithContext(snapshot, requestContext, backing, args)
	}
	return result, ""
}

func mcpResponseFromJSValue(value goja.Value) (response APIResponse, allowsPush bool, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			if exception, ok := recovered.(*goja.Exception); ok {
				response, allowsPush, err = APIResponse{}, false, exception
			} else {
				panic(recovered)
			}
		}
	}()

	// Export may invoke getters, and response conversion may invoke toString.
	// Keep both inside the exception boundary before any Push side effects.
	var exported interface{}
	if value != nil && !goja.IsUndefined(value) && !goja.IsNull(value) {
		exported = value.Export()
	}
	response, _, err = responseFromExportedJSValue(value, exported)
	if err != nil {
		return response, false, err
	}
	if !hasHTTPResponseFields(exported) {
		response.Body, err = json.Marshal(exported)
		if err != nil {
			return response, false, err
		}
		response.ContentType = "application/json; charset=utf-8"
	}
	return response, exportedResultAllowsPush(exported) && responseAllowsPush(response), nil
}

func mcpCheckResult(check ParamCheckResponse) map[string]interface{} {
	encoded, err := json.Marshal(check)
	if err != nil || len(encoded) > maxMCPToolResultBytes {
		return map[string]interface{}{"content": []map[string]interface{}{{"type": "text", "text": "Tool check result is invalid or too large."}}, "isError": true}
	}
	return map[string]interface{}{
		"content":           []map[string]interface{}{{"type": "text", "text": string(encoded)}},
		"structuredContent": map[string]interface{}{"success": check.Success, "status": check.Status, "result": check.Result},
		"isError":           !check.Success,
	}
}

func mcpStdioResult(id json.RawMessage, result interface{}) mcpStdioProtocolResponse {
	return mcpStdioProtocolResponse{Respond: true, Payload: map[string]interface{}{"jsonrpc": "2.0", "id": rawMCPID(id), "result": result}}
}
func mcpStdioError(id json.RawMessage, code int, message string) mcpStdioProtocolResponse {
	return mcpStdioProtocolResponse{Respond: true, Payload: map[string]interface{}{"jsonrpc": "2.0", "id": rawMCPID(id), "error": map[string]interface{}{"code": code, "message": message}}}
}
func writeMCPStdioMessage(output io.Writer, payload interface{}) error {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if len(encoded) > maxMCPResponseBytes {
		return fmt.Errorf("stdio MCP response exceeds 4 MiB")
	}
	encoded = append(encoded, '\n')
	written, err := output.Write(encoded)
	if err != nil {
		return err
	}
	if written != len(encoded) {
		return io.ErrShortWrite
	}
	return nil
}

const oauthStateTempPattern = ".nyanpui-oauth-*.tmp"

var oauthStateMu sync.Mutex
var oauthStateNamespacePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
var oauthArgon2Slots = make(chan struct{}, 2)

type argon2idProfile struct {
	memory      uint32
	iterations  uint32
	parallelism uint8
	saltLength  uint32
	keyLength   uint32
}

func (profile argon2idProfile) parameters() string {
	return fmt.Sprintf("m=%d,t=%d,p=%d", profile.memory, profile.iterations, profile.parallelism)
}

// Profiles control generation only. Verification independently accepts the
// bounded ranges in parseArgon2idHash, including previously generated hashes.
var argon2idProfiles = [...]argon2idProfile{
	{memory: 64 * 1024, iterations: 3, parallelism: 2, saltLength: 16, keyLength: 32},
}

const currentArgon2idProfile = 0

func setupOAuthStateRuntime(vm *goja.Runtime, root string) {
	vm.Set("nyanOAuthRead", func(key string) string {
		value, err := oauthReadState(root, key)
		if os.IsNotExist(err) {
			return ""
		}
		if err != nil {
			panic(vm.ToValue("OAuth state read failed"))
		}
		return value
	})
	vm.Set("nyanOAuthWrite", func(key, value string) bool {
		if err := oauthWriteState(root, key, value); err != nil {
			panic(vm.ToValue("OAuth state write failed"))
		}
		return true
	})
	vm.Set("nyanOAuthDelete", func(key string) bool {
		err := oauthDeleteState(root, key)
		if err != nil && !os.IsNotExist(err) {
			panic(vm.ToValue("OAuth state delete failed"))
		}
		return true
	})
	vm.Set("nyanOAuthConsume", func(key string) string {
		value, err := oauthConsumeState(root, key)
		if os.IsNotExist(err) {
			return ""
		}
		if err != nil {
			panic(vm.ToValue("OAuth state consume failed"))
		}
		return value
	})
	vm.Set("nyanOAuthList", func(namespace string) []string {
		values, err := oauthListState(root, namespace)
		if err != nil {
			panic(vm.ToValue("OAuth state list failed"))
		}
		return values
	})
	vm.Set("nyanArgon2idHash", func(password string) string {
		value, err := argon2idHash(password)
		if err != nil {
			panic(vm.ToValue("password hashing failed"))
		}
		return value
	})
	vm.Set("nyanArgon2idVerify", argon2idVerify)
}

func argon2idHash(password string) (string, error) {
	if len(password) < 1 || len(password) > 4096 {
		return "", fmt.Errorf("invalid password")
	}
	profile := argon2idProfiles[currentArgon2idProfile]
	salt := make([]byte, profile.saltLength)
	if _, err := cryptorand.Read(salt); err != nil {
		return "", err
	}
	oauthArgon2Slots <- struct{}{}
	defer func() { <-oauthArgon2Slots }()
	hash := argon2.IDKey([]byte(password), salt, profile.iterations, profile.memory, profile.parallelism, profile.keyLength)
	return fmt.Sprintf("$argon2id$v=19$%s$%s$%s", profile.parameters(), base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(hash)), nil
}
func argon2idVerify(password, encoded string) bool {
	valid, _ := verifyBoundedArgon2id(password, encoded)
	return valid
}

func resolveOAuthStatePath(root, key string, create bool) (string, error) {
	root = filepath.Clean(strings.TrimSpace(root))
	if root == "" || !filepath.IsAbs(root) {
		return "", fmt.Errorf("OAuth state root must be absolute")
	}
	key = filepath.Clean(filepath.FromSlash(strings.TrimSpace(key)))
	if !filepath.IsLocal(key) || filepath.Ext(key) != ".json" {
		return "", fmt.Errorf("invalid OAuth state key")
	}
	if err := ensureOAuthStateDirectory(root, create); err != nil {
		return "", err
	}
	path := filepath.Join(root, key)
	relative, err := filepath.Rel(root, path)
	if err != nil || !filepath.IsLocal(relative) {
		return "", fmt.Errorf("OAuth state key escapes root")
	}
	parent := filepath.Dir(path)
	if create {
		if err := os.MkdirAll(parent, 0700); err != nil {
			return "", err
		}
	}
	for current := parent; current != filepath.Dir(root) && strings.HasPrefix(current, root); current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || oauthPermissionsTooBroad(info.Mode(), 0077) {
			return "", fmt.Errorf("unsafe OAuth state directory")
		}
		if current == root {
			break
		}
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("OAuth state file is symlink")
	}
	return path, nil
}
func ensureOAuthStateDirectory(root string, create bool) error {
	info, err := os.Lstat(root)
	if os.IsNotExist(err) && create {
		if err = os.MkdirAll(root, 0700); err != nil {
			return err
		}
		info, err = os.Lstat(root)
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || oauthPermissionsTooBroad(info.Mode(), 0077) {
		return fmt.Errorf("unsafe OAuth state root")
	}
	return nil
}
func oauthPermissionsTooBroad(mode os.FileMode, mask os.FileMode) bool {
	return runtime.GOOS != "windows" && mode.Perm()&mask != 0
}
func oauthReadState(root, key string) (string, error) {
	oauthStateMu.Lock()
	defer oauthStateMu.Unlock()
	return oauthReadStateLocked(root, key)
}
func oauthReadStateLocked(root, key string) (string, error) {
	path, err := resolveOAuthStatePath(root, key, false)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || oauthPermissionsTooBroad(info.Mode(), 0077) {
		return "", fmt.Errorf("unsafe OAuth state file")
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) > 1<<20 || !json.Valid(data) || validateNoDuplicateJSONKeys(data) != nil {
		return "", fmt.Errorf("invalid OAuth state file")
	}
	return string(data), nil
}
func oauthWriteState(root, key, value string) error {
	if len(value) > 1<<20 || !json.Valid([]byte(value)) || validateNoDuplicateJSONKeys([]byte(value)) != nil {
		return fmt.Errorf("OAuth state must be valid JSON")
	}
	oauthStateMu.Lock()
	defer oauthStateMu.Unlock()
	path, err := resolveOAuthStatePath(root, key, true)
	if err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), oauthStateTempPattern)
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)
	if err = temp.Chmod(0600); err == nil {
		_, err = io.WriteString(temp, value)
	}
	if err == nil {
		err = temp.Sync()
	}
	closeErr := temp.Close()
	if err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tempPath, path)
	}
	return err
}
func oauthDeleteState(root, key string) error {
	oauthStateMu.Lock()
	defer oauthStateMu.Unlock()
	path, err := resolveOAuthStatePath(root, key, false)
	if err != nil {
		return err
	}
	return os.Remove(path)
}
func oauthConsumeState(root, key string) (string, error) {
	oauthStateMu.Lock()
	defer oauthStateMu.Unlock()
	value, err := oauthReadStateLocked(root, key)
	if err != nil {
		return "", err
	}
	path, err := resolveOAuthStatePath(root, key, false)
	if err != nil {
		return "", err
	}
	if err = os.Remove(path); err != nil {
		return "", err
	}
	return value, nil
}
func oauthListState(root, namespace string) ([]string, error) {
	oauthStateMu.Lock()
	defer oauthStateMu.Unlock()
	if !oauthStateNamespacePattern.MatchString(namespace) {
		return nil, fmt.Errorf("invalid namespace")
	}
	directory := filepath.Join(root, namespace)
	if _, err := resolveOAuthStatePath(root, namespace+"/placeholder.json", false); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	entries, err := os.ReadDir(directory)
	if os.IsNotExist(err) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	keys := []string{}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || oauthPermissionsTooBroad(info.Mode(), 0077) {
			return nil, fmt.Errorf("unsafe state entry")
		}
		// Ignore safe temporary files left behind by interrupted writes.
		if temporary, _ := filepath.Match(oauthStateTempPattern, entry.Name()); temporary {
			continue
		}
		if filepath.Ext(entry.Name()) != ".json" {
			return nil, fmt.Errorf("unsafe state entry")
		}
		keys = append(keys, namespace+"/"+entry.Name())
	}
	sort.Strings(keys)
	return keys, nil
}

func responseAllowsPush(response APIResponse) bool {
	if response.Status < http.StatusOK || response.Status >= http.StatusBadRequest {
		return false
	}
	var result map[string]interface{}
	if json.Unmarshal(response.Body, &result) != nil {
		return true
	}
	if success, ok := result["success"].(bool); ok && !success {
		return false
	}
	if status, ok := result["status"].(float64); ok {
		return status >= http.StatusOK && status < http.StatusBadRequest && math.Trunc(status) == status
	}
	return true
}

func exportedResultAllowsPush(exported interface{}) bool {
	if text, ok := exported.(string); ok {
		return responseAllowsPush(APIResponse{Status: http.StatusOK, Body: []byte(text)})
	}
	body, err := json.Marshal(exported)
	return err == nil && responseAllowsPush(APIResponse{Status: http.StatusOK, Body: body})
}

// Include both duplicated result fields, escaping, and the actual ID in the size check.
func validateMCPResultBeforePush(result map[string]interface{}, requestIDs []json.RawMessage) string {
	var id json.RawMessage
	if len(requestIDs) > 0 {
		id = requestIDs[0]
	}
	body, err := json.Marshal(map[string]interface{}{"jsonrpc": "2.0", "id": rawMCPID(id), "result": result})
	if err != nil {
		return "Tool response could not be serialized."
	}
	if len(body) > maxMCPResponseBytes {
		return "Tool response is too large."
	}
	return ""
}

// New file writers have one contract across the three products. Legacy
// nyanSaveFile retains its product-specific arguments and return value.
func registerNyanFileWriters(vm *goja.Runtime, rootAPIPath string) {
	baseDir := ""
	if filepath.IsAbs(rootAPIPath) {
		baseDir = filepath.Dir(rootAPIPath)
	}
	for _, name := range []string{"nyanWriteTextFile", "nyanWriteBase64File"} {
		vm.Set(name, func(call goja.FunctionCall) goja.Value {
			if len(call.Arguments) < 2 {
				panic(vm.NewTypeError("%s(path, data) requires 2 string arguments", name))
			}
			pathValue, pathOK := call.Argument(0).(goja.String)
			dataValue, dataOK := call.Argument(1).(goja.String)
			if !pathOK || strings.TrimSpace(pathValue.String()) == "" {
				panic(vm.NewTypeError("%s: path must be a non-empty string", name))
			}
			if !dataOK {
				panic(vm.NewTypeError("%s: data must be a string", name))
			}
			path, text := pathValue.String(), dataValue.String()
			data := []byte(text)
			if name == "nyanWriteBase64File" {
				var err error
				data, err = base64.StdEncoding.DecodeString(text)
				if err != nil {
					panic(vm.NewTypeError("%s: invalid standard Base64 data", name))
				}
			}
			if !filepath.IsAbs(path) {
				if baseDir == "" {
					panic(vm.NewGoError(fmt.Errorf("root API configuration path is unavailable for relative file paths")))
				}
				path = filepath.Join(baseDir, path)
			}
			if err := writeNyanFileAtomically(path, data); err != nil {
				panic(vm.NewGoError(fmt.Errorf("%s: %w", name, err)))
			}
			return vm.ToValue(true)
		})
	}
}

// Write beside the destination and replace it only after the complete content
// has been written and synced. The destination is never opened for truncation.
func writeNyanFileAtomically(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), ".nyan-write-*")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	closed := false
	defer func() {
		if !closed {
			_ = temporary.Close()
		}
		_ = os.Remove(temporaryPath)
	}()
	if err := temporary.Chmod(0600); err != nil {
		return err
	}
	if _, err := temporary.Write(data); err != nil {
		return err
	}
	if err := temporary.Sync(); err != nil {
		return err
	}
	err = temporary.Close()
	closed = true
	if err != nil {
		return err
	}
	return os.Rename(temporaryPath, path)
}

// Verification limits are independent of the settings used to generate new hashes.
// Accept NyanQL's existing numeric ranges, with a canonical PHC representation.
type parsedArgon2idHash struct {
	memory      uint32
	iterations  uint32
	parallelism uint8
	salt        []byte
	digest      []byte
}

func parseArgon2idHash(encoded string) (parsedArgon2idHash, error) {
	var parsed parsedArgon2idHash
	// Each 64-byte unpadded Base64 field is at most 86 characters.
	const maxEncodedLength = len("$argon2id$v=19$m=262144,t=10,p=16$") + 86 + 1 + 86
	if len(encoded) > maxEncodedLength {
		return parsed, fmt.Errorf("Argon2id hash is too long")
	}
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" || parts[2] != "v=19" {
		return parsed, fmt.Errorf("invalid Argon2id hash format or version")
	}
	parameters := strings.Split(parts[3], ",")
	if len(parameters) != 3 {
		return parsed, fmt.Errorf("invalid Argon2id parameters")
	}
	var values [3]uint64
	for i, name := range []string{"m=", "t=", "p="} {
		if !strings.HasPrefix(parameters[i], name) {
			return parsed, fmt.Errorf("invalid Argon2id parameters")
		}
		number := strings.TrimPrefix(parameters[i], name)
		value, err := strconv.ParseUint(number, 10, 32)
		if err != nil || strconv.FormatUint(value, 10) != number {
			return parsed, fmt.Errorf("invalid Argon2id parameters")
		}
		values[i] = value
	}
	if values[0] < 65536 || values[0] > 262144 || values[1] < 3 || values[1] > 10 || values[2] < 1 || values[2] > 16 {
		return parsed, fmt.Errorf("unsafe Argon2id parameters")
	}
	parsed.memory, parsed.iterations, parsed.parallelism = uint32(values[0]), uint32(values[1]), uint8(values[2])
	decode := func(text string, minimum int) ([]byte, error) {
		if len(text) < base64.RawStdEncoding.EncodedLen(minimum) || len(text) > base64.RawStdEncoding.EncodedLen(64) {
			return nil, fmt.Errorf("invalid Argon2id field length")
		}
		data, err := base64.RawStdEncoding.Strict().DecodeString(text)
		if err != nil || len(data) < minimum || len(data) > 64 || base64.RawStdEncoding.EncodeToString(data) != text {
			return nil, fmt.Errorf("invalid Argon2id Base64 field")
		}
		return data, nil
	}
	var err error
	parsed.salt, err = decode(parts[4], 16)
	if err != nil {
		return parsed, err
	}
	parsed.digest, err = decode(parts[5], 16)
	if err != nil {
		return parsed, err
	}
	return parsed, nil
}

func verifyBoundedArgon2id(password, encoded string) (bool, error) {
	if len(password) > 4096 {
		return false, fmt.Errorf("password is too long")
	}
	parsed, err := parseArgon2idHash(encoded)
	if err != nil {
		return false, err
	}
	// Validate before waiting for a slot or allocating Argon2's work memory.
	oauthArgon2Slots <- struct{}{}
	defer func() { <-oauthArgon2Slots }()
	actual := argon2.IDKey([]byte(password), parsed.salt, parsed.iterations, parsed.memory, parsed.parallelism, uint32(len(parsed.digest)))
	return subtle.ConstantTimeCompare(actual, parsed.digest) == 1, nil
}

func receiveLimitMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		// Protected transports own their admission checks and bounded body read.
		if dispatchMCPOrOAuth(c) {
			c.Abort()
			return
		}
		if !enforceReceiveBodyLimit(c.Writer, c.Request) {
			c.Abort()
			return
		}
		c.Next()
	}
}

// BEGIN shared nyanCallMCP contract. Review contract changes across products.
// SDK v1.7.0 owns protocol negotiation; raw responses are retained at the wire
// boundary because typed SDK results can omit extension fields and explicit null.
type nyanMCPToolPolicy struct {
	ReadOnly bool `json:"readOnly"`
}
type nyanMCPConnectionConfig struct {
	Transport        string                       `json:"transport"`
	URL              string                       `json:"url,omitempty"`
	Executable       string                       `json:"executable,omitempty"`
	Args             []string                     `json:"args,omitempty"`
	Directory        string                       `json:"directory,omitempty"`
	EnvironmentFiles map[string]string            `json:"environmentFiles,omitempty"`
	BearerTokenFile  string                       `json:"bearerTokenFile,omitempty"`
	CredentialMode   string                       `json:"credentialMode"`
	AllowedScripts   []string                     `json:"allowedScripts"`
	Tools            map[string]nyanMCPToolPolicy `json:"tools"`
	ProtocolVersions []string                     `json:"protocolVersions"`
	AllowedCIDRs     []string                     `json:"allowedCIDRs,omitempty"`
	AllowHTTP        bool                         `json:"allowHTTP,omitempty"`
	AllowQLRead      bool                         `json:"allowQLRead,omitempty"`
	TimeoutMs        int                          `json:"timeoutMs,omitempty"`
	MaxTimeoutMs     int                          `json:"maxTimeoutMs,omitempty"`
	MaxInputBytes    int                          `json:"maxInputBytes,omitempty"`
	MaxResultBytes   int                          `json:"maxResultBytes,omitempty"`
	MaxConcurrent    int                          `json:"maxConcurrent,omitempty"`
}
type nyanMCPConfig struct {
	Connections map[string]nyanMCPConnectionConfig `json:"connections"`
}

// Validate the MCP section strictly without changing the decoding rules for
// unrelated config.json settings. The limit applies only to this section.
func (cfg *nyanMCPConfig) UnmarshalJSON(data []byte) error {
	type configValue nyanMCPConfig
	var value configValue
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if len(data) > 1<<20 || dec.Decode(&value) != nil || dec.Decode(new(any)) != io.EOF || value.Connections == nil || len(value.Connections) > 64 {
		return errors.New("invalid config.json mcpClient; see README.md#nyancallmcp")
	}
	*cfg = nyanMCPConfig(value)
	return nil
}

type nyanMCPEndpoint struct {
	config   nyanMCPConnectionConfig
	slots    chan struct{}
	networks []*net.IPNet
}
type nyanMCPManager struct {
	endpoints map[string]*nyanMCPEndpoint
	context   context.Context
	cancel    context.CancelFunc
	slots     chan struct{}
}

func newNyanMCPManager() *nyanMCPManager {
	ctx, cancel := context.WithCancel(context.Background())
	return &nyanMCPManager{endpoints: map[string]*nyanMCPEndpoint{}, context: ctx, cancel: cancel, slots: make(chan struct{}, 32)}
}

// Enabled only when MCP is configured. Cancel in-flight MCP I/O, then restore
// the application's original signal termination behaviour (no persistent daemon).
func watchNyanMCPShutdown(manager *nyanMCPManager) {
	if len(manager.endpoints) == 0 {
		return
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	go func() {
		sig := <-signals
		manager.cancel()
		deadline := time.NewTimer(2 * time.Second)
		ticker := time.NewTicker(10 * time.Millisecond)
		defer deadline.Stop()
		defer ticker.Stop()
	wait:
		for len(manager.slots) > 0 {
			select {
			case <-ticker.C:
			case <-deadline.C:
				break wait
			}
		}
		signal.Stop(signals)
		signal.Reset(sig)
		// Windows cannot deliver os.Interrupt back to the current process.
		if runtime.GOOS == "windows" {
			os.Exit(130)
		}
		process, err := os.FindProcess(os.Getpid())
		if err == nil {
			_ = process.Signal(sig)
		}
	}()
}

var nyanMCPClient = newNyanMCPManager()
var nyanMCPSequence atomic.Uint64

type nyanMCPError struct {
	Code           string
	ExecutionState string
	RPCCode        int64
	HTTPStatus     int
}

func (e *nyanMCPError) Error() string { return "nyanCallMCP: " + e.Code }
func nyanMCPFailure(code string) *nyanMCPError {
	return &nyanMCPError{Code: code, ExecutionState: "not_sent"}
}

func loadNyanMCPConfig(cfg *nyanMCPConfig) (*nyanMCPManager, error) {
	manager := newNyanMCPManager()
	if cfg == nil {
		return manager, nil
	}
	fail := func() (*nyanMCPManager, error) {
		manager.cancel()
		return nil, errors.New("invalid config.json mcpClient; see README.md#nyancallmcp")
	}
	if cfg.Connections == nil || len(cfg.Connections) > 64 {
		return fail()
	}
	for id, c := range cfg.Connections {
		if !regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`).MatchString(id) || c.CredentialMode != "service" || len(c.Tools) == 0 || len(c.Tools) > 256 || len(c.AllowedScripts) == 0 || len(c.ProtocolVersions) == 0 {
			return fail()
		}
		if c.TimeoutMs == 0 {
			c.TimeoutMs = 30000
		}
		if c.MaxTimeoutMs == 0 {
			c.MaxTimeoutMs = 120000
		}
		if c.MaxInputBytes == 0 {
			c.MaxInputBytes = 1 << 20
		}
		if c.MaxResultBytes == 0 {
			c.MaxResultBytes = 8 << 20
		}
		if c.MaxConcurrent == 0 {
			c.MaxConcurrent = 4
		}
		if c.TimeoutMs < 1 || c.TimeoutMs > c.MaxTimeoutMs || c.MaxTimeoutMs > 120000 || c.MaxInputBytes < 1 || c.MaxInputBytes > 1<<20 || c.MaxResultBytes < 256 || c.MaxResultBytes > 8<<20 || c.MaxConcurrent < 1 || c.MaxConcurrent > 32 {
			return fail()
		}
		for name := range c.Tools {
			if name == "" || len(name) > 128 {
				return fail()
			}
		}
		for _, version := range c.ProtocolVersions {
			if version != "2026-07-28" && version != "2025-06-18" {
				return fail()
			}
		}
		for i, script := range c.AllowedScripts {
			if !filepath.IsAbs(script) {
				return fail()
			}
			canonical, err := filepath.EvalSymlinks(script)
			if err != nil {
				return fail()
			}
			info, err := os.Stat(canonical)
			if err != nil || !info.Mode().IsRegular() {
				return fail()
			}
			c.AllowedScripts[i] = canonical
		}
		endpoint := &nyanMCPEndpoint{slots: make(chan struct{}, c.MaxConcurrent)}
		for _, cidr := range c.AllowedCIDRs {
			_, network, err := net.ParseCIDR(cidr)
			if err != nil {
				return fail()
			}
			endpoint.networks = append(endpoint.networks, network)
		}
		switch c.Transport {
		case "streamable_http":
			u, err := url.Parse(c.URL)
			if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" || (u.Scheme != "https" && !(u.Scheme == "http" && c.AllowHTTP)) || c.Executable != "" || len(c.Args) > 0 || c.Directory != "" || len(c.EnvironmentFiles) > 0 {
				return fail()
			}
			if c.BearerTokenFile != "" {
				if _, err := nyanMCPSecret(c.BearerTokenFile); err != nil {
					return fail()
				}
			}
		case "stdio":
			if c.URL != "" || c.BearerTokenFile != "" || c.AllowHTTP || len(c.AllowedCIDRs) > 0 || !filepath.IsAbs(c.Executable) || !filepath.IsAbs(c.Directory) {
				return fail()
			}
			executable, err := filepath.EvalSymlinks(c.Executable)
			if err != nil {
				return fail()
			}
			c.Executable = executable
			info, err := os.Stat(executable)
			if err != nil || !nyanMCPExecutableAllowed(executable, info.Mode(), runtime.GOOS) {
				return fail()
			}
			if info, err := os.Stat(c.Directory); err != nil || !info.IsDir() {
				return fail()
			}
			if len(c.Args) > 64 || len(c.EnvironmentFiles) > 32 {
				return fail()
			}
			for key, file := range c.EnvironmentFiles {
				if !regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`).MatchString(key) || strings.HasPrefix(key, "LD_") || strings.HasPrefix(key, "DYLD_") || key == "PATH" || key == "HOME" || key == "NODE_OPTIONS" || key == "PYTHONPATH" {
					return fail()
				}
				if _, err := nyanMCPSecret(file); err != nil {
					return fail()
				}
			}
		default:
			return fail()
		}
		endpoint.config = c
		manager.endpoints[id] = endpoint
	}
	return manager, nil
}

func nyanMCPExecutableAllowed(path string, mode os.FileMode, goos string) bool {
	if !mode.IsRegular() {
		return false
	}
	name := strings.ToLower(filepath.Base(path))
	if goos == "windows" {
		// Windows exposes 0444/0666, not POSIX permissions or ACLs. Require a
		// native executable; administrators must protect it with Windows ACLs.
		if !strings.HasSuffix(name, ".exe") {
			return false
		}
		name = strings.TrimSuffix(name, ".exe")
	} else if mode&0111 == 0 || mode.Perm()&0022 != 0 {
		return false
	}
	switch name {
	case "sh", "bash", "zsh", "fish", "cmd", "cmd.exe", "powershell", "pwsh", "npx", "npm", "yarn", "pnpm", "go", "python", "python3", "node", "ruby", "perl", "env", "osascript":
		return false
	}
	return true
}

func nyanMCPSecretFileAllowed(mode os.FileMode, goos string) bool {
	// As with OAuth state, Windows ACLs are managed by the administrator;
	// os.FileMode does not describe them, even after os.Chmod(0600).
	return mode.IsRegular() && (goos == "windows" || mode.Perm()&0077 == 0)
}

func nyanMCPSecret(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", nyanMCPFailure("AUTH_REQUIRED")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", nyanMCPFailure("AUTH_REQUIRED")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !nyanMCPSecretFileAllowed(info.Mode(), runtime.GOOS) {
		return "", nyanMCPFailure("AUTH_REQUIRED")
	}
	data, err := io.ReadAll(io.LimitReader(f, 8193))
	token := strings.TrimSuffix(string(data), "\n")
	if err != nil || len(data) > 8192 || token == "" || strings.ContainsAny(token, "\x00\r\n") {
		return "", nyanMCPFailure("AUTH_REQUIRED")
	}
	return token, nil
}

func (e *nyanMCPEndpoint) permitsIP(ip net.IP) bool {
	// Metadata and link-local addresses are never enabled by a broad private CIDR.
	if ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.Equal(net.ParseIP("100.100.100.200")) {
		return false
	}
	if len(e.networks) > 0 {
		for _, network := range e.networks {
			if network.Contains(ip) {
				return true
			}
		}
		return false
	}
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() {
		return false
	}
	for _, cidr := range []string{"100.64.0.0/10", "192.0.0.0/24", "198.18.0.0/15", "240.0.0.0/4", "2002::/16", "2001::/32", "64:ff9b::/96", "64:ff9b:1::/48"} {
		_, network, _ := net.ParseCIDR(cidr)
		if network.Contains(ip) {
			return false
		}
	}
	return true
}

// One isolated session per call; no cache, queue, retry or credential sharing.
type nyanMCPWire struct {
	mu        sync.Mutex
	callID    string
	currentID string
	rpcCode   int64
	raw       json.RawMessage
	sent      bool
	failure   *nyanMCPError
}

func (w *nyanMCPWire) outgoing(data []byte) error {
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	if json.Unmarshal(data, &req) != nil || len(req.ID) == 0 {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if req.Method == "tools/call" {
		if w.sent {
			return nyanMCPFailure("RETRY_FORBIDDEN")
		}
		w.callID = string(req.ID)
		w.sent = true
	}
	w.currentID = string(req.ID)
	w.rpcCode = 0
	w.failure = nil
	return nil
}
func (w *nyanMCPWire) incoming(data []byte) {
	message, err := mcpjsonrpc.DecodeMessage(data)
	if err != nil {
		return
	}
	response, ok := message.(*mcpjsonrpc.Response)
	if !ok {
		return
	}
	encodedID, _ := json.Marshal(response.ID.Raw())
	id := string(encodedID)
	w.mu.Lock()
	defer w.mu.Unlock()
	if id == w.currentID {
		var rpc *mcpjsonrpc.Error
		if errors.As(response.Error, &rpc) {
			w.rpcCode = rpc.Code
		}
	}
	if id == w.callID && w.callID != "" && len(w.raw) == 0 && response.Error == nil {
		w.raw = append(json.RawMessage(nil), response.Result...)
	}
}
func (w *nyanMCPWire) setFailure(err *nyanMCPError) {
	w.mu.Lock()
	if w.failure == nil {
		w.failure = err
	}
	w.mu.Unlock()
}
func (w *nyanMCPWire) classify(ctx context.Context, err error) *nyanMCPError {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := nyanMCPFailure("TRANSPORT")
	var own *nyanMCPError
	if errors.As(err, &own) {
		*out = *own
	} else if w.rpcCode != 0 {
		out.Code = "MCP_RPC"
		out.RPCCode = w.rpcCode
		if w.rpcCode == mcpsdk.CodeUnsupportedProtocolVersion {
			out.Code = "PROTOCOL_VERSION"
		}
	}
	// SDK v1.7.0 does not export its legacy unsupported-version error type.
	if err != nil && strings.HasPrefix(err.Error(), "unsupported protocol version:") {
		out.Code = "PROTOCOL_VERSION"
	}
	if w.failure != nil {
		*out = *w.failure
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		out.Code = "TIMEOUT"
	} else if ctx.Err() != nil {
		out.Code = "CANCELLED"
	}
	if w.sent {
		out.ExecutionState = "unknown"
	}
	return out
}

type nyanMCPHTTP struct {
	base        *http.Transport
	endpoint    *nyanMCPEndpoint
	wire        *nyanMCPWire
	token       string
	callContext context.Context
}

func (t *nyanMCPHTTP) RoundTrip(request *http.Request) (*http.Response, error) {
	target, _ := url.Parse(t.endpoint.config.URL)
	if request.URL.Scheme != target.Scheme || request.URL.Host != target.Host || request.URL.EscapedPath() != target.EscapedPath() || request.URL.RawQuery != "" {
		return nil, nyanMCPFailure("TRANSPORT")
	}
	// The SDK detaches session-close DELETE requests from the Connect context.
	// Bind every exchange, including response-body reads, to the whole call while
	// retaining the SDK request's context values and its own cancellation.
	ctx, cancel := context.WithCancel(request.Context())
	defer cancel()
	stopCallCancel := context.AfterFunc(t.callContext, cancel)
	defer stopCallCancel()
	if err := t.callContext.Err(); err != nil {
		return nil, err
	}
	// SDK builds all requests. Ignore environment proxies and never forward inbound headers.
	request = request.Clone(ctx)
	if request.GetBody != nil {
		body, err := request.GetBody()
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(io.LimitReader(body, int64(t.endpoint.config.MaxInputBytes)+(64<<10)))
		body.Close()
		if err != nil {
			return nil, err
		}
		if err := t.wire.outgoing(data); err != nil {
			return nil, err
		}
	}
	if t.token != "" {
		request.Header.Set("Authorization", "Bearer "+t.token)
	}
	response, err := t.base.RoundTrip(request)
	if err != nil {
		failure := nyanMCPFailure("TRANSPORT")
		var own *nyanMCPError
		if errors.As(err, &own) {
			*failure = *own
		}
		t.wire.setFailure(failure)
		return nil, err
	}
	// Bound the decompressed JSON/SSE response before SDK decoding. SSE is buffered
	// until the response stream completes; progress is deliberately not exposed.
	data, err := io.ReadAll(io.LimitReader(response.Body, int64(t.endpoint.config.MaxResultBytes)+1))
	response.Body.Close()
	if len(data) > t.endpoint.config.MaxResultBytes {
		e := nyanMCPFailure("RESULT_TOO_LARGE")
		t.wire.setFailure(e)
		return nil, e
	}
	if err != nil {
		return nil, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		code := "TRANSPORT"
		if response.StatusCode == 401 || response.StatusCode == 403 {
			code = "AUTH_REQUIRED"
		}
		failure := nyanMCPFailure(code)
		failure.HTTPStatus = response.StatusCode
		// Preserve JSON-RPC error codes even when delivered with HTTP 400/500.
		if message, decodeErr := mcpjsonrpc.DecodeMessage(data); decodeErr == nil {
			if rpcResponse, ok := message.(*mcpjsonrpc.Response); ok {
				var rpcError *mcpjsonrpc.Error
				if errors.As(rpcResponse.Error, &rpcError) {
					failure.Code = "MCP_RPC"
					failure.RPCCode = rpcError.Code
				}
			}
		}
		t.wire.mu.Lock()
		sent := t.wire.sent
		t.wire.mu.Unlock()
		if sent || response.StatusCode == 401 || response.StatusCode == 403 {
			t.wire.setFailure(failure)
		}
	}
	mediaType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if mediaType == "text/event-stream" {
		// SSE data fields can span lines; comments and notifications are not results.
		var event strings.Builder
		eventName := ""
		for _, line := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
			if line == "" {
				if event.Len() > 0 && (eventName == "" || eventName == "message") {
					t.wire.incoming([]byte(strings.TrimSuffix(event.String(), "\n")))
				}
				event.Reset()
				eventName = ""
				continue
			}
			if strings.HasPrefix(line, "event:") {
				eventName = strings.TrimPrefix(strings.TrimPrefix(line, "event:"), " ")
			}
			if strings.HasPrefix(line, "data:") {
				event.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
				event.WriteByte('\n')
			}
		}
	} else {
		t.wire.incoming(data)
	}
	response.Body = io.NopCloser(bytes.NewReader(data))
	return response, nil
}

// Bounded newline reader prevents the SDK from allocating an unbounded stdio frame.
type nyanMCPLineReader struct {
	source    io.ReadCloser
	scan      *bufio.Scanner
	pending   []byte
	wire      *nyanMCPWire
	remaining int
}

func (r *nyanMCPLineReader) Read(p []byte) (int, error) {
	if len(r.pending) == 0 {
		if !r.scan.Scan() {
			if r.scan.Err() != nil {
				code := "TRANSPORT"
				if errors.Is(r.scan.Err(), bufio.ErrTooLong) {
					code = "RESULT_TOO_LARGE"
				}
				e := nyanMCPFailure(code)
				r.wire.setFailure(e)
				return 0, e
			}
			return 0, io.EOF
		}
		line := r.scan.Bytes()
		r.remaining -= len(line)
		if r.remaining < 0 {
			e := nyanMCPFailure("RESULT_TOO_LARGE")
			r.wire.setFailure(e)
			return 0, e
		}
		r.wire.incoming(line)
		r.pending = append(append([]byte(nil), line...), '\n')
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}
func (r *nyanMCPLineReader) Close() error { return r.source.Close() }

type nyanMCPWriter struct {
	io.WriteCloser
	wire *nyanMCPWire
}

func (w *nyanMCPWriter) Write(p []byte) (int, error) {
	if err := w.wire.outgoing(bytes.TrimSpace(p)); err != nil {
		return 0, err
	}
	return w.WriteCloser.Write(p)
}

func (e *nyanMCPEndpoint) transport(ctx context.Context, wire *nyanMCPWire) (mcpsdk.Transport, func(), error) {
	c := e.config
	if c.Transport == "streamable_http" {
		token := ""
		var err error
		if c.BearerTokenFile != "" {
			token, err = nyanMCPSecret(c.BearerTokenFile)
			if err != nil {
				return nil, nil, err
			}
		}
		target, _ := url.Parse(c.URL)
		base := &http.Transport{Proxy: nil, ForceAttemptHTTP2: true, MaxResponseHeaderBytes: 32 << 10, TLSHandshakeTimeout: 5 * time.Second, ResponseHeaderTimeout: time.Duration(c.MaxTimeoutMs) * time.Millisecond, IdleConnTimeout: time.Second, DisableKeepAlives: true}
		base.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil || host != target.Hostname() {
				return nil, nyanMCPFailure("TRANSPORT")
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			if len(ips) == 0 {
				return nil, nyanMCPFailure("TRANSPORT")
			}
			for _, ip := range ips {
				if !e.permitsIP(ip.IP) {
					return nil, nyanMCPFailure("CONNECTION_NOT_ALLOWED")
				}
			}
			dialer := net.Dialer{Timeout: 5 * time.Second}
			// Dial the verified literal IP, avoiding a second DNS lookup (rebinding).
			return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
		}
		client := &http.Client{Transport: &nyanMCPHTTP{base: base, endpoint: e, wire: wire, token: token, callContext: ctx}, Timeout: time.Duration(c.MaxTimeoutMs) * time.Millisecond, CheckRedirect: func(*http.Request, []*http.Request) error { return nyanMCPFailure("TRANSPORT") }}
		return &mcpsdk.StreamableClientTransport{Endpoint: c.URL, HTTPClient: client, MaxRetries: -1, DisableStandaloneSSE: true}, base.CloseIdleConnections, nil
	}
	cmd := exec.CommandContext(ctx, c.Executable, c.Args...)
	cmd.Dir = c.Directory
	cmd.Env = []string{}
	cmd.Stderr = io.Discard
	cmd.WaitDelay = 250 * time.Millisecond
	cmd.SysProcAttr = &syscall.SysProcAttr{}
	group := reflect.ValueOf(cmd.SysProcAttr).Elem().FieldByName("Setpgid")
	if group.IsValid() && group.CanSet() {
		group.SetBool(true)
	}
	kill := func() error {
		if cmd.Process == nil {
			return nil
		}
		if group.IsValid() {
			if process, err := os.FindProcess(-cmd.Process.Pid); err == nil {
				_ = process.Signal(syscall.SIGKILL)
			}
		}
		return cmd.Process.Kill()
	}
	cmd.Cancel = kill
	for key, file := range c.EnvironmentFiles {
		value, err := nyanMCPSecret(file)
		if err != nil {
			return nil, nil, err
		}
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		stdout.Close()
		return nil, nil, err
	}
	if err = cmd.Start(); err != nil {
		stdout.Close()
		stdin.Close()
		return nil, nil, err
	}
	scan := bufio.NewScanner(stdout)
	scan.Buffer(make([]byte, 4096), c.MaxResultBytes+1)
	reader := &nyanMCPLineReader{source: stdout, scan: scan, wire: wire, remaining: 4 * c.MaxResultBytes}
	cleanup := func() {
		stdin.Close()
		stdout.Close()
		if cmd.Process != nil {
			_ = kill()
		}
		_ = cmd.Wait()
	}
	return &mcpsdk.IOTransport{Reader: reader, Writer: &nyanMCPWriter{WriteCloser: stdin, wire: wire}}, cleanup, nil
}

type nyanMCPNoExternalSchema struct{}

func (nyanMCPNoExternalSchema) Load(string) (any, error) {
	return nil, errors.New("external schema references disabled")
}
func nyanMCPSchema(schema any, value any) error {
	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft2020)
	compiler.UseLoader(nyanMCPNoExternalSchema{})
	if err := compiler.AddResource("urn:nyan:mcp:schema", schema); err != nil {
		return err
	}
	compiled, err := compiler.Compile("urn:nyan:mcp:schema")
	if err != nil {
		return err
	}
	return compiled.Validate(value)
}
func nyanMCPDecode(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, nyanMCPFailure("UNSUPPORTED_RESULT")
	}
	if dec.Decode(new(any)) != io.EOF {
		return nil, nyanMCPFailure("UNSUPPORTED_RESULT")
	}
	count := 0
	var walk func(any, int) error
	walk = func(v any, depth int) error {
		count++
		if depth > 64 || count > 100000 {
			return nyanMCPFailure("RESULT_TOO_LARGE")
		}
		switch v := v.(type) {
		case json.Number:
			number, err := strconv.ParseFloat(string(v), 64)
			if err != nil || math.IsInf(number, 0) || math.IsNaN(number) || math.Abs(number) > 9007199254740991 {
				return nyanMCPFailure("NUMBER_RANGE")
			}
		case map[string]any:
			for _, child := range v {
				if err := walk(child, depth+1); err != nil {
					return err
				}
			}
		case []any:
			for _, child := range v {
				if err := walk(child, depth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(value, 0); err != nil {
		return nil, err
	}
	return value, nil
}

type nyanMCPModeKey struct{}
type nyanMCPCorrelationKey struct{}

type nyanMCPCall struct {
	Connection string         `json:"connection"`
	Tool       string         `json:"tool"`
	Arguments  map[string]any `json:"arguments"`
	Options    struct {
		TimeoutMs int `json:"timeoutMs"`
	} `json:"options"`
}

func (m *nyanMCPManager) call(parent context.Context, caller, mode string, data []byte) (result []byte, failure *nyanMCPError) {
	if inherited, ok := parent.Value(nyanMCPModeKey{}).(string); ok && (inherited == "ql" || inherited == "render") {
		mode = inherited
	}
	req := nyanMCPCall{}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	if dec.Decode(&req) != nil || req.Connection == "" || req.Tool == "" {
		return nil, nyanMCPFailure("INVALID_ARGUMENT")
	}
	endpoint := m.endpoints[req.Connection]
	if endpoint == nil {
		return nil, nyanMCPFailure("CONNECTION_NOT_ALLOWED")
	}
	c := endpoint.config
	if len(data) > c.MaxInputBytes {
		return nil, nyanMCPFailure("INVALID_ARGUMENT")
	}
	absoluteCaller, err := filepath.Abs(caller)
	if err != nil {
		return nil, nyanMCPFailure("CALLER_NOT_ALLOWED")
	}
	canonical, err := filepath.EvalSymlinks(absoluteCaller)
	if err != nil {
		return nil, nyanMCPFailure("CALLER_NOT_ALLOWED")
	}
	allowed := false
	for _, script := range c.AllowedScripts {
		if script == canonical {
			allowed = true
			break
		}
	}
	if !allowed {
		return nil, nyanMCPFailure("CALLER_NOT_ALLOWED")
	}
	policy, ok := c.Tools[req.Tool]
	if !ok {
		return nil, nyanMCPFailure("TOOL_NOT_ALLOWED")
	}
	if mode == "ql" && (!c.AllowQLRead || !policy.ReadOnly) {
		return nil, nyanMCPFailure("QL_TRANSACTION")
	}
	if mode == "render" && !policy.ReadOnly {
		return nil, nyanMCPFailure("RENDER_WRITE_FORBIDDEN")
	}
	timeout := c.TimeoutMs
	if req.Options.TimeoutMs != 0 {
		timeout = req.Options.TimeoutMs
	}
	if timeout < 1 || timeout > c.MaxTimeoutMs {
		return nil, nyanMCPFailure("INVALID_ARGUMENT")
	}
	if mode == "ql" && timeout > 3000 {
		timeout = 3000
	}
	ctx, cancel := context.WithTimeout(parent, time.Duration(timeout)*time.Millisecond)
	defer cancel()
	stopApplicationCancel := context.AfterFunc(m.context, cancel)
	defer stopApplicationCancel()
	if m.context.Err() != nil {
		cancel()
	}
	if ctx.Err() != nil {
		return nil, (&nyanMCPWire{}).classify(ctx, ctx.Err())
	}
	select {
	case m.slots <- struct{}{}:
		defer func() { <-m.slots }()
	default:
		return nil, nyanMCPFailure("BUSY")
	}
	select {
	case endpoint.slots <- struct{}{}:
		defer func() { <-endpoint.slots }()
	default:
		return nil, nyanMCPFailure("BUSY")
	}
	wire := &nyanMCPWire{}
	version := ""
	started := time.Now()
	defer func() {
		code := "RESULT"
		state := "unknown"
		if failure != nil {
			code = failure.Code
			state = failure.ExecutionState
		}
		serviceLog(slog.LevelInfo, "mcp_client_audit", "correlation_id", parent.Value(nyanMCPCorrelationKey{}), "product", nyanMCPProduct, "connection", req.Connection, "tool", req.Tool, "caller", canonical, "protocol", version, "code", code, "execution_state", state, "elapsed_ms", time.Since(started).Milliseconds())
	}()
	transport, cleanup, err := endpoint.transport(ctx, wire)
	if err != nil {
		return nil, wire.classify(ctx, err)
	}
	defer cleanup()
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "nyanCallMCP", Version: "1"}, &mcpsdk.ClientOptions{MultiRoundTrip: &mcpsdk.MultiRoundTripOptions{Disabled: true}, Capabilities: &mcpsdk.ClientCapabilities{}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return nil, wire.classify(ctx, err)
	}
	defer session.Close()
	version = session.InitializeResult().ProtocolVersion
	allowed = false
	for _, v := range c.ProtocolVersions {
		if v == version {
			allowed = true
		}
	}
	if !allowed {
		return nil, nyanMCPFailure("PROTOCOL_VERSION")
	}
	// Fresh list per isolated authentication/session. Reject duplicates and loops.
	var tool *mcpsdk.Tool
	cursor := ""
	seen := map[string]bool{}
	names := map[string]bool{}
	for page := 0; ; page++ {
		if page >= 32 {
			return nil, nyanMCPFailure("UNSUPPORTED_RESULT")
		}
		list, err := session.ListTools(ctx, &mcpsdk.ListToolsParams{Cursor: cursor})
		if err != nil {
			return nil, wire.classify(ctx, err)
		}
		for _, candidate := range list.Tools {
			if candidate == nil || names[candidate.Name] || len(names) >= 4096 {
				return nil, nyanMCPFailure("UNSUPPORTED_RESULT")
			}
			names[candidate.Name] = true
			if candidate.Name == req.Tool {
				tool = candidate
			}
		}
		cursor = list.NextCursor
		if cursor == "" {
			break
		}
		if seen[cursor] {
			return nil, nyanMCPFailure("UNSUPPORTED_RESULT")
		}
		seen[cursor] = true
	}
	if tool == nil {
		return nil, nyanMCPFailure("TOOL_NOT_ALLOWED")
	}
	if req.Arguments == nil {
		req.Arguments = map[string]any{}
	}
	if tool.InputSchema == nil || nyanMCPSchema(tool.InputSchema, req.Arguments) != nil {
		return nil, nyanMCPFailure("INPUT_SCHEMA")
	}
	_, err = session.CallTool(ctx, &mcpsdk.CallToolParams{Name: req.Tool, Arguments: req.Arguments})
	if err != nil {
		wire.mu.Lock()
		hasResult := len(wire.raw) > 0
		wire.mu.Unlock()
		if hasResult {
			return nil, wire.classify(ctx, nyanMCPFailure("UNSUPPORTED_RESULT"))
		}
		return nil, wire.classify(ctx, err)
	}
	wire.mu.Lock()
	raw := append([]byte(nil), wire.raw...)
	wire.mu.Unlock()
	parsed, err := nyanMCPDecode(raw)
	if err != nil {
		return nil, wire.classify(ctx, err)
	}
	object, ok := parsed.(map[string]any)
	if !ok {
		return nil, wire.classify(ctx, nyanMCPFailure("UNSUPPORTED_RESULT"))
	}
	resultType, _ := object["resultType"].(string)
	if rt, present := object["resultType"]; present && rt != "complete" && rt != "input_required" {
		return nil, wire.classify(ctx, nyanMCPFailure("UNSUPPORTED_RESULT"))
	}
	isError := false
	if v, present := object["isError"]; present {
		var valid bool
		isError, valid = v.(bool)
		if !valid {
			return nil, wire.classify(ctx, nyanMCPFailure("UNSUPPORTED_RESULT"))
		}
	}
	if resultType == "input_required" {
		_, validRequests := object["inputRequests"].(map[string]any)
		if !validRequests {
			return nil, wire.classify(ctx, nyanMCPFailure("UNSUPPORTED_RESULT"))
		}
		if version != "2026-07-28" {
			return nil, wire.classify(ctx, nyanMCPFailure("UNSUPPORTED_RESULT"))
		}
		return raw, nil
	}
	content, ok := object["content"].([]any)
	if !ok {
		return nil, wire.classify(ctx, nyanMCPFailure("UNSUPPORTED_RESULT"))
	}
	for _, entry := range content {
		block, ok := entry.(map[string]any)
		if !ok || !nyanMCPContentValid(block) {
			return nil, wire.classify(ctx, nyanMCPFailure("UNSUPPORTED_RESULT"))
		}
	}
	structured, present := object["structuredContent"]
	if present && version == "2025-06-18" {
		if _, ok := structured.(map[string]any); !ok {
			return nil, wire.classify(ctx, nyanMCPFailure("UNSUPPORTED_RESULT"))
		}
	}
	if !isError && tool.OutputSchema != nil && (!present || nyanMCPSchema(tool.OutputSchema, structured) != nil) {
		return nil, wire.classify(ctx, nyanMCPFailure("OUTPUT_SCHEMA"))
	}
	return raw, nil
}

func nyanMCPContentValid(block map[string]any) bool {
	text := func(key string) bool { _, ok := block[key].(string); return ok }
	switch block["type"] {
	case "text":
		return text("text")
	case "image", "audio":
		data, ok := block["data"].(string)
		if !ok || !text("mimeType") {
			return false
		}
		_, err := base64.StdEncoding.DecodeString(data)
		return err == nil
	case "resource_link":
		return text("uri") && text("name")
	case "resource":
		resource, ok := block["resource"].(map[string]any)
		if !ok {
			return false
		}
		if _, ok := resource["uri"].(string); !ok {
			return false
		}
		if _, ok := resource["text"].(string); ok {
			return true
		}
		if blob, ok := resource["blob"].(string); ok {
			_, err := base64.StdEncoding.DecodeString(blob)
			return err == nil
		}
		return false
	default:
		return false
	}
}

// The copier inspects descriptors, never getters/toJSON. Builtins are captured
// before user code runs. Host objects, proxies, sparse arrays and symbols fail.
const nyanMCPJSONCopier = `(function(guard){
 const own=Reflect.ownKeys, desc=Object.getOwnPropertyDescriptor, proto=Object.getPrototypeOf, create=Object.create, arr=Array.isArray, OP=Object.prototype, AP=Array.prototype, stringify=JSON.stringify, finite=Number.isFinite, integer=Number.isInteger, setProto=Object.setPrototypeOf;
 return function(value){
  let count=0,bytes=0;const stack=setProto([],null);
  function copy(v,depth){
   if(++count>100000 || depth>64)throw 0;
   if(v===null || typeof v==='boolean')return v;
   if(typeof v==='string'){bytes+=v.length;if(bytes>1048576)throw 0;return v;}
   if(typeof v==='number'){if(!finite(v)||(v>9007199254740991||v< -9007199254740991))throw 0;return v;}
   if(typeof v!=='object'||!guard(v))throw 0;
   const p=proto(v),isArray=arr(v);if(p!==null && p!==(isArray?AP:OP))throw 0;
   for(let i=0;i<stack.length;i++){if(stack[i]===v)throw 0;}stack[stack.length]=v;
   const out=isArray?setProto([],null):create(null),keys=own(v);
   if(keys.length>100000)throw 0;
   for(let ki=0;ki<keys.length;ki++){const key=keys[ki];
    if(typeof key!=='string')throw 0;if(isArray&&key==='length')continue;
    if(key==='toJSON')throw 0;
    const d=desc(v,key);if(!d || !desc(d,'value'))throw 0;
    if(isArray && (!integer(+key)||+key<0||''+(+key)!==key||+key>=v.length))throw 0;
    bytes+=key.length;if(bytes>1048576)throw 0;out[key]=copy(d.value,depth+1);
   }
   if(isArray && keys.length!==v.length+1)throw 0;
   stack.length--;return out;
  }
  const clean=copy(value,0);if(clean===null||arr(clean)||typeof clean!=='object')throw 0;
  if(desc(clean,'arguments') && (clean.arguments===null||arr(clean.arguments)||typeof clean.arguments!=='object'))throw 0;
  if(desc(clean,'options')){
   const o=clean.options;if(o===null||arr(o)||typeof o!=='object')throw 0;
   if(desc(o,'timeoutMs') && (!integer(o.timeoutMs)||o.timeoutMs<=0))throw 0;
  }
  return stringify(clean);
 };
})`

func registerNyanMCP(vm *goja.Runtime, manager *nyanMCPManager, ctx context.Context, caller, mode string) {
	factoryValue, err := vm.RunString(nyanMCPJSONCopier)
	if err != nil {
		panic(err)
	}
	factory, _ := goja.AssertFunction(factoryValue)
	guard := vm.ToValue(func(v goja.Value) bool {
		obj, ok := v.(*goja.Object)
		if !ok {
			return true
		}
		typ := obj.ExportType()
		return typ == reflect.TypeOf(map[string]interface{}{}) || typ == reflect.TypeOf([]interface{}{})
	})
	copyValue, err := factory(goja.Undefined(), guard)
	if err != nil {
		panic(err)
	}
	copyJSON, _ := goja.AssertFunction(copyValue)
	parseJSON, _ := goja.AssertFunction(vm.Get("JSON").ToObject(vm).Get("parse"))
	vm.Set("nyanCallMCP", func(call goja.FunctionCall) goja.Value {
		correlation := fmt.Sprintf("mcp-%d", nyanMCPSequence.Add(1))
		started := time.Now()
		connection, tool := "", ""
		raise := func(e *nyanMCPError) goja.Value {
			object := vm.NewGoError(e)
			object.Set("name", "NyanMCPError")
			object.Set("kind", "infrastructure")
			object.Set("code", e.Code)
			object.Set("executionState", e.ExecutionState)
			object.Set("correlationId", correlation)
			object.Set("connection", connection)
			object.Set("tool", tool)
			if e.RPCCode != 0 {
				object.Set("rpcCode", e.RPCCode)
			}
			if e.HTTPStatus != 0 {
				object.Set("httpStatus", e.HTTPStatus)
			}
			serviceLog(slog.LevelInfo, "mcp_client_completed", "correlation_id", correlation, "code", e.Code, "execution_state", e.ExecutionState, "elapsed_ms", time.Since(started).Milliseconds())
			panic(object)
		}
		if len(call.Arguments) != 1 {
			return raise(nyanMCPFailure("INVALID_ARGUMENT"))
		}
		copied, err := copyJSON(goja.Undefined(), call.Argument(0))
		if err != nil {
			return raise(nyanMCPFailure("INVALID_ARGUMENT"))
		}
		data := []byte(copied.String())
		if len(data) > 1<<20 {
			return raise(nyanMCPFailure("INVALID_ARGUMENT"))
		}
		var req nyanMCPCall
		if json.Unmarshal(data, &req) == nil {
			connection = req.Connection
			tool = req.Tool
		}
		result, failure := manager.call(context.WithValue(ctx, nyanMCPCorrelationKey{}, correlation), caller, mode, data)
		if failure != nil {
			return raise(failure)
		}
		value, err := parseJSON(goja.Undefined(), vm.ToValue(string(result)))
		if err != nil {
			return raise(&nyanMCPError{Code: "UNSUPPORTED_RESULT", ExecutionState: "unknown"})
		}
		serviceLog(slog.LevelInfo, "mcp_client_completed", "correlation_id", correlation, "code", "RESULT", "elapsed_ms", time.Since(started).Milliseconds())
		return value
	})
}

// END shared nyanCallMCP contract.

func nyanMCPContext(contexts []context.Context) context.Context {
	if len(contexts) > 0 && contexts[0] != nil {
		return contexts[0]
	}
	return context.Background()
}

// beginMCPExecution binds background calls to removal of this schedule.
func (runtime *scheduleRuntime) beginMCPExecution() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	runtime.mu.Lock()
	if runtime.desired == nil || runtime.stopped {
		cancel()
	} else {
		runtime.mcpCancel = cancel
	}
	runtime.mu.Unlock()
	return ctx, func() { cancel(); runtime.mu.Lock(); runtime.mcpCancel = nil; runtime.mu.Unlock() }
}

const nyanMCPProduct = "NyanPUI"

// Carry cancellation for background work without inventing HTTP request data.
const nyanMCPGinContextKey = "nyan.internal.mcp.context"

func nyanMCPGinParent(source *gin.Context) context.Context {
	if source != nil {
		if source.Request != nil {
			return source.Request.Context()
		}
		if value, ok := source.Get(nyanMCPGinContextKey); ok {
			if ctx, ok := value.(context.Context); ok {
				return ctx
			}
		}
	}
	return context.Background()
}
func nyanMCPGinWithContext(source *gin.Context, ctx context.Context) *gin.Context {
	copied := &gin.Context{}
	if source != nil {
		copied = source.Copy()
		copied.Writer = source.Writer
	}
	if copied.Request != nil {
		copied.Request = copied.Request.Clone(ctx)
	} else {
		copied.Set(nyanMCPGinContextKey, ctx)
	}
	return copied
}
