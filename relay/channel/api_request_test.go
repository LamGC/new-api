package channel

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewTaskAPIRequestInheritsClientCancellation(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	requestContext, cancel := context.WithCancel(context.Background())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil).WithContext(requestContext)

	upstream, err := newTaskAPIRequest(c, "https://provider.example/tasks", nil)
	require.NoError(t, err)
	cancel()

	require.ErrorIs(t, upstream.Context().Err(), context.Canceled)
}

func TestProcessHeaderOverride_ChannelTestSkipsPassthroughRules(t *testing.T) {
	t.Parallel()

	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	ctx.Request.Header.Set("X-Trace-Id", "trace-123")

	info := &relaycommon.RelayInfo{
		IsChannelTest: true,
		ChannelMeta: &relaycommon.ChannelMeta{
			HeadersOverride: map[string]any{
				"*": "",
			},
		},
	}

	headers, err := processHeaderOverride(info, ctx)
	require.NoError(t, err)
	require.Empty(t, headers)
}

func TestProcessHeaderOverride_ChannelTestSkipsClientHeaderPlaceholder(t *testing.T) {
	t.Parallel()

	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	ctx.Request.Header.Set("X-Trace-Id", "trace-123")

	info := &relaycommon.RelayInfo{
		IsChannelTest: true,
		ChannelMeta: &relaycommon.ChannelMeta{
			HeadersOverride: map[string]any{
				"X-Upstream-Trace": "{client_header:X-Trace-Id}",
			},
		},
	}

	headers, err := processHeaderOverride(info, ctx)
	require.NoError(t, err)
	_, ok := headers["x-upstream-trace"]
	require.False(t, ok)
}

func TestProcessHeaderOverride_NonTestKeepsClientHeaderPlaceholder(t *testing.T) {
	t.Parallel()

	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	ctx.Request.Header.Set("X-Trace-Id", "trace-123")

	info := &relaycommon.RelayInfo{
		IsChannelTest: false,
		ChannelMeta: &relaycommon.ChannelMeta{
			HeadersOverride: map[string]any{
				"X-Upstream-Trace": "{client_header:X-Trace-Id}",
			},
		},
	}

	headers, err := processHeaderOverride(info, ctx)
	require.NoError(t, err)
	require.Equal(t, "trace-123", headers["x-upstream-trace"])
}

func TestProcessHeaderOverride_RuntimeOverrideIsFinalHeaderMap(t *testing.T) {
	t.Parallel()

	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	info := &relaycommon.RelayInfo{
		IsChannelTest:             false,
		UseRuntimeHeadersOverride: true,
		RuntimeHeadersOverride: map[string]any{
			"x-static":  "runtime-value",
			"x-runtime": "runtime-only",
		},
		ChannelMeta: &relaycommon.ChannelMeta{
			HeadersOverride: map[string]any{
				"X-Static": "legacy-value",
				"X-Legacy": "legacy-only",
			},
		},
	}

	headers, err := processHeaderOverride(info, ctx)
	require.NoError(t, err)
	require.Equal(t, "runtime-value", headers["x-static"])
	require.Equal(t, "runtime-only", headers["x-runtime"])
	_, exists := headers["x-legacy"]
	require.False(t, exists)
}

func TestProcessHeaderOverride_PassthroughSkipsAcceptEncoding(t *testing.T) {
	t.Parallel()

	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	ctx.Request.Header.Set("X-Trace-Id", "trace-123")
	ctx.Request.Header.Set("Accept-Encoding", "gzip")

	info := &relaycommon.RelayInfo{
		IsChannelTest: false,
		ChannelMeta: &relaycommon.ChannelMeta{
			HeadersOverride: map[string]any{
				"*": "",
			},
		},
	}

	headers, err := processHeaderOverride(info, ctx)
	require.NoError(t, err)
	require.Equal(t, "trace-123", headers["x-trace-id"])

	_, hasAcceptEncoding := headers["accept-encoding"]
	require.False(t, hasAcceptEncoding)
}

func TestProcessHeaderOverride_PassHeadersTemplateSetsRuntimeHeaders(t *testing.T) {
	t.Parallel()

	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	ctx.Request.Header.Set("Originator", "Codex CLI")
	ctx.Request.Header.Set("Session_id", "sess-123")

	info := &relaycommon.RelayInfo{
		IsChannelTest: false,
		RequestHeaders: map[string]string{
			"Originator": "Codex CLI",
			"Session_id": "sess-123",
		},
		ChannelMeta: &relaycommon.ChannelMeta{
			ParamOverride: map[string]any{
				"operations": []any{
					map[string]any{
						"mode":  "pass_headers",
						"value": []any{"Originator", "Session_id", "X-Codex-Beta-Features"},
					},
				},
			},
			HeadersOverride: map[string]any{
				"X-Static": "legacy-value",
			},
		},
	}

	_, err := relaycommon.ApplyParamOverrideWithRelayInfo([]byte(`{"model":"gpt-4.1"}`), info)
	require.NoError(t, err)
	require.True(t, info.UseRuntimeHeadersOverride)
	require.Equal(t, "Codex CLI", info.RuntimeHeadersOverride["originator"])
	require.Equal(t, "sess-123", info.RuntimeHeadersOverride["session_id"])
	_, exists := info.RuntimeHeadersOverride["x-codex-beta-features"]
	require.False(t, exists)
	require.Equal(t, "legacy-value", info.RuntimeHeadersOverride["x-static"])

	headers, err := processHeaderOverride(info, ctx)
	require.NoError(t, err)
	require.Equal(t, "Codex CLI", headers["originator"])
	require.Equal(t, "sess-123", headers["session_id"])
	_, exists = headers["x-codex-beta-features"]
	require.False(t, exists)

	upstreamReq := httptest.NewRequest(http.MethodPost, "https://example.com/v1/responses", nil)
	applyHeaderOverrideToRequest(upstreamReq, headers)
	require.Equal(t, "Codex CLI", upstreamReq.Header.Get("Originator"))
	require.Equal(t, "sess-123", upstreamReq.Header.Get("Session_id"))
	require.Empty(t, upstreamReq.Header.Get("X-Codex-Beta-Features"))
}

func TestToWebSocketURL(t *testing.T) {
	for input, want := range map[string]string{
		"https://api.openai.com/v1/responses":             "wss://api.openai.com/v1/responses",
		"http://127.0.0.1:3000/v1/responses":              "ws://127.0.0.1:3000/v1/responses",
		"wss://chatgpt.com/backend-api/codex/responses":   "wss://chatgpt.com/backend-api/codex/responses",
		"ws://127.0.0.1:3000/backend-api/codex/responses": "ws://127.0.0.1:3000/backend-api/codex/responses",
	} {
		assert.Equal(t, want, toWebSocketURL(input), input)
	}
}

func TestRelaySessionHeadersAcrossProtocols(t *testing.T) {
	t.Setenv("RELAY_SESSION_HEADERS", "authorization,x-request-id,x-extra-session")
	t.Setenv("RELAY_SESSION_PROMPT_CACHE_KEY", "false")
	const raw = "Ses-CaseSensitive"
	const body = `{"model":"test","stream":true,"input":"hello"}`
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 12, HeadersOverride: map[string]any{
		"x-opencode-session": "{managed_session_id}", "User-Agent": "{client_header:User-Agent}", "*": true,
	}}}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.JSONEq(t, body, string(payload))
		assert.Empty(t, r.Header.Get("Session-Id"))
		assert.Empty(t, r.Header.Get("Session_id"))
		assert.Equal(t, "codex/1.0", r.UserAgent())
		w.Header().Set("X-Observed", r.Header.Get("X-OpenCode-Session"))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	var stable string
	for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages", "/v1/responses/compact", "/v1/models/gemini:generateContent", "/v1beta/models/gemini:streamGenerateContent"} {
		for _, header := range []string{"Session_id", "session-id"} {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
			c.Set("id", 1)
			c.Set("token_id", 2)
			c.Request.Header.Set(header, raw)
			c.Request.Header.Set("User-Agent", "codex/1.0")
			require.NoError(t, service.IdentifyRelaySession(c, false))
			assert.Equal(t, raw, service.RelaySessionID(c, 12, false))
			storage, err := common.GetBodyStorage(c)
			require.NoError(t, err)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, upstream.URL+path, common.NewReplayableBodyReader(storage))
			require.NoError(t, err)
			require.NoError(t, ApplyHeaderOverride(info, c, req))
			resp, err := upstream.Client().Do(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			common.CleanupBodyStorage(c)
			id := resp.Header.Get("X-Observed")
			require.NoError(t, uuid.Validate(id))
			if stable == "" {
				stable = id
			}
			assert.Equal(t, stable, id)
			assert.NotEqual(t, raw, id)
			assert.NotEqual(t, id, service.RelaySessionID(c, 13, true))
			assert.Equal(t, id, service.RelaySessionID(c, 12, true))
		}
	}
	for _, test := range []struct {
		path, body, header, expected string
		values                       []string
	}{
		{"/v1/messages", `{"metadata":{"user_id":"user_abc_account_xyz_session_exact"}}`, "", "exact", nil},
		{"/v1/messages", `{"metadata":{"user_id":"user_abc_session_other_account_private"}}`, "", "", nil},
		{"/v1/messages", `{"metadata":{"user_id":"{\"session_id\":\"inner\"}"}}`, "", "inner", nil},
		{"/v1/messages", `{"metadata":{"user_id":"private-account"}}`, "", "", nil},
		{"/v1/responses", `{"conversation":{"id":"conv_1"}}`, "", "conv_1", nil},
		{"/v1/responses", `{"conversation":"conv_2"}`, "X-OpenCode-Session", "priority", []string{"priority"}},
		{"/v1/responses", `{"prompt_cache_key":"shared"}`, "", "", nil},
		{"/v1/responses", "{}", "X-Session-Id", "", []string{"first", "second"}},
		{"/v1/chat/completions", "{}", "Thread_id", "{api_key}", []string{"{api_key}"}},
		{"/v1/chat/completions", "{}", "X-Extra-Session", "my-session", []string{"my-session"}},
		{"/v1/chat/completions", "{}", "Session-id", "", []string{"bad\nvalue"}},
		{"/v1/chat/completions", "{}", "Session-id", "", []string{strings.Repeat("x", 257)}},
		{"/v1/embeddings", "{}", "X-Session-Id", "", []string{raw}},
		{"/v1beta/models/gemini:countTokens", "{}", "Session_id", "", []string{raw}},
		{"/v1/models/gemini:embedContent", "{}", "Session_id", "", []string{raw}},
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, test.path, strings.NewReader(test.body))
		c.Set("id", 1)
		c.Set("token_id", 2)
		c.Request.Header.Set("Authorization", "private")
		c.Request.Header.Set("X-Request-Id", "per-turn")
		for _, value := range test.values {
			c.Request.Header.Add(test.header, value)
		}
		require.NoError(t, service.IdentifyRelaySession(c, false))
		info.ApiKey = "never-interpolate"
		info.HeadersOverride = map[string]any{"X-Provider": "{client_session_id}"}
		headers, err := processHeaderOverride(info, c)
		require.NoError(t, err)
		assert.Equal(t, test.expected, headers["x-provider"], test.body)
		if test.header != "" && service.IsRelaySessionRequest(c) {
			info.HeadersOverride = map[string]any{"X-Provider": "{client_header:" + test.header + "}"}
			headers, err = processHeaderOverride(info, c)
			require.NoError(t, err)
			assert.Equal(t, test.expected, headers["x-provider"], test.header)
		}
		common.CleanupBodyStorage(c)
	}
}

func TestRelaySessionHeaderRequiredAndProbe(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	require.NoError(t, service.IdentifyRelaySession(c, false))
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 11, HeadersOverride: map[string]any{"X-Session": "{managed_session_id}", "User-Agent": "{client_header:User-Agent}"}}}
	headers, err := processHeaderOverride(info, c)
	require.NoError(t, err)
	assert.Empty(t, headers)
	info.ChannelSetting.RequireSessionID = true
	_, err = processHeaderOverride(info, c)
	require.Error(t, err)
	info.IsChannelTest = true
	first, err := processHeaderOverride(info, c)
	require.NoError(t, err)
	require.NoError(t, uuid.Validate(first["x-session"]))
	assert.Equal(t, "new-api/channel-test", first["user-agent"])
	second, err := processHeaderOverride(info, c)
	require.NoError(t, err)
	assert.NotEqual(t, first["x-session"], second["x-session"])
	assert.Empty(t, service.RelaySessionID(c, 11, true))
}

func TestRelaySessionRuntimeHeadersAndRetry(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Set("id", 1)
	c.Set("token_id", 2)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"input":"hi"}`))
	defer common.CleanupBodyStorage(c)
	c.Request.Header.Set("Session_id", "{api_key}")
	require.NoError(t, service.IdentifyRelaySession(c, false))
	info := &relaycommon.RelayInfo{
		RequestHeaders: map[string]string{"Session_id": "{api_key}"},
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelId: 10, ApiKey: "private",
			HeadersOverride: map[string]any{"X-Provider-Session": "{managed_session_id}"},
			ParamOverride:   map[string]any{"operations": []any{map[string]any{"mode": "pass_headers", "value": []any{"Session_id"}, "keep_origin": true}}},
		},
	}
	_, err := relaycommon.ApplyParamOverrideWithRelayInfo([]byte(`{"model":"test"}`), info)
	require.NoError(t, err)
	headers, err := processHeaderOverride(info, c)
	require.NoError(t, err)
	require.Len(t, headers, 1)
	first := headers["x-provider-session"]
	require.NoError(t, uuid.Validate(first))
	common.SetContextKey(c, constant.ContextKeyChannelId, 11)
	common.SetContextKey(c, constant.ContextKeyChannelHeaderOverride, map[string]any{"x-second": "{managed_session_id}"})
	info.InitChannelMeta(c)
	assert.Empty(t, info.RuntimeHeaderSources)
	headers, err = processHeaderOverride(info, c)
	require.NoError(t, err)
	require.Len(t, headers, 1)
	require.NoError(t, uuid.Validate(headers["x-second"]))
	assert.NotEqual(t, first, headers["x-second"])
}

func TestRelaySessionCopiedValuesRemainLiteral(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Set("id", 1)
	c.Set("token_id", 2)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	defer common.CleanupBodyStorage(c)
	headers := map[string]string{
		"User-Agent": "cli/{api_key}", "X-Original": "{managed_session_id}",
		"Session_id": "session-1", "X-OpenCode-Session": "{managed_session_id}",
		"X-List": "{api_key}", "X-Replaced": "client",
	}
	for name, value := range headers {
		c.Request.Header.Set(name, value)
	}
	require.NoError(t, service.IdentifyRelaySession(c, false))
	info := &relaycommon.RelayInfo{
		RequestHeaders: headers,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelId: 10, ApiKey: "private",
			ParamOverride: map[string]any{"operations": []any{
				map[string]any{"mode": "pass_headers", "value": []any{"User-Agent", "Session_id", "X-Replaced", "X-OpenCode-Session"}, "keep_origin": true},
				map[string]any{"mode": "copy_header", "from": "X-Original", "to": "X-Copy"},
				map[string]any{"mode": "move_header", "from": "X-Copy", "to": "X-Moved"},
				map[string]any{"mode": "copy_header", "from": "Session_id", "to": "X-Renamed"},
				map[string]any{"mode": "set_header", "path": "X-List", "value": map[string]any{"other": "ignore"}},
				map[string]any{"mode": "set_header", "path": "X-Replaced", "value": "{api_key}"},
				map[string]any{"mode": "sync_fields", "from": "json:tag", "to": "header:X-Tag"},
			}},
		},
	}
	apply := func() map[string]string {
		_, err := relaycommon.ApplyParamOverrideWithRelayInfo([]byte(`{"tag":"{client_header:Session_id}"}`), info)
		require.NoError(t, err)
		result, err := processHeaderOverride(info, c)
		require.NoError(t, err)
		return result
	}
	got := apply()
	assert.Equal(t, "cli/{api_key}", got["user-agent"])
	assert.Equal(t, "{managed_session_id}", got["x-moved"])
	assert.NotContains(t, got, "x-copy")
	assert.Equal(t, "session-1", got["session_id"])
	assert.Equal(t, "session-1", got["x-renamed"])
	assert.Equal(t, "{api_key}", got["x-list"])
	assert.Equal(t, "{client_header:Session_id}", got["x-tag"])
	assert.Equal(t, "private", got["x-replaced"])
	// A client value identical to a configured template must not override it.
	info.UseRuntimeHeadersOverride = false
	info.HeadersOverride = map[string]any{"X-OpenCode-Session": "{managed_session_id}"}
	got = apply()
	require.NoError(t, uuid.Validate(got["x-opencode-session"]))
	assert.NotContains(t, got, "session_id")
	assert.NotContains(t, got, "x-renamed")
}

func TestRelaySessionOptInCacheKey(t *testing.T) {
	t.Setenv("RELAY_SESSION_PROMPT_CACHE_KEY", "true")
	for _, path := range []string{"/v1/responses", "/v1/chat/completions"} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"prompt_cache_key":"one-conversation"}`))
		require.NoError(t, service.IdentifyRelaySession(c, false))
		assert.Equal(t, "one-conversation", service.RelaySessionID(c, 1, false))
		common.CleanupBodyStorage(c)
	}
}
